// Package cache shares a progressively downloaded representation between HTTP
// readers and a background completion job. Only synced intervals survive restart.
package cache

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"time"

	"vrcvh/internal/api"
	"vrcvh/internal/demand"
	"vrcvh/internal/observe"
)

var (
	upstream    = api.Err(502, "upstream_error", "Media download failed")
	changed     = api.Err(502, "representation_changed", "Origin representation changed")
	storageFull = api.Err(507, "storage_full", "Unable to write media data")
)

type block struct {
	// available is an absolute exclusive offset, including unsynced data.
	available int64
	durable   bool
	written   int64 // bytes already reserved and written, including a withheld final byte
	run       *producer
}

type refreshFlight struct {
	done chan struct{}
	err  error
}

type File struct {
	windows, ahead windowCache
	o              Options
	ctx            context.Context
	cancel         context.CancelFunc
	wg             sync.WaitGroup
	closeOnce      sync.Once
	closeErr       error
	disk           *os.File
	chunks         bool

	mu                          sync.Mutex
	closed                      bool
	err                         error
	notify                      chan struct{}
	size, done                  int64
	linear, probing, negotiated bool
	random                      bool
	blocks                      map[int64]*block
	active, speculative         int
	idle                        map[*producer]struct{}
	etag                        string

	refreshing *refreshFlight
	refreshed  bool
}

func Open(o Options) (*File, error) {
	if o.Client == nil || o.Dir == "" {
		return nil, errors.New("media client and directory required")
	}
	if o.Context == nil {
		o.Context = context.Background()
	}
	if err := os.MkdirAll(o.Dir, 0700); err != nil {
		return nil, err
	}
	f := &File{o: o, size: max(0, o.Size), linear: !o.Seekable || o.Size <= 0, blocks: make(map[int64]*block), etag: StrongETag(o.ETag)}
	f.o.Ranges = nil
	disk, err := openData(f.Path())
	if err != nil {
		return nil, err
	}
	f.disk = disk
	f.chunks = !f.linear && !supportsSparse(disk)
	if err := f.restore(o.Ranges); err != nil {
		disk.Close()
		return nil, err
	}
	f.ctx, f.cancel = context.WithCancel(o.Context)
	return f, nil
}

func (f *File) Path() string { return filepath.Join(f.o.Dir, "media.part") }

func (f *File) Progress() (done, total int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.done, f.size
}

// Failed reports a terminal producer error, not a single reader's disconnect.
func (f *File) Failed() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.err != nil
}

func (f *File) Ready() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.ready()
}

func (f *File) ready() bool { return f.err == nil && f.size > 0 && f.done == f.size }

// start and Close serialize admissions so no new reader can race the last Wait.
func (f *File) start() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return os.ErrClosed
	}
	if f.err != nil {
		return f.err
	}
	if err := f.ctx.Err(); err != nil {
		return err
	}
	f.wg.Add(1)
	return nil
}

func (f *File) Close() error {
	f.closeOnce.Do(func() {
		f.mu.Lock()
		f.closed = true
		f.cancel()
		f.mu.Unlock()
		f.wg.Wait()
		if f.chunks && !f.linear && f.Ready() {
			f.closeErr = f.assemble()
		}
		if err := f.disk.Close(); f.closeErr == nil {
			f.closeErr = err
		}
		if f.closeErr != nil {
			f.mu.Lock()
			f.err = f.closeErr
			f.mu.Unlock()
		}
	})
	return f.closeErr
}

// fail runs with mu held. Only terminal failures invalidate all readers.
func (f *File) fail(err error) {
	if f.err == nil {
		f.err = err
		f.cancel()
		f.signal()
	}
}

// signal runs with mu held. Don't allocate notifications when nobody waits.
func (f *File) signal() {
	if f.notify != nil {
		close(f.notify)
		f.notify = nil
	}
}

func (f *File) wait(ctx context.Context) {
	if f.notify == nil {
		f.notify = make(chan struct{})
	}
	ch := f.notify
	f.mu.Unlock()
	done := observe.NetworkWait(ctx)
	select {
	case <-ctx.Done():
	case <-f.ctx.Done():
	case <-ch:
	}
	done()
	f.mu.Lock()
}

// Bound even the producers queued at the connection manager. Callers above
// the limit wait cancellably without allocating a block or a goroutine.
const maxProducers = 4

type producer struct {
	err             error // final attempt failed; wake current subscribers, not future readers
	ctx, background context.Context
	promote         chan struct{}
	cancel          context.CancelFunc
	readers         map[*subscription]int64 // first byte still needed
	idle            *subscription
	speculative     bool
}

// A subscription spans all the reads and writes of one response, not just
// the intervals during which the reader is blocked waiting for the network.
type subscription struct {
	ctx   context.Context
	run   *producer
	stop  func() bool
	timer *time.Timer
}

func (f *File) clearIdle(p *producer) {
	if p.idle != nil {
		delete(f.idle, p)
		p.idle.stop()
		p.idle.timer.Stop()
		p.idle = nil
	}
}

func (s *subscription) leave(f *File, handoff bool) {
	p := s.run
	if p == nil {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(p.readers, s)
	if len(p.readers) != 0 || p.ctx.Err() != nil {
		return
	}
	if !handoff || s.ctx.Err() != nil {
		p.cancel()
		return
	}
	// A virtual stream makes a series of short ReadAt calls. Keep one
	// cancellable lease across calls, not one callback per sample.
	if f.idle == nil {
		f.idle = make(map[*producer]struct{})
	}
	f.idle[p] = struct{}{}
	p.idle = s
	expire := func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		if p.idle == s {
			p.cancel()
		}
	}
	s.stop = context.AfterFunc(s.ctx, expire)
	s.timer = time.AfterFunc(150*time.Millisecond, expire)
	f.signal()
}

// Re-evaluate the priority before every bandwidth charge. A satisfied
// position loses its boost even before the awakened reader gets scheduled.
func (f *File) priority(b *block) (context.Context, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p := b.run
	var foreground bool
	for s, pos := range p.readers {
		if demand.Speculative(s.ctx) {
			continue
		}
		foreground = true
		if pos >= b.available && demand.Urgent(s.ctx) {
			return p.ctx, true
		}
	}
	if foreground {
		return p.ctx, false
	}
	if p.background == nil {
		p.promote = make(chan struct{})
		p.background = demand.WithPromotion(demand.With(p.ctx, false, true), p.promote)
	}
	return p.background, false
}

// Only the first response's headers serialize unrelated seeks: the server
// may ignore Range. A downgrade changes the start before HTTP headers.
func (f *File) available(s *subscription, pos int64, initial, complete bool) (start, end int64, linear bool, err error) {
	ctx := s.ctx
	f.mu.Lock()
	defer f.mu.Unlock()
	for {
		if f.err != nil {
			return 0, 0, false, f.err
		}
		if err := ctx.Err(); err != nil {
			return 0, 0, false, err
		}
		if err := f.ctx.Err(); err != nil {
			return 0, 0, false, err
		}
		if s.run != nil && s.run.err != nil {
			return 0, 0, false, s.run.err
		}
		start = pos / blockSize * blockSize
		if f.linear {
			start = 0
			if initial {
				pos = 0
			}
		}
		b := f.blocks[start]
		if b != nil && b.run != nil && b.run.ctx.Err() == nil && !b.durable {
			if s.run != b.run {
				f.clearIdle(b.run)
				s.run = b.run
			}
			s.run.readers[s] = pos
			if s.run.promote != nil && !demand.Speculative(ctx) {
				close(s.run.promote)
				s.run.promote, s.run.background = nil, nil
			}
		}
		if b != nil && (b.durable || !complete && b.available > pos) {
			observe.CacheRead(ctx)
			return start, b.available, f.linear, nil
		}
		spec := demand.Speculative(ctx)
		if b != nil && b.run != nil || f.probing {
			f.wait(ctx)
			continue
		}
		if f.active == maxProducers || spec && f.speculative != 0 {
			// A handoff is never allowed to delay an actual reader.
			for p := range f.idle {
				if !spec || p.speculative {
					p.cancel()
					break
				}
			}
			f.wait(ctx)
			continue
		}
		if b == nil {
			b = &block{available: start}
			f.blocks[start] = b
		}
		run, cancel := context.WithCancel(f.ctx)
		b.run = &producer{
			ctx: run, cancel: cancel,
			speculative: spec, readers: map[*subscription]int64{s: pos},
		}
		s.run = b.run
		f.active++
		if spec {
			f.speculative++
		}
		f.probing = !f.negotiated
		f.wg.Add(1)
		go f.download(start, b, f.linear, f.size)
		f.wait(ctx)
	}
}

func (f *File) Complete(ctx context.Context) error {
	if err := f.start(); err != nil {
		return err
	}
	defer f.wg.Done()
	s := subscription{ctx: ctx}
	defer s.leave(f, false)
	for pos := int64(0); ; {
		_, end, linear, err := f.available(&s, pos, false, true)
		if err != nil {
			return err
		}
		_, size := f.Progress()
		if linear || end >= size {
			return nil
		}
		pos = end
	}
}
