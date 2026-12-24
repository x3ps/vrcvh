package cache

import (
	"context"
	"io"
	"os"

	"vrcvh/internal/demand"
	"vrcvh/internal/observe"
)

// ReadAt follows io.ReaderAt semantics over shared progressive downloads.
// Cancelling one reader does not interrupt the producers serving others.
func (f *File) ReadAt(ctx context.Context, p []byte, off int64) (int, error) {
	return f.readAt(ctx, p, off, false)
}

// ReadIndex fetches exactly the requested metadata window, without filling
// aligned blocks or recording these bytes as progress toward a complete file.
func (f *File) ReadIndex(ctx context.Context, p []byte, off int64) (int, error) {
	return f.readAt(ctx, p, off, true)
}

func (f *File) readAt(ctx context.Context, p []byte, off int64, index bool) (int, error) {
	if err := f.start(); err != nil {
		return 0, err
	}
	defer f.wg.Done()
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if off < 0 {
		return 0, os.ErrInvalid
	}
	if len(p) == 0 {
		return 0, nil
	}
	f.mu.Lock()
	size, ready := f.size, f.ready()
	if f.linear && !ready {
		f.mu.Unlock()
		return 0, upstream
	}
	if off >= size {
		f.mu.Unlock()
		return 0, io.EOF
	}
	// Never let an origin ignoring Range change the layout under readers.
	f.random = true
	var short error
	if int64(len(p)) > size-off {
		p = p[:size-off]
		short = io.EOF
	}
	end := off + int64(len(p))
	local := !index || ready || f.covers(off, end)
	ahead := !ready && (len(f.ahead.recent) != 0 || len(f.ahead.active) != 0)
	f.mu.Unlock()

	if !local {
		if err := f.readWindow(ctx, p, off, size); err != nil {
			return 0, err
		}
		return len(p), short
	}
	var c cursor
	defer c.close()
	if index {
		// The entire window is already published. A short-lived metadata
		// context must not take over a payload producer's handoff lease.
		observe.CacheRead(ctx)
		for n := 0; n < len(p); {
			start := off / blockSize * blockSize
			count := min(int64(len(p)-n), blockSize-(off-start))
			m, err := c.read(f, p[n:n+int(count)], off, start, f.linear)
			n += m
			if err != nil {
				return n, err
			}
			off += int64(m)
		}
		return len(p), short
	}
	s := subscription{ctx: ctx}
	handoff := false
	defer func() { s.leave(f, handoff) }()
	for n := 0; n < len(p); {
		if ahead {
			ok, err := f.readAhead(ctx, p[n:], Range{off, end})
			if err != nil {
				return n, err
			}
			if ok {
				demand.Satisfied(ctx)
				return len(p), short
			}
		}
		start, end, linear, err := f.available(&s, off, false, false)
		if err != nil {
			return n, err
		}
		count := min(int64(len(p)-n), end-off)
		m, err := c.read(f, p[n:n+int(count)], off, start, linear)
		if n == 0 && m > 0 {
			demand.Satisfied(ctx)
		}
		n += m
		if err != nil {
			return n, err
		}
		off += int64(m)
	}
	handoff = true
	return len(p), short
}

func (f *File) readAhead(ctx context.Context, dst []byte, r Range) (bool, error) {
	f.mu.Lock()
	if f.err != nil || f.ready() || f.covers(r.Start, r.End) {
		err := f.err
		f.mu.Unlock()
		return false, err
	}
	if data := f.ahead.lookup(r); data != nil {
		f.mu.Unlock()
		observe.CacheRead(ctx)
		copy(dst, data)
		return true, nil
	}
	for _, w := range f.ahead.active {
		if w.readers > 0 && w.Start <= r.Start && r.End <= w.End {
			w.join(ctx)
			f.mu.Unlock()
			if err := f.waitWindow(ctx, dst, r, w); err == nil {
				return true, nil
			}
			// A failed preview is not a failed payload request.
			f.mu.Lock()
			err := f.err
			f.mu.Unlock()
			if err == nil {
				err = ctx.Err()
			}
			if err == nil {
				err = f.ctx.Err()
			}
			return false, err
		}
	}
	f.mu.Unlock()
	return false, nil
}
