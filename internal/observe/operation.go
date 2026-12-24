// Package observe records local playback timings, never source or ticket data.
package observe

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"vrcvh/internal/api"
)

type key struct{}
type operation struct {
	mu          sync.Mutex
	first, last string
}
type trace struct {
	op  *operation
	log *slog.Logger
}

var sequence atomic.Uint64

func With(ctx context.Context, logger *slog.Logger, player string) context.Context {
	if logger == nil || !logger.Enabled(ctx, slog.LevelDebug) {
		return ctx
	}
	return context.WithValue(ctx, key{}, trace{new(operation), logger.With("op", sequence.Add(1), "player", player)})
}

func Attempt(ctx context.Context, n int, route string, height int) context.Context {
	t, ok := ctx.Value(key{}).(trace)
	if !ok {
		return ctx
	}
	t.log = t.log.With("attempt", n, "route", route, "height", height)
	return context.WithValue(ctx, key{}, t)
}

var (
	Primary = errors.New("primary_timeout")
	Reserve = errors.New("reserve_timeout")
	Index   = errors.New("index_timeout")
)

func reason(ctx context.Context, err error) string {
	if err == nil {
		return "ok"
	}
	switch context.Cause(ctx) {
	case Primary:
		return "primary_timeout"
	case Reserve:
		return "reserve_timeout"
	case Index:
		return "index_timeout"
	case context.DeadlineExceeded:
		return "request_timeout"
	case context.Canceled:
		return "client_cancelled"
	}
	switch {
	case errors.Is(err, context.Canceled):
		return "cancelled"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	}
	var status *api.Error
	if errors.As(err, &status) {
		switch status.Code {
		case "range_unavailable", "unsupported_format", "no_compatible_format", "transcode_busy", "storage_full", "representation_changed", "credentials_required", "denied", "preparation_timeout":
			return status.Code
		}
	}
	return "unavailable"
}

// Start accepts only static stage labels. The returned function is safe to
// call from concurrent track probes on the same operation.
func Start(ctx context.Context, stage string) func(error) {
	t, ok := ctx.Value(key{}).(trace)
	if !ok {
		return func(error) {}
	}
	start := time.Now()
	return func(err error) {
		result := reason(ctx, err)
		var remain time.Duration
		if end, ok := ctx.Deadline(); ok {
			remain = max(0, time.Until(end))
		}
		op := t.op
		op.mu.Lock()
		defer op.mu.Unlock()
		if err != nil {
			op.last = stage + ":" + result
			if op.first == "" {
				op.first = op.last
			}
		}
		t.log.DebugContext(ctx, "playback", "stage", stage, "elapsed", time.Since(start), "remaining", remain, "result", result, "first_error", op.first, "last_error", op.last)
	}
}
