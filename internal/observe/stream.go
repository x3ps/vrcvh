package observe

import (
	"context"
	"sync/atomic"
	"time"
)

type streamKey struct{}

type streamStats struct {
	read atomic.Bool
	wait atomic.Int64
}

// WithStream attaches counters to the reader, never to the shared producer.
func WithStream(ctx context.Context) context.Context {
	return context.WithValue(ctx, streamKey{}, new(streamStats))
}

func CacheRead(ctx context.Context) {
	if stats, ok := ctx.Value(streamKey{}).(*streamStats); ok {
		stats.read.Store(true)
	}
}

// NetworkWait counts time blocked on upstream data, including shared downloads
// and their bandwidth limits, not disk reads or writes to the viewer.
func NetworkWait(ctx context.Context) func() {
	stats, ok := ctx.Value(streamKey{}).(*streamStats)
	if !ok {
		return func() {}
	}
	start := time.Now()
	return func() { stats.wait.Add(int64(time.Since(start))) }
}

// StreamCache reports a hit only when all requested data was available.
func StreamCache(ctx context.Context) (string, time.Duration) {
	if stats, ok := ctx.Value(streamKey{}).(*streamStats); ok {
		if wait := stats.wait.Load(); wait > 0 {
			return "miss", time.Duration(wait)
		}
		if stats.read.Load() {
			return "hit", 0
		}
	}
	return "none", 0
}
