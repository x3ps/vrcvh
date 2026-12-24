package virtualmp4

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"vrcvh/internal/demand"
)

type aheadProbe struct {
	Source
	starts chan struct{}
	gate   chan struct{}
	calls  atomic.Int32
}

func (p *aheadProbe) ReadIndex(ctx context.Context, data []byte, off int64) (int, error) {
	if demand.Speculative(ctx) {
		select {
		case p.starts <- struct{}{}:
		default:
		}
		select {
		case <-p.gate:
		case <-ctx.Done():
			return 0, ctx.Err()
		}
	}
	return p.Source.ReadIndex(ctx, data, off)
}
func (p *aheadProbe) Prefetch(ctx context.Context, start, end int64) error {
	if start >= end || !demand.Speculative(ctx) {
		panic("bad speculative extent")
	}
	p.calls.Add(1)
	return ctx.Err()
}
func TestLazyWindowDepth(t *testing.T) {
	v, a, _, _ := indexedTracks(t)
	x := &aheadProbe{Source: v.Source, starts: make(chan struct{}, 1), gate: make(chan struct{})}
	y := &aheadProbe{Source: a.Source, starts: make(chan struct{}, 1), gate: x.gate}
	v.Source, a.Source = x, y
	l, err := NewLazy(t.Context(), v, a, 0)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(demand.With(t.Context(), false, true), 2*time.Second)
	defer cancel()
	done := make(chan struct{})
	go func() { l.PrepareNext(ctx, 12, false, time.Minute); close(done) }()
	for _, p := range []*aheadProbe{x, y} {
		select {
		case <-p.starts:
		case <-ctx.Done():
			t.Fatal("metadata reads serialized")
		}
	}
	close(x.gate)
	<-done
	for _, p := range []*aheadProbe{x, y} {
		if p.calls.Swap(0) != 1 {
			t.Fatal("cold window must warm one segment")
		}
	}
	for _, tc := range []struct {
		at    int
		limit time.Duration
		count int32
	}{{3, time.Minute, 3}, {7, time.Second, 2}, {10, 499 * time.Millisecond, 0}, {len(l.parts) - 2, time.Minute, 1}} {
		l.PrepareNext(ctx, tc.at, true, tc.limit)
		for _, p := range []*aheadProbe{x, y} {
			if n := p.calls.Swap(0); n != tc.count {
				t.Fatalf("segment %d window %v: got %d ranges, want %d", tc.at, tc.limit, n, tc.count)
			}
		}
	}
}
