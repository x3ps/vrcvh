package resolver

import (
	"context"
	"crypto/sha256"
	"slices"
	"sync"
	"time"

	"vrcvh/internal/credentials"
	"vrcvh/internal/egress"
	"vrcvh/internal/observe"
)

const (
	extractionTTL   = 10 * time.Second
	extractionLimit = 32
)

type extractionKey struct {
	url, cookies                  [sha256.Size]byte
	exit, scope, profile, service string
	generation                    int64
}

func keyForExtraction(raw, exit string, sel credentials.Selection) extractionKey {
	return extractionKey{
		url: sha256.Sum256([]byte(raw)), cookies: sha256.Sum256(sel.Cookies),
		exit: exit, scope: sel.Scope, profile: sel.Profile, service: sel.Service, generation: sel.Generation,
	}
}

type extractionPool struct {
	mu      sync.Mutex
	entries map[extractionKey]*extraction
	work    context.Context
	stop    context.CancelFunc
	jobs    sync.WaitGroup
}

type extraction struct {
	done    chan struct{}
	cancel  context.CancelFunc
	waiters int
	src     Source
	err     error
	until   time.Time
	timer   *time.Timer
}

// Probe and selection mutate formats and their nested fields independently.
func cloneSource(src Source) Source {
	src.Formats = slices.Clone(src.Formats)
	for i := range src.Formats {
		f := &src.Formats[i]
		f.Headers = f.Headers.Clone()
		f.Fragments = slices.Clone(f.Fragments)
		f.Manifest = slices.Clone(f.Manifest)
		f.Prefix = slices.Clone(f.Prefix)
	}
	return src
}

// Close releases cached capabilities and joins all shared extractor jobs,
// including jobs that were invalidated while serving existing callers.
func (r *Resolver) Close() {
	p := &r.flights
	p.mu.Lock()
	if p.work == nil {
		p.work, p.stop = context.WithCancel(context.Background())
	}
	p.stop()
	for key := range p.entries {
		p.remove(key)
	}
	p.mu.Unlock()
	p.jobs.Wait()
}

// Invalidate forgets this exact authorization and exit. Existing waiters may
// finish, but an invalidated flight cannot publish over its replacement.
func (r *Resolver) Invalidate(raw, exit string, sel credentials.Selection) {
	key := keyForExtraction(raw, exit, sel)
	p := &r.flights
	p.mu.Lock()
	p.remove(key)
	p.mu.Unlock()
}

func (p *extractionPool) remove(key extractionKey) {
	if f := p.entries[key]; f != nil && f.timer != nil {
		f.timer.Stop()
	}
	delete(p.entries, key)
}

func (p *extractionPool) makeRoom() bool {
	if p.entries == nil {
		p.entries = make(map[extractionKey]*extraction)
	}
	if len(p.entries) < extractionLimit {
		return true
	}
	var oldest extractionKey
	var until time.Time
	for key, f := range p.entries {
		if f.timer != nil && (until.IsZero() || f.until.Before(until)) {
			oldest, until = key, f.until
		}
	}
	if until.IsZero() {
		return false
	}
	p.remove(oldest)
	return true
}

func (r *Resolver) extractSource(ctx context.Context, raw string, route *egress.Route, sel credentials.Selection) (Source, error) {
	info, err := r.extract(ctx, raw, "", route, sel)
	if err != nil {
		return Source{}, err
	}
	src, err := info.source()
	if err != nil {
		return Source{}, err
	}
	src.expiry()
	return src, nil
}

func (r *Resolver) shared(ctx context.Context, raw, exit string, route *egress.Route, sel credentials.Selection) (Source, error) {
	if err := ctx.Err(); err != nil {
		return Source{}, err
	}
	key := keyForExtraction(raw, exit, sel)
	p := &r.flights
	p.mu.Lock()
	if p.work == nil {
		p.work, p.stop = context.WithCancel(context.Background())
	} else if err := p.work.Err(); err != nil {
		p.mu.Unlock()
		return Source{}, err
	}
	f := p.entries[key]
	if f != nil && f.timer != nil {
		if time.Now().Before(f.until) {
			p.mu.Unlock()
			observe.Start(ctx, "extract_hit")(nil)
			return cloneSource(f.src), nil
		}
		p.remove(key)
		f = nil
	}
	var end func(error)
	if f == nil {
		// Only the job owns the extractor proxy. A departing leader may
		// close idle connections and clear its cookie buffer immediately.
		work, cancel := context.WithTimeout(p.work, 45*time.Second)
		f = &extraction{done: make(chan struct{}), cancel: cancel}
		if p.makeRoom() {
			p.entries[key] = f
		}
		sel.Cookies = slices.Clone(sel.Cookies)
		p.jobs.Go(func() {
			src, err := r.extractSource(work, raw, route, sel)
			clear(sel.Cookies)
			cancel()
			p.finish(key, f, src, err)
		})
	} else {
		end = observe.Start(ctx, "extract_wait")
	}
	f.waiters++
	p.mu.Unlock()

	select {
	case <-f.done:
		err := stageError(ctx, f.err)
		if end != nil {
			end(err)
		}
		if err != nil {
			return Source{}, err
		}
		return cloneSource(f.src), nil
	case <-ctx.Done():
		if end != nil {
			end(ctx.Err())
		}
		p.mu.Lock()
		f.waiters--
		cancel := f.cancel
		last := f.waiters == 0 && cancel != nil
		if last && p.entries[key] == f {
			delete(p.entries, key)
		}
		p.mu.Unlock()
		if last {
			cancel()
			<-f.done // wait for proxy shutdown and private workspace cleanup
		}
		return Source{}, ctx.Err()
	}
}

func (p *extractionPool) finish(key extractionKey, f *extraction, src Source, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	f.src, f.err, f.cancel = src, err, nil
	close(f.done)
	if p.entries[key] != f {
		return
	}
	now := time.Now()
	if err != nil || src.Live || !now.Before(src.ExpiresAt) {
		delete(p.entries, key)
		return
	}
	f.until = now.Add(min(extractionTTL, src.ExpiresAt.Sub(now)))
	f.timer = time.AfterFunc(time.Until(f.until), func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		if p.entries[key] == f {
			delete(p.entries, key)
		}
	})
}
