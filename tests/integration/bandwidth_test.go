package integration_test

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"vrcvh/internal/bandwidth"
	"vrcvh/internal/demand"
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

func TestBandwidthPermitWake(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := bandwidthFixture(t, map[string]any{"download": map[string]any{"concurrent": int64(2), "connections_per_video": int64(1)}})
		acquire := func(stream string) func() {
			release, err := m.Acquire(t.Context(), bandwidth.Flow{Stream: stream})
			if err != nil {
				t.Fatal(err)
			}
			return release
		}
		defer acquire("a")()
		c := acquire("c")
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan error, 64)
		for range 64 {
			go func() { _, err := m.Acquire(ctx, bandwidth.Flow{Stream: "a"}); done <- err }()
		}
		synctest.Wait()
		b := make(chan func(), 1)
		go func() { b <- acquire("b") }()
		synctest.Wait()
		if len(b)+len(done) != 0 {
			t.Fatal("limits exceeded")
		}
		c()
		synctest.Wait()
		if len(b) != 1 || len(done) != 0 {
			t.Fatal("unrelated stream blocked")
		}
		defer (<-b)()
		cancel()
		for range 64 {
			if err := <-done; err != context.Canceled {
				t.Fatal(err)
			}
		}
	})
}

func TestBandwidthPromotePartial(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := bandwidthFixture(t, map[string]any{"bandwidth": map[string]any{"download": "8Kbps", "burst": "1s"}})
		promote := make(chan struct{})
		ctx := demand.WithPromotion(t.Context(), promote)
		done := make(chan error, 1)
		start := time.Now()
		go func() { done <- m.Wait(ctx, bandwidth.Flow{Background: true, Auto: true}, 1500) }()
		synctest.Wait()
		m.Pause(true)
		close(promote)
		if err := <-done; err != nil || time.Since(start) != 500*time.Millisecond || m.Stats().DownloadBytes != 1500 {
			t.Fatal(err, time.Since(start), m.Stats())
		}
	})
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

func TestBandwidthSeekStorm(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := bandwidthFixture(t, map[string]any{"bandwidth": map[string]any{"download": "8Kbps", "burst": "1s"}})
		start := time.Now()
		if err := m.Wait(t.Context(), bandwidth.Flow{Seek: true}, 1000); err != nil || !time.Now().Equal(start) {
			t.Fatalf("first seek delayed or rejected: %s, %v", time.Since(start), err)
		}
		// The rate only allows ten full seek requests per second. Ordinary
		// viewers and speculative reads must progress before the burst ends.
		readers := make(chan error, 4)
		for _, f := range []bandwidth.Flow{
			{Stream: "scrubbing"}, {Stream: "watching"},
			{Stream: "ahead", Background: true, Seek: true}, {Stream: "auto", Background: true, Auto: true},
		} {
			n := 40
			if f.Background {
				n = 1
			}
			go func() { readers <- m.Wait(t.Context(), f, n) }()
		}
		synctest.Wait()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		const events = 120
		seeks := make(chan error, events)
		for i := 1; i <= events; i++ {
			go func() { seeks <- m.Wait(ctx, bandwidth.Flow{Stream: "scrubbing", Seek: true}, 100) }()
			time.Sleep(time.Until(start.Add(time.Duration(i) * time.Second / events)))
		}
		synctest.Wait()
		if len(readers) != cap(readers) {
			t.Fatalf("seek storm starved %d readers", cap(readers)-len(readers))
		}
		for range cap(readers) {
			if err := <-readers; err != nil {
				t.Fatal(err)
			}
		}
		cancel()
		completed := 0
		for range events {
			err := <-seeks
			if err == nil {
				completed++
			} else if !errors.Is(err, context.Canceled) {
				t.Fatal(err)
			}
		}
		stats := m.Stats()
		if completed < 5 || stats.DownloadBytes != int64(1082+100*completed) || stats.DownloadBytes > 2000 || stats.BackgroundBytes != 2 {
			t.Fatalf("seek share or rate cap violated: completed=%d stats=%+v", completed, stats)
		}
		if elapsed := time.Since(start); elapsed != time.Second {
			t.Fatalf("cancellation took %v", elapsed-time.Second)
		}
	})
}

func TestBandwidthSaturatedConnections(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := bandwidthFixture(t, map[string]any{
			"download": map[string]any{"concurrent": int64(2), "connections_per_video": int64(1)},
		})
		seek := bandwidth.Flow{Stream: "a", Seek: true}
		hold, err := m.Acquire(t.Context(), seek)
		if err != nil {
			t.Fatal(err)
		}
		defer hold()
		type result struct {
			release func()
			err     error
			seek    bool
		}
		const burst = 120
		done := make(chan result, burst+1)
		enqueue := func(f bandwidth.Flow) {
			go func() {
				release, err := m.Acquire(t.Context(), f)
				done <- result{release, err, f.Seek}
			}()
		}
		for range burst {
			enqueue(seek)
		}
		synctest.Wait()
		enqueue(bandwidth.Flow{Stream: "a"})
		synctest.Wait()
		if len(done) != 0 {
			t.Fatal("parallel requests bypassed the per-video limit")
		}
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		other, err := m.Acquire(ctx, bandwidth.Flow{Stream: "b", Seek: true})
		if err != nil {
			t.Fatalf("blocked stream monopolized the seek queue: %v", err)
		}
		defer other()
		if err := m.Wait(ctx, seek, 100); err != nil {
			t.Fatalf("could not finish the active transfer: %v", err)
		}
		hold()
		for i := range burst + 1 {
			r := <-done
			if r.err != nil {
				t.Fatal(r.err)
			}
			if r.seek {
				r.release()
				continue
			}
			defer r.release()
			if i == 0 || i >= burst/2 {
				t.Fatalf("ordinary connection at position %d: missing seek priority or starvation", i)
			}
			// Close while both admitted requests and overflow callers are
			// blocked. Neither should need a connection release to wake up.
			m.Close()
			synctest.Wait()
			if len(done) != burst-i {
				t.Fatalf("%d waiters still blocked after close", burst-i-len(done))
			}
			for range burst - i {
				if r := <-done; !errors.Is(r.err, context.Canceled) {
					t.Fatalf("queued acquire after close: %v", r.err)
				}
			}
			return
		}
		t.Fatal("ordinary connection never granted")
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
