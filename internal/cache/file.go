// Package cache shares a progressively downloaded representation between HTTP
// readers and a background completion job. Only synced intervals survive restart.
package cache

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"

	"vrcvh/internal/api"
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
	seek      atomic.Bool
}

type File struct {
	o         Options
	ctx       context.Context
	cancel    context.CancelFunc
	wg        sync.WaitGroup
	closeOnce sync.Once
	closeErr  error
	disk      *os.File
	chunks    bool

	mu                          sync.Mutex
	closed                      bool
	err                         error
	notify                      chan struct{}
	size, done                  int64
	linear, probing, negotiated bool
	blocks                      map[int64]*block
	etag                        string

	refreshMu  sync.Mutex
	refreshed  bool
	refreshErr error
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
	f := &File{o: o, size: max(0, o.Size), linear: !o.Seekable || o.Size <= 0, blocks: make(map[int64]*block), etag: strong(o.ETag)}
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
	select {
	case <-ctx.Done():
	case <-f.ctx.Done():
	case <-ch:
	}
	f.mu.Lock()
}

// available starts at most one producer per aligned block. Only the first
// response's headers serialize unrelated seeks: the server may ignore Range.
// A linear downgrade changes the requested start to zero before HTTP headers.
func (f *File) available(ctx context.Context, pos int64, seek, complete bool) (start, end int64, linear bool, err error) {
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
		if f.linear {
			start = 0
		} else {
			start = pos / blockSize * blockSize
		}
		b := f.blocks[start]
		if b == nil {
			if f.probing {
				f.wait(ctx)
				continue
			}
			b = &block{available: start}
			b.seek.Store(seek)
			f.blocks[start] = b
			f.probing = !f.negotiated
			f.wg.Add(1)
			go f.download(start, b, f.linear, f.size)
		} else if seek {
			b.seek.Store(true)
		}
		if b.durable || !complete && (b.available > pos || f.linear && seek && b.available > 0) {
			return start, b.available, f.linear, nil
		}
		f.wait(ctx)
	}
}

func (f *File) Complete(ctx context.Context) error {
	if err := f.start(); err != nil {
		return err
	}
	defer f.wg.Done()
	for pos := int64(0); ; {
		_, end, linear, err := f.available(ctx, pos, false, true)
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
