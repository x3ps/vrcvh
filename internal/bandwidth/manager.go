// Package bandwidth schedules upstream connections and bytes on both sides
// of the cache. Call Wait only at a network boundary, not on internal copies.
package bandwidth

import (
	"container/list"
	"context"
	"slices"
	"sync"
	"time"

	"vrcvh/internal/demand"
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

// Bound scheduler work independently for each resource and priority. A burst
// of connection requests must never prevent an existing reader from paying
// for bytes and releasing its connection.
const queueLimit = 64

type priorityQueue struct {
	streams list.List
	slots   chan struct{}
	skipped int
}

type scheduler [4]priorityQueue

func (s *scheduler) empty() bool {
	for i := range s {
		if s[i].streams.Len() != 0 {
			return false
		}
	}
	return true
}

type Manager struct {
	values           *settings.Values
	mu               sync.Mutex
	closed, paused   bool
	shutdown         chan struct{}
	permitChanged    chan struct{}
	connections      map[string]int64
	buckets          map[key]*bucket
	sources, proxies map[string]int64
	sweep            time.Time
	permits          scheduler
	downloads        scheduler
	uploads          scheduler
	timer            *time.Timer
	meter            meter
}

func New(values *settings.Values) *Manager {
	return &Manager{
		values:      values,
		shutdown:    make(chan struct{}),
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
		now := time.Now()
		m.dispatch(now, &m.permits)
		m.wakePermits()
		m.dispatch(now, &m.downloads)
		m.dispatch(now, &m.uploads)
	}
}

func (m *Manager) wakePermits() {
	if m.permitChanged != nil {
		close(m.permitChanged)
		m.permitChanged = nil
	}
}

func (m *Manager) Close() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return
	}
	close(m.shutdown)
	m.closed = true
	if m.timer != nil {
		m.timer.Stop()
	}
	for _, s := range []*scheduler{&m.permits, &m.downloads, &m.uploads} {
		for i := range s {
			q := &s[i].streams
			for el := q.Front(); el != nil; el = el.Next() {
				for _, req := range el.Value.(*streamQueue).requests {
					req.done <- context.Canceled
				}
			}
			q.Init()
		}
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
		if !m.permits.empty() {
			m.dispatch(time.Now(), &m.permits)
		}
		m.wakePermits()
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
	s := &m.downloads
	if r.connection {
		s = &m.permits
	} else if r.flow.Upload {
		s = &m.uploads
	}
	var promote <-chan struct{}
	if r.flow.Background {
		promote = demand.Promotion(r.ctx)
		if r.promoted(promote) {
			promote = nil
		}
	}
	// The uncontended path needs neither a channel nor a timer. Even a
	// seek must respect a pending ordinary turn under sustained contention.
	if s.empty() && m.grant(time.Now(), &r, r.size) && r.remaining == 0 {
		m.mu.Unlock()
		return nil
	}
	return m.enqueue(s, r, promote)
}

func (r *request) promoted(ready <-chan struct{}) bool {
	select {
	case <-ready:
		r.flow.Background, r.flow.Auto, r.flow.Seek = false, false, false
		return true
	default:
		return false
	}
}

// Keep requests that complete immediately on the caller's stack.
func (m *Manager) enqueue(s *scheduler, r request, promote <-chan struct{}) error {
	for {
		if m.closed || r.ctx.Err() != nil {
			m.mu.Unlock()
			if err := r.ctx.Err(); err != nil {
				return err
			}
			return context.Canceled
		}
		if promote != nil && r.promoted(promote) {
			promote = nil
		}
		q := &s[r.flow.priority()]
		if q.slots == nil {
			q.slots = make(chan struct{}, queueLimit)
		}
		select {
		case q.slots <- struct{}{}:
		default:
			// An entire class may be waiting on one stream's cap.
			now := time.Now()
			m.dispatch(now, s)
			if m.grant(now, &r, r.size) && r.remaining == 0 {
				m.mu.Unlock()
				return nil
			}
			var changed <-chan struct{}
			if r.connection {
				if m.permitChanged == nil {
					m.permitChanged = make(chan struct{})
				}
				changed = m.permitChanged
			}
			m.mu.Unlock()
			select {
			case q.slots <- struct{}{}:
				m.mu.Lock()
				if m.closed || r.ctx.Err() != nil {
					<-q.slots
					continue
				}
				if promote != nil && r.promoted(promote) {
					promote = nil
					<-q.slots
					continue
				}
			case <-changed:
				m.mu.Lock()
				continue
			case <-promote:
				m.mu.Lock()
				continue
			case <-r.ctx.Done():
				return r.ctx.Err()
			case <-m.shutdown:
				return context.Canceled
			}
		}
		el := q.streams.Front()
		for el != nil && el.Value.(*streamQueue).stream != r.flow.Stream {
			el = el.Next()
		}
		if el == nil {
			el = q.streams.PushBack(&streamQueue{stream: r.flow.Stream})
		}
		c := el.Value.(*streamQueue)
		if r.done == nil {
			r.done = make(chan error, 1)
		}
		c.requests = append(c.requests, &r)
		m.dispatch(time.Now(), s)
		m.mu.Unlock()
		select {
		case err := <-r.done:
			<-q.slots
			return err
		case <-r.ctx.Done():
		case <-promote:
		}
		// A grant wins over cancellation or promotion. Otherwise re-admit
		// the same request, preserving both its paid bytes and meter size.
		m.mu.Lock()
		<-q.slots
		select {
		case err := <-r.done:
			m.mu.Unlock()
			return err
		default:
			q.remove(el, slices.Index(c.requests, &r))
		}
	}
}

func (q *priorityQueue) remove(el *list.Element, i int) {
	c := el.Value.(*streamQueue)
	c.requests = slices.Delete(c.requests, i, i+1)
	if len(c.requests) == 0 {
		q.streams.Remove(el)
		if q.streams.Len() == 0 {
			q.skipped = 0
		}
	}
}

func (m *Manager) schedule() {
	if m.timer == nil {
		interval := max(time.Millisecond, min(20*time.Millisecond, m.values.Duration("bandwidth.burst")))
		m.timer = time.AfterFunc(interval, func() {
			m.mu.Lock()
			defer m.mu.Unlock()
			m.timer = nil
			now := time.Now()
			m.dispatch(now, &m.downloads)
			m.dispatch(now, &m.uploads)
		})
	}
}

// Give seeks the first three turns, then let ordinary playback through.
// Lower classes get occasional turns even with continuous foreground work.
// Count successful grants, not polls: a busy connection or empty token
// bucket must not consume a turn.
func (m *Manager) dispatch(now time.Time, s *scheduler) {
	if s.empty() {
		return
	}
	limits := [4]int{0, 3, 15, 31}
	for {
		order := [4]int{0, 1, 2, 3}
		for i := 1; i < len(s); i++ {
			if s[i].skipped >= limits[i] {
				copy(order[1:i+1], order[:i])
				order[0] = i
			}
		}
		progress, waiting := false, false
		for _, i := range order {
			q := &s[i]
			if q.streams.Len() == 0 || m.paused && i >= 2 {
				continue
			}
			if !m.turn(now, q) {
				waiting = true
				continue
			}
			q.skipped = 0
			for j := 1; j < len(s); j++ {
				if j != i && s[j].streams.Len() != 0 && !(m.paused && j >= 2) {
					s[j].skipped = min(s[j].skipped+1, limits[j])
				}
			}
			progress = true
			break
		}
		if !progress {
			// Release and resume wake connection and paused queues directly.
			if waiting && s != &m.permits {
				m.schedule()
			}
			return
		}
	}
}

func (m *Manager) turn(now time.Time, q *priorityQueue) bool {
	for el := q.streams.Front(); el != nil; el = el.Next() {
		c := el.Value.(*streamQueue)
		for i, r := range c.requests {
			if r.ctx.Err() != nil || !m.grant(now, r, 32<<10) {
				continue
			}
			q.streams.MoveToBack(el)
			if r.remaining == 0 {
				q.remove(el, i)
				r.done <- nil
			}
			return true
		}
	}
	return false
}
