// Package bandwidth schedules upstream connections and bytes on both sides
// of the cache. Call Wait only at a network boundary, not on internal copies.
package bandwidth

import (
	"container/list"
	"context"
	"sync"
	"time"

	"vrcvh/internal/settings"
)

type Flow struct {
	Upload, Background, Auto, Seek bool
	Stream, Source, Proxy          string
}

func (f Flow) priority() int {
	switch {
	case f.Background && f.Auto:
		return 3
	case f.Background:
		return 2
	case f.Seek:
		return 0
	default:
		return 1
	}
}

type request struct {
	flow            Flow
	ctx             context.Context
	remaining, size int
	connection      bool
	done            chan error
}

// Each stream gets one turn per round, regardless of parallel range requests.
type streamQueue struct {
	stream   string
	requests []*request
}

type Manager struct {
	values           *settings.Values
	mu               sync.Mutex
	closed, paused   bool
	connections      map[string]int64
	buckets          map[key]*bucket
	sources, proxies map[string]int64
	sweep            time.Time
	queues           [4]list.List
	timer            *time.Timer
	meter            meter
}

func New(values *settings.Values) *Manager {
	return &Manager{
		values:      values,
		connections: make(map[string]int64),
		buckets:     make(map[key]*bucket),
		sources:     namedRates(values.Get("bandwidth.sources")),
		proxies:     namedRates(values.Get("bandwidth.proxies")),
	}
}

func (m *Manager) Paused() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.paused
}

func (m *Manager) Pause(pause bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.paused = pause
	if !pause {
		m.dispatch()
	}
}

func (m *Manager) Close() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.closed = true
	if m.timer != nil {
		m.timer.Stop()
	}
	for i := range m.queues {
		q := &m.queues[i]
		for el := q.Front(); el != nil; el = el.Next() {
			for _, req := range el.Value.(*streamQueue).requests {
				req.done <- context.Canceled
			}
		}
		q.Init()
	}
}

// Acquire reserves one upstream connection. Stream identifies the video, not
// the particular reader, so parallel ranges also share the per-video limit.
func (m *Manager) Acquire(ctx context.Context, flow Flow) (func(), error) {
	if flow.Upload {
		return func() {}, ctx.Err()
	}
	if err := m.wait(request{flow: flow, ctx: ctx, connection: true}); err != nil {
		return nil, err
	}
	return sync.OnceFunc(func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		m.connections[flow.Stream]--
		if m.connections[flow.Stream] == 0 {
			delete(m.connections, flow.Stream)
		}
		if m.timer != nil {
			m.dispatch()
		}
	}), nil
}

// Wait allows n bytes to cross the boundary. Requests larger than the burst
// are paid for incrementally.
func (m *Manager) Wait(ctx context.Context, flow Flow, n int) error {
	if n <= 0 {
		return ctx.Err()
	}
	return m.wait(request{ctx: ctx, flow: flow, remaining: n, size: n})
}

func (m *Manager) grant(now time.Time, r *request, quantum int) bool {
	f := r.flow
	if f.Background && m.paused {
		return false
	}
	if r.connection {
		n := m.connections[f.Stream]
		if n == 0 && int64(len(m.connections)) >= m.values.Int("download.concurrent") || n >= m.values.Int("download.connections_per_video") {
			return false
		}
		m.connections[f.Stream]++
		return true
	}
	n := m.take(now, f, min(r.remaining, quantum))
	r.remaining -= n
	if r.remaining == 0 {
		m.meter.record(now, f, r.size)
	}
	return n > 0
}

func (m *Manager) wait(r request) error {
	m.mu.Lock()
	if err := r.ctx.Err(); err != nil {
		m.mu.Unlock()
		return err
	}
	if m.closed {
		m.mu.Unlock()
		return context.Canceled
	}
	// The common case (including unlimited traffic) needs no scheduler,
	// timers or channel. Queue only behind equal or higher priority work.
	p := r.flow.priority()
	queued := false
	for i := 0; i <= p; i++ {
		queued = queued || m.queues[i].Len() != 0
	}
	if !queued && m.grant(time.Now(), &r, r.size) && r.remaining == 0 {
		m.mu.Unlock()
		return nil
	}
	return m.enqueue(r, p, queued)
}

// Keep requests that complete immediately on the caller's stack.
func (m *Manager) enqueue(r request, p int, queued bool) error {
	q := &m.queues[p]
	var c *streamQueue
	for el := q.Front(); el != nil; el = el.Next() {
		if candidate := el.Value.(*streamQueue); candidate.stream == r.flow.Stream {
			c = candidate
			break
		}
	}
	if c == nil {
		c = &streamQueue{stream: r.flow.Stream}
		q.PushBack(c)
	}
	r.done = make(chan error, 1)
	c.requests = append(c.requests, &r)
	if queued {
		m.dispatch()
	} else {
		m.schedule()
	}
	m.mu.Unlock()
	select {
	case err := <-r.done:
		return err
	case <-r.ctx.Done():
		// Serialize cancellation and a concurrent grant: a granted permit must
		// always reach the caller, which owns its release.
		m.mu.Lock()
		m.dispatch()
		m.mu.Unlock()
		return <-r.done
	}
}

func (m *Manager) schedule() {
	if m.timer == nil {
		interval := max(time.Millisecond, min(20*time.Millisecond, m.values.Duration("bandwidth.burst")))
		m.timer = time.AfterFunc(interval, func() {
			m.mu.Lock()
			defer m.mu.Unlock()
			m.timer = nil
			m.dispatch()
		})
	}
}

func (m *Manager) dispatch() {
	now := time.Now()
	for i := range m.queues {
		q := &m.queues[i]
		for {
			progress := false
			for el, left := q.Front(), q.Len(); left > 0; left-- {
				next := el.Next()
				c := el.Value.(*streamQueue)
				requests := c.requests
				c.requests = requests[:0]
				granted := false
				for _, r := range requests {
					if err := r.ctx.Err(); err != nil {
						r.done <- err
						continue
					}
					quantum := 32 << 10
					if q.Len() == 1 {
						quantum = r.remaining
					}
					if !granted && m.grant(now, r, quantum) {
						granted, progress = true, true
						if r.remaining == 0 {
							r.done <- nil
							continue
						}
					}
					c.requests = append(c.requests, r)
				}
				clear(requests[len(c.requests):])
				if len(c.requests) == 0 {
					q.Remove(el)
				} else if granted {
					q.MoveToBack(el)
				}
				el = next
			}
			if !progress || q.Len() == 0 {
				break
			}
		}
		// Pause(false), cancellation and shutdown wake paused work directly.
		if q.Len() > 0 && !(m.paused && i >= 2) {
			m.schedule()
		}
	}
}
