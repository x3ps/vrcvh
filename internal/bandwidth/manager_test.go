package bandwidth

import (
	"context"
	"testing"
	"testing/synctest"

	"vrcvh/internal/demand"
	"vrcvh/internal/settings"
)

func TestBandwidthPromotedBeforeAdmission(t *testing.T) {
	values, err := settings.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	m := New(values)
	defer m.Close()
	ready := make(chan struct{})
	close(ready)
	ctx := demand.WithPromotion(t.Context(), ready)
	if err := m.Wait(ctx, Flow{Stream: "viewer", Background: true, Auto: true}, 17); err != nil {
		t.Fatal(err)
	}
	if got := m.Stats(); got.DownloadBytes != 17 || got.BackgroundBytes != 0 {
		t.Fatal("viewer charged as background", got)
	}
}

func TestBandwidthBurstDepth(t *testing.T) {
	for _, mode := range []string{"release", "cancel", "close", "promote"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				values, err := settings.New(map[string]any{"download": map[string]any{"connections_per_video": int64(1)}})
				if err != nil {
					t.Fatal(err)
				}
				m := New(values)
				defer m.Close()
				m.Pause(true)
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				promote := make(chan struct{})
				ctx = demand.WithPromotion(ctx, promote)
				const burst = 120
				done := make(chan error, burst)
				flow := Flow{Stream: "one", Background: true}
				hold, err := m.Acquire(t.Context(), Flow{Stream: flow.Stream})
				if err != nil {
					t.Fatal(err)
				}
				defer hold()
				for range burst {
					go func() {
						release, err := m.Acquire(ctx, flow)
						if err == nil {
							release()
						}
						done <- err
					}()
				}
				depth := func(priority, want int) {
					t.Helper()
					synctest.Wait()
					m.mu.Lock()
					defer m.mu.Unlock()
					for i := range m.permits {
						q := &m.permits[i]
						count := 0
						for el := q.streams.Front(); el != nil; el = el.Next() {
							count += len(el.Value.(*streamQueue).requests)
						}
						expected := 0
						if i == priority {
							expected = want
						}
						if count != expected || len(q.slots) != expected {
							t.Fatalf("class %d: admitted %d slots %d want %d", i, count, len(q.slots), expected)
						}
					}
				}
				depth(2, 64)
				var want error
				switch mode {
				case "release":
					hold()
					depth(2, 64)
					m.Pause(false)
				case "promote":
					close(promote)
					depth(1, 64)
					hold()
				case "cancel":
					cancel()
					want = context.Canceled
				case "close":
					m.Close()
					want = context.Canceled
				}
				depth(2, 0)
				if len(done) != burst {
					t.Fatalf("blocked callers: %d", burst-len(done))
				}
				for range burst {
					if err := <-done; err != want {
						t.Fatal(err)
					}
				}
			})
		})
	}
}
