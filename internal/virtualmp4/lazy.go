package virtualmp4

import (
	"container/list"
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"unsafe"

	"vrcvh/internal/demand"
	"vrcvh/internal/observe"
)

// Lazy exposes the same interleaved fragments to two players. Only MP4 uses
// the fixed byte slots; HLS serves each fragment's actual extent.
type Lazy struct {
	playlistOnce sync.Once
	vod          []byte
	tracks       [2]*timeline
	parts        []section
	init, sidx   []byte
	cache        lazyCache[File]
	builders     chan struct{}
	failed       atomic.Bool
}

// Budget the retained backing arrays, not the payload bytes they describe.
// The global index bounds the number of keys independently (maxFragments).
const (
	partCacheBytes  = 4 << 20
	trackCacheBytes = 2 << 20
)

func (f *File) retainedBytes() int {
	return int(unsafe.Sizeof(*f)) + cap(f.header) + cap(f.spans)*int(unsafe.Sizeof(span{}))
}

type lazyCache[T any] struct {
	mu     sync.Mutex
	active map[int]*assembly[T]
	ready  map[int]*list.Element
	lru    list.List
	bytes  int
}

type assembly[T any] struct {
	done    chan struct{}
	promote func()
	value   *T
	err     error
	retry   bool
}

type cachedItem[T any] struct {
	key   int
	value *T
	bytes int
}

// Both a fragment and a track can gain a mandatory viewer, directly
// or through their parent. Never promote the viewer's later previews.
func (job *assembly[T]) wait(ctx context.Context) error {
	var parent <-chan struct{}
	if job.promote != nil {
		if demand.Speculative(ctx) {
			parent = demand.Promotion(ctx)
		} else {
			job.promote()
		}
	}
	for {
		select {
		case <-job.done:
			return ctx.Err()
		case <-ctx.Done():
			return ctx.Err()
		case <-parent:
			job.promote()
			parent = nil
		}
	}
}

// A producer runs in its reader's context. Waiters can leave independently,
// or take over if that reader leaves. Hand off even an oversized or already
// evicted success.
func (c *lazyCache[T]) get(ctx context.Context, key, limit int, size func(*T) int, build func(context.Context) (*T, error)) (*T, error) {
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		c.mu.Lock()
		if e := c.ready[key]; e != nil {
			c.lru.MoveToFront(e)
			value := e.Value.(cachedItem[T]).value
			c.mu.Unlock()
			return value, nil
		}
		if job := c.active[key]; job != nil {
			c.mu.Unlock()
			optional := demand.Speculative(ctx)
			if err := job.wait(ctx); err != nil {
				return nil, err
			}
			// A speculative miss is not the mandatory reader's attempt.
			// Share structural errors, including those found by prefetch.
			if job.retry || !optional && job.promote != nil && job.err != nil && !errors.Is(job.err, unsupported) {
				continue
			}
			return job.value, job.err
		}
		if c.active == nil {
			c.active = make(map[int]*assembly[T])
			c.ready = make(map[int]*list.Element)
		}
		job := &assembly[T]{done: make(chan struct{})}
		run := ctx
		if demand.Speculative(ctx) {
			ready := make(chan struct{})
			job.promote = sync.OnceFunc(func() { close(ready) })
			run = demand.WithPromotion(ctx, ready)
		}
		c.active[key] = job
		c.mu.Unlock()

		// Nested jobs have independent waiters. Carry a promotion down
		// from the part without promoting an entire speculative playback.
		if parent := demand.Promotion(ctx); parent != nil && job.promote != nil {
			go func() {
				select {
				case <-parent:
					job.promote()
				case <-job.done:
				}
			}()
		}
		job.value, job.err = build(run)
		job.retry = job.err != nil && ctx.Err() != nil
		c.mu.Lock()
		delete(c.active, key)
		if job.err == nil {
			if n := size(job.value); n <= limit {
				for c.bytes+n > limit {
					old := c.lru.Remove(c.lru.Back()).(cachedItem[T])
					delete(c.ready, old.key)
					c.bytes -= old.bytes
				}
				c.ready[key] = c.lru.PushFront(cachedItem[T]{key, job.value, n})
				c.bytes += n
			}
		}
		close(job.done)
		c.mu.Unlock()
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return job.value, job.err
	}
}

func (l *Lazy) Height() int  { return int(l.tracks[0].movie.Trak.Mdia.Minf.Stbl.Stsd.AvcX.Height) }
func (l *Lazy) Failed() bool { return l.failed.Load() }

func (l *Lazy) part(ctx context.Context, i int) (*File, error) {
	return l.assemble(ctx, i, [2]*track{})
}

func (l *Lazy) assemble(ctx context.Context, i int, initial [2]*track) (*File, error) {
	if l.Failed() {
		return nil, unsupported
	}
	f, err := l.cache.get(ctx, i, partCacheBytes, (*File).retainedBytes, func(ctx context.Context) (*File, error) {
		select {
		case l.builders <- struct{}{}:
			defer func() { <-l.builders }()
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		if l.Failed() {
			return nil, unsupported
		}
		return l.build(ctx, i, initial)
	})
	// Classify the result for each reader, not just the producer. Only
	// invalid media observed by mandatory demand retires the mapping.
	if errors.Is(err, unsupported) && !demand.Speculative(ctx) {
		l.failed.Store(true)
	}
	return f, err
}

func pair(ctx context.Context, fn func(context.Context, int) error) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	var wg sync.WaitGroup
	for i := range 2 {
		wg.Go(func() {
			if err := fn(ctx, i); err != nil {
				cancel(trackError(i, err))
			}
		})
	}
	wg.Wait()
	return context.Cause(ctx)
}

// NewLazy returns nil, nil for a non-indexed pair or a pair with at most
// minReferences entries. Use zero to enable short indexed inputs as well.
func NewLazy(ctx context.Context, video, audio Input, minReferences int) (*Lazy, error) {
	l := &Lazy{builders: make(chan struct{}, 8)}
	err := pair(ctx, func(ctx context.Context, i int) error {
		var err error
		end := observe.Start(ctx, [2]string{"video_index", "audio_index"}[i])
		l.tracks[i], err = globalIndex(ctx, [2]Input{video, audio}[i], i == 0)
		end(err)
		return err
	})
	if err != nil {
		return nil, err
	}
	v, a := l.tracks[0], l.tracks[1]
	if v == nil || a == nil || len(v.refs)+len(a.refs) <= minReferences {
		return nil, nil
	}
	// Only lazy output carries video SAP values into a new sidx.
	if v.scale != v.mediaScale() {
		return nil, unsupported
	}
	end := observe.Start(ctx, "first_segment")
	defer func() { end(err) }()
	var first [2]*track
	err = pair(ctx, func(ctx context.Context, i int) error {
		var err error
		first[i], err = l.tracks[i].metadata(ctx, 0, true)
		return err
	})
	if err != nil {
		return nil, err
	}
	if err = l.sections(); err != nil {
		return nil, err
	}
	if l.init, err = l.initSegment(); err != nil {
		return nil, err
	}
	if err = l.layout(); err != nil {
		return nil, err
	}
	if _, err = l.assemble(ctx, 0, first); err != nil {
		return nil, err
	}
	err = ctx.Err()
	return l, err
}
