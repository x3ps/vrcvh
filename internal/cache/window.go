package cache

import (
	"context"
	"slices"

	"vrcvh/internal/demand"
	"vrcvh/internal/observe"
)

// covers checks published bytes, not file length or even bytes written: a
// producer withholds its last byte until the response is verified. With mu
// held and random access pinned, available intervals can only grow.
func (f *File) covers(pos, end int64) bool {
	for pos < end {
		b := f.blocks[pos/blockSize*blockSize]
		if b == nil || b.available <= pos {
			return false
		}
		pos = b.available
	}
	return true
}

// Per File, protected by File.mu. Keep the small forward reads hot without
// retaining a large moov or an unbounded number of tiny box headers.
const (
	windowBytes = 512 << 10
	aheadBytes  = 8 << 20
	windowCount = 64
)

type windowCache struct {
	active []*windowFetch
	recent []indexWindow // least recently used first
	bytes  int
}

type indexWindow struct {
	Range
	data []byte
}

type windowFetch struct {
	indexWindow
	readers int
	promote chan struct{}
	cancel  context.CancelFunc
	done    chan struct{}
	err     error
}

func (w *windowFetch) join(ctx context.Context) {
	w.readers++
	if !demand.Speculative(ctx) {
		w.foreground()
	}
}

func (w *windowFetch) foreground() {
	if w.promote != nil {
		close(w.promote)
		w.promote = nil
	}
}

func (c *windowCache) lookup(r Range) []byte {
	for i := len(c.recent) - 1; i >= 0; i-- {
		w := c.recent[i]
		if w.Start <= r.Start && r.End <= w.End {
			copy(c.recent[i:], c.recent[i+1:])
			c.recent[len(c.recent)-1] = w
			return w.data[r.Start-w.Start : r.End-w.Start]
		}
	}
	return nil
}

func (c *windowCache) remember(w indexWindow, limit int) {
	if len(w.data) > limit {
		return
	}
	c.bytes += len(w.data)
	n := 0
	for c.bytes > limit || len(c.recent)-n >= windowCount {
		c.bytes -= len(c.recent[n].data)
		n++
	}
	c.recent = append(slices.Delete(c.recent, 0, n), w)
}

func (f *File) readWindow(ctx context.Context, p []byte, off, size int64) error {
	// Only the original probe's strong validator authenticates its bytes.
	// A validator discovered later by a range request is not sufficient.
	if prefix := f.o.Prefix; off < int64(len(prefix)) && int64(len(prefix)) <= size && StrongETag(f.o.ETag) != "" {
		n := copy(p, prefix[off:])
		observe.CacheRead(ctx)
		p, off = p[n:], off+int64(n)
		if len(p) == 0 {
			return nil
		}
	}
	return f.fetchWindow(ctx, p, Range{off, off + int64(len(p))}, size, &f.windows)
}

// Prefetch stages only the requested source extent. These windows are not
// committed blocks and cannot trigger publication, eviction or auto-saving.
func (f *File) Prefetch(ctx context.Context, start, end int64) error {
	if err := f.start(); err != nil {
		return err
	}
	defer f.wg.Done()
	f.mu.Lock()
	size := f.size
	if f.etag == "" || f.linear || start < 0 || end > size || end <= start || end-start > aheadBytes {
		f.mu.Unlock()
		return nil
	}
	f.random = true
	for start < end {
		b := f.blocks[start/blockSize*blockSize]
		if b == nil || b.available <= start {
			break
		}
		start = b.available
	}
	f.mu.Unlock()
	if start >= end {
		return nil
	}
	return f.fetchWindow(demand.With(ctx, false, true), nil, Range{start, end}, size, &f.ahead)
}

func (f *File) fetchWindow(ctx context.Context, p []byte, r Range, size int64, c *windowCache) error {
	limit, concurrent := windowBytes, maxProducers
	if c == &f.ahead {
		limit, concurrent = aheadBytes, 1
	}
	f.mu.Lock()
	for {
		if err := f.err; err != nil {
			f.mu.Unlock()
			return err
		}
		if err := ctx.Err(); err != nil {
			f.mu.Unlock()
			return err
		}
		if err := f.ctx.Err(); err != nil {
			f.mu.Unlock()
			return err
		}
		if data := c.lookup(r); data != nil {
			f.mu.Unlock()
			observe.CacheRead(ctx)
			copy(p, data)
			return nil
		}
		for _, w := range c.active {
			if w.Start <= r.Start && r.End <= w.End && w.readers > 0 {
				w.join(ctx)
				f.mu.Unlock()
				return f.waitWindow(ctx, p, r, w)
			}
		}
		if len(c.active) < concurrent {
			break
		}
		f.wait(ctx)
	}
	// The caller may immediately reuse p after cancellation. Only the
	// producer owns the backing array until it publishes a complete result.
	run, cancel := context.WithCancel(context.WithoutCancel(ctx))
	w := &windowFetch{
		indexWindow: indexWindow{Range: r},
		readers:     1,
		cancel:      cancel,
		done:        make(chan struct{}),
	}
	// Priority can change before the GET, but the window remains optional.
	speculative := demand.Speculative(ctx)
	if speculative {
		w.promote = make(chan struct{})
		run = demand.WithPromotion(run, w.promote)
	}
	c.active = append(c.active, w)
	f.wg.Go(func() {
		w.data = make([]byte, r.End-r.Start)
		err := f.index(run, w.data, r.Start, size, speculative)
		cancel()
		f.mu.Lock()
		defer f.mu.Unlock()
		i := slices.Index(c.active, w)
		c.active = slices.Delete(c.active, i, i+1)
		if err == nil && w.readers > 0 {
			c.remember(w.indexWindow, limit)
		}
		w.err = err
		close(w.done)
		f.signal()
	})
	f.mu.Unlock()
	return f.waitWindow(ctx, p, r, w)
}

func (f *File) waitWindow(ctx context.Context, p []byte, r Range, w *windowFetch) error {
	stop := observe.NetworkWait(ctx)
	// The assembly may acquire a mandatory waiter after this ReadIndex
	// has already blocked on a connection or a byte payment.
	for promote := demand.Promotion(ctx); ; promote = nil {
		select {
		case <-promote:
			f.mu.Lock()
			w.foreground()
			f.mu.Unlock()
			continue
		case <-w.done:
		case <-ctx.Done():
		case <-f.ctx.Done():
		}
		break
	}
	stop()
	f.mu.Lock()
	w.readers--
	if w.readers == 0 {
		w.cancel()
	}
	err := f.err
	if err == nil {
		err = ctx.Err()
	}
	if err == nil {
		err = f.ctx.Err()
	}
	if err == nil {
		err = w.err
	}
	f.mu.Unlock()
	if err == nil {
		copy(p, w.data[r.Start-w.Start:r.End-w.Start])
	}
	return err
}
