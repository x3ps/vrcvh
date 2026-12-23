package integration_test

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"vrcvh/internal/bandwidth"
	"vrcvh/internal/settings"
)

func bandwidthFixture(t *testing.T, root map[string]any) *bandwidth.Manager {
	t.Helper()
	values, err := settings.New(root)
	if err != nil {
		t.Fatal(err)
	}
	m := bandwidth.New(values)
	t.Cleanup(m.Close)
	return m
}

func TestBandwidthHierarchy(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := bandwidthFixture(t, map[string]any{"bandwidth": map[string]any{
			"download": "8Kbps", "background": "4Kbps", "burst": "1s",
			"proxies": map[string]any{"exit": "2Kbps"}, "sources": map[string]any{"media": "1Kbps", "other": "unlimited"},
			"upload": "4Kbps", "stream": "2Kbps",
		}})
		for _, invalid := range []map[string]any{{"exit": "1MB"}, {"": "unlimited"}, {"exit": int64(0)}} {
			if _, err := settings.New(map[string]any{"bandwidth": map[string]any{"proxies": invalid}}); err == nil {
				t.Fatal("invalid override accepted")
			}
		}
		check := func(f bandwidth.Flow, n int, elapsed time.Duration) {
			t.Helper()
			start := time.Now()
			if err := m.Wait(t.Context(), f, n); err != nil {
				t.Fatal(err)
			}
			if d := time.Since(start); d != elapsed {
				t.Fatalf("%+v %d bytes: took %s, want %s", f, n, d, elapsed)
			}
		}
		check(bandwidth.Flow{Source: "other"}, 1000, 0)
		check(bandwidth.Flow{Upload: true, Stream: "one"}, 250, 0)
		check(bandwidth.Flow{Upload: true, Stream: "two"}, 250, 0)
		check(bandwidth.Flow{Upload: true, Stream: "three"}, 250, 500*time.Millisecond)
		time.Sleep(time.Second) // Refill the shared pool to isolate the stream cap.
		check(bandwidth.Flow{Upload: true, Stream: "four"}, 500, time.Second)
		check(bandwidth.Flow{Background: true}, 1000, time.Second)
		check(bandwidth.Flow{Proxy: "exit"}, 500, time.Second)
		time.Sleep(time.Second)
		check(bandwidth.Flow{Proxy: "exit", Source: "media"}, 250, time.Second)
		s := m.Stats()
		if s.DownloadBytes != 2750 || s.BackgroundBytes != 1000 || s.UploadBytes != 1250 || s.DownloadBPS != 250 {
			t.Fatalf("traffic counters: %+v", s)
		}
		time.Sleep(time.Second)
		if m.Stats().DownloadBPS != 0 {
			t.Fatal("idle rate did not decay")
		}
	})
}

func TestBandwidthFairnessAndPriority(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := bandwidthFixture(t, map[string]any{"bandwidth": map[string]any{"upload": "8Kbps", "download": "8Kbps"}})
		for _, upload := range []bool{false, true} {
			if err := m.Wait(t.Context(), bandwidth.Flow{Upload: upload}, 3000); err != nil {
				t.Fatal(err)
			}
		}
		done := make(chan string, 8)
		enqueue := func(f bandwidth.Flow) {
			go func() {
				if err := m.Wait(t.Context(), f, 100); err != nil {
					t.Error(err)
				}
				done <- f.Stream
			}()
			synctest.Wait()
		}
		for _, stream := range []string{"a", "a", "a", "b"} {
			enqueue(bandwidth.Flow{Upload: true, Stream: stream})
		}
		for _, expected := range []string{"a", "b", "a", "a"} {
			if got := <-done; got != expected {
				t.Fatalf("parallel connections gained priority: got %s want %s", got, expected)
			}
		}
		if err := m.Wait(t.Context(), bandwidth.Flow{}, 400); err != nil {
			t.Fatal(err)
		}
		enqueue(bandwidth.Flow{Stream: "auto", Background: true, Auto: true})
		enqueue(bandwidth.Flow{Stream: "add", Background: true})
		enqueue(bandwidth.Flow{Stream: "play"})
		enqueue(bandwidth.Flow{Stream: "seek", Seek: true})
		for _, expected := range []string{"seek", "play", "add", "auto"} {
			if got := <-done; got != expected {
				t.Fatalf("priority: got %s want %s", got, expected)
			}
		}
	})
}

func TestBandwidthConnectionsAndCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := bandwidthFixture(t, map[string]any{
			"bandwidth": map[string]any{"download": "1Kbps"},
			"download":  map[string]any{"concurrent": int64(2), "connections_per_video": int64(1)},
		})
		result := make(chan error, 1)
		ctx, cancel := context.WithCancel(t.Context())
		go func() { result <- m.Wait(ctx, bandwidth.Flow{}, 1<<20) }()
		synctest.Wait()
		cancel()
		if err := <-result; !errors.Is(err, context.Canceled) {
			t.Fatalf("waiting transfer cancellation: %v", err)
		}
		acquire := func(stream string) func() {
			release, err := m.Acquire(t.Context(), bandwidth.Flow{Stream: stream})
			if err != nil {
				t.Fatal(err)
			}
			return release
		}
		releaseA := acquire("a")
		for _, stream := range []string{"a", "c"} {
			if stream == "c" {
				defer acquire("b")()
			}
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			_, err := m.Acquire(ctx, bandwidth.Flow{Stream: stream})
			cancel()
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("%s connection not capped: %v", stream, err)
			}
		}
		releaseA()
		defer acquire("c")()
		m.Pause(true)
		go func() { result <- m.Wait(t.Context(), bandwidth.Flow{Background: true}, 500) }()
		synctest.Wait()
		if err := m.Wait(t.Context(), bandwidth.Flow{}, 500); err != nil {
			t.Fatal(err)
		}
		if !m.Paused() || m.Stats().BackgroundBytes != 0 {
			t.Fatal("background work passed pause")
		}
		m.Pause(false)
		if err := <-result; err != nil {
			t.Fatal(err)
		}
		go func() { _, err := m.Acquire(t.Context(), bandwidth.Flow{Stream: "d"}); result <- err }()
		synctest.Wait()
		m.Close()
		if err := <-result; !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	})
}
