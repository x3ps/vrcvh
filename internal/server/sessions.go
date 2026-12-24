package server

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"vrcvh/internal/api"
	"vrcvh/internal/bandwidth"
	"vrcvh/internal/cache"
	"vrcvh/internal/demand"
	"vrcvh/internal/jobs"
	"vrcvh/internal/library"
	"vrcvh/internal/manifest"
	"vrcvh/internal/observe"
	"vrcvh/internal/rules"
)

type pool struct {
	sources   sourcePool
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
	retiring           chan struct{} // guarded by pool.mu; same-key admission waits for cleanup
	processing         *processing
	ctx                context.Context
	cancel             context.CancelFunc
	initialized        chan struct{}
	err                error
	v                  library.Video
	up                 *upstream
	dir, name, poolKey string
	file               *cache.File
	persistent, live   bool
	progressive        bool
	discardPartial     bool
	reserved           atomic.Int64
	refs               int
	readers            sync.WaitGroup
	closeOnce          sync.Once
	publishMu          sync.RWMutex
	queued             atomic.Bool
	published          bool
	foreground         atomic.Int32
}

// Selection diagnostics belong to a viewer, not to the shared media.
type playback struct {
	input  rules.Input
	reason string
}

type session struct {
	head   playhead
	ctx    context.Context
	cancel context.CancelFunc
	id     string
	task   *transfer
	playback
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
	s.pool.mu.Lock()
	defer s.pool.mu.Unlock()
	if err := s.pool.ctx.Err(); err != nil {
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
	p.mu.Lock()
	p.cancel()
	p.mu.Unlock()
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
			if t.up != nil {
				s.library.Release(t.v.ID)
				// Neither transient processing inputs nor a randomized key
				// can be resumed by another transfer.
				if (t.processing != nil || t.discardPartial) && !t.published {
					s.library.Remove(t.v.ID, true)
				}
			}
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
	if t.refs == 0 && t.retiring == nil {
		s.retire(t)
		return
	}
	p.mu.Unlock()
}

// Called with pool.mu held; release it while stopping readers and deleting
// work files. Another resolve must not reopen that directory in the meantime.
func (s *Server) retire(t *transfer) {
	p := &s.pool
	t.retiring = make(chan struct{})
	p.mu.Unlock()
	s.dispose(t)
	p.mu.Lock()
	if p.tasks[t.poolKey] == t {
		delete(p.tasks, t.poolKey)
	}
	close(t.retiring)
	p.mu.Unlock()
}
func (t *transfer) failed() bool {
	if t.processing != nil {
		if lazy := t.processing.lazy; lazy != nil && lazy.Failed() {
			return true
		}
		for _, file := range t.processing.files {
			if file.Failed() {
				return true
			}
		}
	}
	return t.file != nil && t.file.Failed()
}

// A producer failure poisons the shared file, not just the current ticket.
// Remove every ticket before waiting for readers, and allow a fresh resolve.
func (s *Server) discardFailed(t *transfer) {
	p := &s.pool
	p.mu.Lock()
	if p.tasks[t.poolKey] != t || t.retiring != nil {
		p.mu.Unlock()
		return
	}
	t.cancel()
	for id, ss := range p.sessions {
		if ss.task == t {
			delete(p.sessions, id)
			t.refs--
			t.foreground.Add(-1)
		}
	}
	s.retire(t)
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
func (s *Server) issue(ctx context.Context, t *transfer, selected playback) (api.Resolution, error) {
	if !s.Credentials.Valid(t.v.Scope) {
		return api.Resolution{}, missing()
	}
	now := time.Now().UTC()
	ss := &session{id: api.ID(), task: t, playback: selected, expiry: now.Add(2 * time.Minute), absolute: now.Add(max(6*time.Hour, time.Duration(t.v.Duration*float64(time.Second))+time.Hour))}
	p := &s.pool
	p.mu.Lock()
	defer p.mu.Unlock()
	if t.ctx.Err() != nil {
		return api.Resolution{}, missing()
	}
	if limit := s.C.Settings.Int("bandwidth.max_streams"); limit > 0 && int64(len(p.sessions)) >= limit {
		return api.Resolution{}, api.Err(429, "stream_limit", "stream limit reached")
	}
	if err := ctx.Err(); err != nil {
		return api.Resolution{}, err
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
func (t *transfer) representation() (string, int) {
	p := t.processing
	switch {
	case p == nil && (t.up == nil || t.v.State == "ready"):
		return "cache", t.v.Height
	case p == nil && t.progressive:
		return "progressive_mp4", t.v.Height
	case p == nil:
		return "direct", t.v.Height
	case p.lazy != nil:
		if p.segments != nil {
			return "lazy_hls", p.lazy.Height()
		}
		return "lazy_mp4", p.lazy.Height()
	case p.movie != nil:
		return "virtual_mp4", p.movie.Height()
	case p.segments != nil:
		if native, ok := p.segments.(*manifest.Stream); ok {
			if h := native.Height(); h > 0 {
				return "native_hls", h
			}
			return "native_hls", t.v.Height
		}
		return "ffmpeg_hls", p.segments.Height()
	default:
		return "assembled_mp4", p.options.Height
	}
}

func (s *Server) sessionList() []map[string]any {
	p := &s.pool
	p.mu.Lock()
	items := make([]map[string]any, 0, len(p.sessions))
	for _, ss := range p.sessions {
		v := ss.task.v
		route, height := ss.task.representation()
		row := map[string]any{"id": ss.id, "video_id": v.ID, "title": v.Title, "readers": ss.readers, "expires_at": ss.expiry, "live": ss.task.live, "route": route}
		if height > 0 {
			row["height"] = height
		}
		if ss.reason != "" {
			row["fallback_reason"] = ss.reason
		}
		items = append(items, row)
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
			s.invalidate(t.up)
			s.discardFailed(t)
		}
	}()
	if t.failed() || !s.Credentials.Valid(t.v.Scope) {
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
	pos := ss.position(r)
	urgent := pos != nil && pos.urgent
	if urgent {
		ctx = demand.With(ctx, true, false)
	}
	out := &limitedWriter{ResponseWriter: w, ctx: ctx, manager: s.bandwidth, flow: bandwidth.Flow{Upload: true, Stream: ss.id, Seek: urgent}, position: pos}
	if s.logger.Enabled(ctx, slog.LevelDebug) {
		out.start = now
		ctx = observe.WithStream(ctx)
	}
	err := s.serveTransfer(out, r.WithContext(ctx), t, r.PathValue("name"))
	if ctx.Err() == nil && (err != nil && canFallback(err) || out.incomplete() && r.Method == http.MethodGet) {
		s.invalidate(t.up)
	}
	if err != nil && out.status == 0 && r.Context().Err() == nil {
		// Serve the error on the client context even if the session expired.
		out.ctx = r.Context()
		api.Fail(out, err)
	}
	if !out.start.IsZero() {
		out.logStream(ctx, s.logger, ss, r, err)
	}
	// Seeking can cancel a long first GET after minutes of playback.
	// Its delivered prefix counts as activity, not a completed preview.
	if out.delivered(r) {
		p.mu.Lock()
		ss.started = true
		p.mu.Unlock()
	}
	if pos != nil && pos.segment && out.played(r, err) {
		if ahead := min(s.C.Settings.Duration("playback.ahead"), 30*time.Second); ahead > 0 {
			ss.schedule(pos, func(ctx context.Context) {
				if !s.bandwidth.Paused() && s.Credentials.Valid(t.v.Scope) {
					ctx, cancel := context.WithTimeout(ctx, ahead)
					defer cancel()
					t.processing.lazy.PrepareNext(ctx, int(pos.start), pos.sequential, ahead)
				}
			})
		}
	}
}

type limitedWriter struct {
	http.ResponseWriter
	position *position
	ctx      context.Context
	manager  *bandwidth.Manager
	flow     bandwidth.Flow
	status   int
	written  int64
	failed   bool
	start    time.Time
	first    time.Duration
}

func (w *limitedWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
func (w *limitedWriter) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
		w.ResponseWriter.WriteHeader(code)
	}
}
func (w *limitedWriter) Write(b []byte) (int, error) {
	total := 0
	for len(b) > 0 {
		n := min(len(b), 32<<10)
		if err := w.ctx.Err(); err != nil {
			w.failed = true
			return total, err
		}
		if err := w.manager.Wait(w.ctx, w.flow, n); err != nil {
			w.failed = true
			return total, err
		}
		if w.status == 0 {
			w.status = http.StatusOK
		}
		sent, err := w.ResponseWriter.Write(b[:n])
		if w.written == 0 && sent > 0 && !w.start.IsZero() {
			w.first = time.Since(w.start)
		}
		w.written += int64(sent)
		if sent > 0 {
			w.flow.Seek = false
			if pos := w.position; pos != nil && !pos.segment {
				pos.delivered.Store(w.written)
			}
		}
		total += sent
		if sent != n && err == nil {
			err = io.ErrShortWrite
		}
		if err != nil {
			w.failed = true
			return total, err
		}
		b = b[sent:]
	}
	return total, nil
}
