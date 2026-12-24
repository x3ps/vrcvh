package server

import (
	"context"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"vrcvh/internal/cache"
	"vrcvh/internal/demand"
)

const seekQuiet = 150 * time.Millisecond

// Positions are in output bytes or playlist sequence numbers. The lifetime of
// a speculative read is independent of every mandatory HTTP response.
type playhead struct {
	mu      sync.Mutex
	current *position
	cancel  context.CancelFunc
}
type position struct {
	start, end                  int64
	delivered                   atomic.Int64
	segment, urgent, sequential bool
}

func (h *playhead) move(start, end int64, segment bool) *position {
	h.mu.Lock()
	defer h.mu.Unlock()
	last := h.current
	pos := &position{start: start, end: end, segment: segment, urgent: last == nil}
	if last != nil {
		same := start == last.start
		if segment {
			pos.sequential = start == last.start+1 || same && last.sequential
			pos.urgent = !same && !pos.sequential
		} else {
			const gap = 128 << 10
			cursor := last.start + last.delivered.Load()
			pos.urgent = !same && (start-cursor > gap || cursor-start > gap) && (start-last.end > gap || last.end-start > gap)
		}
	}
	if h.cancel != nil {
		h.cancel()
		h.cancel = nil
	}
	h.current = pos
	return pos
}

func (ss *session) position(r *http.Request) *position {
	if r.Method != http.MethodGet {
		return nil
	}
	t := ss.task
	name := r.PathValue("name")
	size := t.v.Size
	if p := t.processing; p != nil {
		if p.segments != nil {
			if p.lazy == nil {
				return nil
			}
			i, ok := p.lazy.MediaIndex(name)
			if !ok {
				return nil
			}
			return ss.head.move(int64(i), int64(i+1), true)
		}
		if p.movie != nil {
			size = p.movie.Size()
		}
	}
	if name != t.name || size <= 0 {
		return nil
	}
	span, status := cache.Selection(r.Header.Get("Range"), size)
	// A small end-of-file read is normally a demuxer probing the index.
	if status == 416 || status == 206 && span.End == size && span.Start > 0 && size-span.Start <= 128<<10 {
		return nil
	}
	return ss.head.move(span.Start, span.End, false)
}

// Register while this HTTP request still holds a reader reference. Disposal
// cancels the session and waits for both the timer and any in-flight read.
func (ss *session) schedule(pos *position, run func(context.Context)) {
	h := &ss.head
	h.mu.Lock()
	defer h.mu.Unlock()
	if pos != h.current || ss.ctx.Err() != nil {
		return
	}
	ctx, cancel := context.WithCancel(ss.ctx)
	h.cancel = cancel
	ss.task.readers.Go(func() {
		defer cancel()
		timer := time.NewTimer(seekQuiet)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		if ctx.Err() == nil {
			run(demand.With(ctx, false, true))
		}
	})
}
