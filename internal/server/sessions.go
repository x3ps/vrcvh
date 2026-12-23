package server

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"vrcvh/internal/api"
	"vrcvh/internal/bandwidth"
	"vrcvh/internal/cache"
	"vrcvh/internal/jobs"
	"vrcvh/internal/library"
	"vrcvh/internal/rules"
)

type pool struct {
	ctx       context.Context
	cancel    context.CancelFunc
	wg        sync.WaitGroup
	mu        sync.Mutex
	key       [32]byte
	sessions  map[string]*session
	tasks     map[string]*transfer
	temporary atomic.Int64
}
type transfer struct {
	processing       *processing
	ctx              context.Context
	cancel           context.CancelFunc
	initialized      chan struct{}
	err              error
	v                library.Video
	up               *upstream
	dir, name        string
	file             *cache.File
	persistent, live bool
	reserved         atomic.Int64
	refs             int
	readers          sync.WaitGroup
	closeOnce        sync.Once
	publishMu        sync.RWMutex
	queued           atomic.Bool
	published        bool
	foreground       atomic.Int32
}
type session struct {
	ctx              context.Context
	cancel           context.CancelFunc
	id               string
	task             *transfer
	input            rules.Input
	expiry, absolute time.Time
	started          bool
	readers          int
}

func (s *Server) storage() error {
	if err := cleanWork(s.workDir()); err != nil {
		return err
	}
	var err error
	s.library, err = library.New(s.DB.DB, s.C)
	if err != nil {
		return err
	}
	s.library.Active = s.active
	s.queue, err = jobs.New(s.DB.DB, s.Credentials, s.C.Settings)
	if err != nil {
		return err
	}
	s.bandwidth = bandwidth.New(s.C.Settings)
	p := &s.pool
	p.ctx, p.cancel = context.WithCancel(context.Background())
	p.sessions = map[string]*session{}
	p.tasks = map[string]*transfer{}
	rand.Read(p.key[:])
	s.queue.Run = s.runJob
	s.handle("POST /resolve", s.resolve)
	s.handle("GET /sessions", s.sessions)
	s.handle("DELETE /sessions/{id}", s.closeSession)
	s.Mux.HandleFunc("GET /stream/{ticket}/{name}", s.stream)
	return nil
}
func (s *Server) startWorkers() error {
	if err := s.pruneHistory(); err != nil {
		return err
	}
	s.bandwidth.Pause(s.queue.Paused())
	if err := s.queue.Start(); err != nil {
		return err
	}
	s.pool.wg.Go(func() {
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		maintenance := time.NewTicker(time.Hour)
		defer maintenance.Stop()
		for {
			select {
			case <-s.pool.ctx.Done():
				return
			case <-maintenance.C:
				s.pruneHistory()
				s.library.Prune(false)
			case now := <-ticker.C:
				s.expire(now)
			}
		}
	})
	return nil
}
func (s *Server) stopWorkers() error {
	p := &s.pool
	p.cancel()
	err := s.queue.Close()
	p.wg.Wait()
	p.mu.Lock()
	all := p.tasks
	p.tasks = map[string]*transfer{}
	clear(p.sessions)
	p.mu.Unlock()
	for _, t := range all {
		s.dispose(t)
	}
	s.bandwidth.Close()
	return err
}
func (s *Server) active(id string) bool {
	s.pool.mu.Lock()
	defer s.pool.mu.Unlock()
	for _, t := range s.pool.tasks {
		if t.v.ID == id {
			return true
		}
	}
	return false
}
func (s *Server) dispose(t *transfer) {
	t.closeOnce.Do(func() {
		t.cancel()
		<-t.initialized
		t.readers.Wait()
		if p := t.processing; p != nil {
			for i := len(p.close) - 1; i >= 0; i-- {
				p.close[i]()
			}
			if p.dir != "" {
				os.RemoveAll(p.dir)
			}
		}
		if t.file != nil {
			t.file.Close()
		}
		if t.up != nil {
			t.up.Route.Close()
		}
		if t.persistent {
			s.library.Release(t.v.ID)
		} else if t.dir != "" {
			os.RemoveAll(t.dir)
			s.pool.temporary.Add(-t.reserved.Load())
		}
	})
}
func (s *Server) release(t *transfer) {
	p := &s.pool
	p.mu.Lock()
	t.refs--
	last := t.refs == 0
	if last && p.tasks[t.v.Key] == t {
		delete(p.tasks, t.v.Key)
	}
	p.mu.Unlock()
	if last {
		s.dispose(t)
	}
}
func (t *transfer) failed() bool {
	return t.file != nil && t.file.Failed()
}

// A producer failure poisons the shared file, not just the current ticket.
// Remove every ticket before waiting for readers, and allow a fresh resolve.
func (s *Server) discardFailed(t *transfer) {
	p := &s.pool
	p.mu.Lock()
	if p.tasks[t.v.Key] != t {
		p.mu.Unlock()
		return
	}
	delete(p.tasks, t.v.Key)
	t.cancel()
	for id, ss := range p.sessions {
		if ss.task == t {
			delete(p.sessions, id)
			t.refs--
			t.foreground.Add(-1)
		}
	}
	p.mu.Unlock()
	s.dispose(t)
}

func (s *Server) expire(now time.Time) {
	p := &s.pool
	p.mu.Lock()
	var stale []*transfer
	for id, ss := range p.sessions {
		if ss.readers == 0 && (!now.Before(ss.expiry) || ss.task.failed()) {
			delete(p.sessions, id)
			ss.cancel()
			stale = append(stale, ss.task)
		}
	}
	p.mu.Unlock()
	for _, t := range stale {
		t.foreground.Add(-1)
		s.release(t)
	}
}
func (p *pool) ticket(id string) string {
	m := hmac.New(sha256.New, p.key[:])
	m.Write([]byte(id))
	return id + "." + base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}
func (s *Server) issue(t *transfer, input rules.Input) (api.Resolution, error) {
	now := time.Now().UTC()
	ss := &session{id: api.ID(), task: t, input: input, expiry: now.Add(2 * time.Minute), absolute: now.Add(max(6*time.Hour, time.Duration(t.v.Duration*float64(time.Second))+time.Hour))}
	p := &s.pool
	p.mu.Lock()
	defer p.mu.Unlock()
	if t.ctx.Err() != nil {
		return api.Resolution{}, missing()
	}
	if limit := s.C.Settings.Int("bandwidth.max_streams"); limit > 0 && int64(len(p.sessions)) >= limit {
		return api.Resolution{}, api.Err(429, "stream_limit", "stream limit reached")
	}
	ss.ctx, ss.cancel = context.WithCancel(t.ctx)
	p.sessions[ss.id] = ss
	t.foreground.Add(1)
	return api.Resolution{SessionID: ss.id, PlaybackURL: s.C.Server.PublicURL + "/stream/" + p.ticket(ss.id) + "/" + t.name, ExpiresAt: ss.expiry}, nil
}
func missing() error { return api.Err(404, "not_found", "resource not found") }
func (s *Server) closeSession(w http.ResponseWriter, r *http.Request) error {
	p := &s.pool
	p.mu.Lock()
	ss := p.sessions[r.PathValue("id")]
	if ss == nil {
		p.mu.Unlock()
		return missing()
	}
	delete(p.sessions, ss.id)
	ss.cancel()
	p.mu.Unlock()
	ss.task.foreground.Add(-1)
	s.release(ss.task)
	w.WriteHeader(204)
	return nil
}
func (s *Server) sessions(w http.ResponseWriter, r *http.Request) error {
	api.JSON(w, 200, api.Page[map[string]any]{Items: s.sessionList()})
	return nil
}
func (s *Server) sessionList() []map[string]any {
	p := &s.pool
	p.mu.Lock()
	items := make([]map[string]any, 0, len(p.sessions))
	for _, ss := range p.sessions {
		v := ss.task.v
		items = append(items, map[string]any{"id": ss.id, "video_id": v.ID, "title": v.Title, "readers": ss.readers, "expires_at": ss.expiry, "live": ss.task.live})
	}
	p.mu.Unlock()
	return items
}
func (s *Server) stream(w http.ResponseWriter, r *http.Request) {
	p := &s.pool
	ticket := r.PathValue("ticket")
	id, _, _ := strings.Cut(ticket, ".")
	if !hmac.Equal([]byte(ticket), []byte(p.ticket(id))) {
		api.Fail(w, missing())
		return
	}
	p.mu.Lock()
	ss := p.sessions[id]
	now := time.Now()
	if ss == nil || ss.task.ctx.Err() != nil || ss.readers == 0 && !now.Before(ss.expiry) || !ss.task.live && !now.Before(ss.absolute) {
		p.mu.Unlock()
		api.Fail(w, missing())
		return
	}
	t := ss.task
	ss.readers++
	t.readers.Add(1)
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		ss.readers--
		if ss.started && ss.ctx.Err() == nil {
			idle := s.C.Settings.Duration("playback.vod_idle")
			if t.live {
				idle = s.C.Settings.Duration("playback.live_idle")
			} else if t.persistent {
				idle = 6 * time.Hour
				if t.file != nil && !t.file.Ready() {
					idle = s.C.Settings.Duration("cache.partial_grace")
				}
			}
			ss.expiry = time.Now().UTC().Add(idle)
			if !t.live && ss.absolute.Before(ss.expiry) {
				ss.expiry = ss.absolute
			}
		}
		p.mu.Unlock()
		t.readers.Done()
		if t.failed() {
			s.discardFailed(t)
		}
	}()
	if !s.Credentials.Valid(t.v.Scope) {
		api.Fail(w, missing())
		return
	}
	if ss.input.URL != "" {
		d, err := s.decide(ss.input)
		if err != nil {
			api.Fail(w, err)
			return
		}
		if d.Action != "serve_local" && t.v.Alias != "" && api.Digest(d.URL) != t.v.Alias {
			extractor, videoID := rules.Known(d.URL)
			if videoID == "" || videoIdentity(extractor, videoID) != t.v.Identity {
				api.Fail(w, missing())
				return
			}
		}
	}
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	stop := context.AfterFunc(ss.ctx, cancel)
	defer stop()
	out := &limitedWriter{ResponseWriter: w, ctx: ctx, manager: s.bandwidth, flow: bandwidth.Flow{Upload: true, Stream: ss.id}}
	err := s.serveTransfer(out, r.WithContext(ctx), t, r.PathValue("name"))
	if err != nil && !out.sent {
		api.Fail(w, err)
	}
	if err == nil {
		p.mu.Lock()
		ss.started = true
		p.mu.Unlock()
	}
}

type limitedWriter struct {
	http.ResponseWriter
	ctx     context.Context
	manager *bandwidth.Manager
	flow    bandwidth.Flow
	sent    bool
}

func (w *limitedWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
func (w *limitedWriter) WriteHeader(code int)        { w.sent = true; w.ResponseWriter.WriteHeader(code) }
func (w *limitedWriter) Write(b []byte) (int, error) {
	total := 0
	for len(b) > 0 {
		n := min(len(b), 32<<10)
		if err := w.ctx.Err(); err != nil {
			return total, err
		}
		if err := w.manager.Wait(w.ctx, w.flow, n); err != nil {
			return total, err
		}
		w.sent = true
		sent, err := w.ResponseWriter.Write(b[:n])
		total += sent
		if err != nil {
			return total, err
		}
		b = b[sent:]
	}
	return total, nil
}
