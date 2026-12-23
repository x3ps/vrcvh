package server

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"vrcvh/internal/api"
	"vrcvh/internal/bandwidth"
	"vrcvh/internal/cache"
	"vrcvh/internal/jobs"
	"vrcvh/internal/library"
	"vrcvh/internal/quality"
	"vrcvh/internal/resolver"
	"vrcvh/internal/rules"
)

func persistenceDisabled() error {
	return api.Err(409, "persistence_disabled", "persistent storage disabled")
}
func videoIdentity(extractor, id string) string {
	if extractor == "" || id == "" {
		return ""
	}
	return api.Digest(strings.ToLower(extractor) + ":" + id)
}
func (s *Server) sealURL(raw, key string) ([]byte, error) {
	return s.Credentials.Seal([]byte(raw), "variant:"+key)
}
func (s *Server) original(v library.Video) (string, error) {
	if len(v.Metadata) == 0 {
		return "", nil
	}
	b, err := s.Credentials.Open(v.Metadata, "variant:"+v.Key)
	raw, _, _ := strings.Cut(string(b), "\x00")
	return raw, err
}
func (s *Server) visible(v library.Video) bool {
	if !s.Credentials.Valid(v.Scope) {
		return false
	}
	raw, err := s.original(v)
	if err != nil {
		return false
	}
	if raw == "" {
		return v.Imported
	}
	d, err := s.decide(rules.Input{URL: raw, Meta: metadata(v)})
	return err == nil && api.Digest(d.URL) == v.Alias
}
func metadata(v library.Video) *rules.Metadata {
	return &rules.Metadata{Extractor: v.Extractor, VideoID: v.VideoID, ChannelID: v.ChannelID, Uploader: v.Uploader, Duration: v.Duration, Size: v.Size, Height: v.Height}
}
func (s *Server) video(id string) (library.Video, error) {
	v, err := s.library.Get(id)
	if err != nil || !s.visible(v) {
		return library.Video{}, missing()
	}
	return v, nil
}
func (s *Server) openVideo(v library.Video) (*os.File, error) { return s.library.Open(v) }
func (s *Server) cached(p sourcePlan) ([]library.Video, error) {
	if p.Decision.Action == "serve_local" {
		v, err := s.video(p.Decision.LocalID)
		if err != nil {
			return nil, err
		}
		return []library.Video{v}, nil
	}
	scopes := []string{p.Selection.Scope}
	alias := api.Digest(p.Decision.URL)
	vs, err := s.library.Lookup(alias, scopes)
	if err != nil {
		return nil, err
	}
	if key := videoIdentity(rules.Known(p.Decision.URL)); len(vs) == 0 && key != "" {
		vs, err = s.library.Lookup(key, scopes)
		if err != nil {
			return nil, err
		}
	}
	result := vs[:0]
	for _, v := range vs {
		if v.State != "ready" || !s.visible(v) {
			continue
		}
		input := p.Input
		input.Meta = metadata(v)
		if _, err = s.decide(input); err != nil {
			continue
		}
		result = append(result, v)
	}
	return result, nil
}
func (s *Server) persistent(p sourcePlan, explicit bool) bool {
	return p.Decision.Mode != "temporary" && p.Decision.Policy != "never" && (explicit || p.Selection.Scope == "public" && p.Decision.Policy != "manual")
}
func (s *Server) finishAutomatically(t *transfer) bool {
	if !t.persistent || t.up == nil || t.live || t.v.Scope != "public" {
		return false
	}
	done, total := int64(0), t.v.Size
	if t.file != nil {
		done, total = t.file.Progress()
	}
	d := t.up.Decision
	if d.Policy == "always" || total > 0 && float64(done)/float64(total)*100 >= float64(s.C.Settings.Int("cache.complete_percent")) {
		return true
	}
	if d.Policy != "auto" {
		return false
	}
	size := s.C.Settings.Int("cache.auto_max_size")
	duration := s.C.Settings.Duration("cache.auto_max_duration").Seconds()
	if d.AutoSize > 0 {
		size = d.AutoSize
	}
	if d.AutoDuration > 0 {
		duration = float64(d.AutoDuration)
	}
	return t.v.Duration > 0 && t.v.Duration <= duration && total > 0 && total <= size
}
func (s *Server) attach(ctx context.Context, v library.Video, up *upstream, persistent bool, init func(*transfer) error) (*transfer, error) {
	p := &s.pool
	p.mu.Lock()
	t := p.tasks[v.Key]
	first := t == nil
	if first {
		t = &transfer{v: v, up: up, persistent: persistent, initialized: make(chan struct{}), name: "media." + v.Ext}
		t.ctx, t.cancel = context.WithCancel(p.ctx)
		p.tasks[v.Key] = t
	}
	t.refs++
	p.mu.Unlock()
	if first {
		t.err = init(t)
		close(t.initialized)
	} else {
		if up != nil {
			up.Route.Close()
		}
		select {
		case <-ctx.Done():
			s.release(t)
			return nil, ctx.Err()
		case <-t.initialized:
		}
	}
	if t.err != nil {
		s.release(t)
		return nil, t.err
	}
	if !s.Credentials.Valid(v.Scope) || t.ctx.Err() != nil {
		s.release(t)
		return nil, missing()
	}
	return t, nil
}
func (s *Server) hit(ctx context.Context, v library.Video) (*transfer, error) {
	return s.attach(ctx, v, nil, true, func(t *transfer) error {
		f, err := s.openVideo(v)
		if err != nil {
			return missing()
		}
		f.Close()
		t.published = true
		s.library.Touch(v.ID)
		return nil
	})
}
func (s *Server) reserve(t *transfer, n int64) error {
	if t.persistent {
		return s.library.ReserveFor(t.v.ID, n)
	}
	if s.pool.temporary.Add(n) > s.C.Settings.Int("temporary.max_size") {
		s.pool.temporary.Add(-n)
		return api.Err(507, "storage_full", "temporary space exhausted")
	}
	t.reserved.Add(n)
	return nil
}

func (up *upstream) probeTrack(ctx context.Context, src *resolver.Source, f *resolver.Format) error {
	if src.Extractor == "direct" || src.Live || segmented(*f) {
		return nil
	}
	return resolver.ProbeTrack(ctx, up.Client, f, len(up.Selection.Cookies) != 0)
}

func (s *Server) openCache(t *transfer, format resolver.Format, dir string, primary bool) (*cache.File, error) {
	v := t.v
	flow := bandwidth.Flow{Stream: v.Key, Source: v.Source, Proxy: t.up.Exit}
	o := cache.Options{Context: t.ctx, Dir: dir, URL: format.URL, Size: format.Size, ETag: format.ETag, Seekable: format.Seekable, Client: t.up.Client, Headers: format.Headers, Reserve: func(n int64) error { return s.reserve(t, n) },
		Acquire: func(ctx context.Context, seek bool) (func(), error) {
			f := flow
			f.Seek = seek
			f.Background = t.foreground.Load() == 0
			return s.bandwidth.Acquire(ctx, f)
		},
		Wait: func(ctx context.Context, n int, seek bool) error {
			f := flow
			f.Seek = seek
			f.Background = t.foreground.Load() == 0
			return s.bandwidth.Wait(ctx, f, n)
		},
		Refresh: func(ctx context.Context) (string, http.Header, string, error) {
			if !s.Credentials.Valid(v.Scope) {
				return "", nil, "", missing()
			}
			src, err := s.resolver.Resolve(ctx, t.up.Decision.URL, t.up.Client, t.up.Route, t.up.Selection)
			if err != nil {
				return "", nil, "", err
			}
			for _, f := range src.Formats {
				if f.ID != format.ID || segmented(f) || src.Live {
					continue
				}
				if err := t.up.probeTrack(ctx, &src, &f); err != nil {
					return "", nil, "", err
				}
				if f.Size == format.Size && f.Seekable == format.Seekable {
					return f.URL, f.Headers, f.ETag, nil
				}
			}
			return "", nil, "", api.Err(502, "representation_changed", "source format changed")
		}}
	if t.persistent && primary {
		var err error
		o.Ranges, err = s.library.Ranges(v.ID)
		if err != nil {
			return nil, err
		}
		o.Commit = func(r cache.Range) error {
			if !s.Credentials.Valid(v.Scope) || t.ctx.Err() != nil {
				return missing()
			}
			return s.library.Commit(v.ID, r)
		}
	}
	return cache.Open(o)
}
func (s *Server) newTransfer(ctx context.Context, up *upstream, c quality.Choice, explicit bool) (*transfer, error) {
	if up.Source.Live && (explicit || up.Input.Player == "unity") {
		up.Route.Close()
		return nil, api.Err(422, "unsupported_format", "live requires AVPro or web playback")
	}
	persistent := s.persistent(up.sourcePlan, explicit) && !up.Source.Live && (explicit || !segmented(c.Video) || up.Source.Duration > 0)
	if explicit && !persistent {
		up.Route.Close()
		return nil, persistenceDisabled()
	}
	for _, track := range []*resolver.Format{&c.Video, c.Audio} {
		if track == nil {
			continue
		}
		if err := up.probeTrack(ctx, &up.Source, track); err != nil {
			up.Route.Close()
			return nil, err
		}
	}
	f, quality := c.Video, c.Name
	if persistent {
		if err := s.library.Reserve(f.Size); err != nil {
			if explicit {
				up.Route.Close()
				return nil, err
			}
			persistent = false
		}
	}
	src := up.Source
	sel := up.Selection
	alias := api.Digest(up.Decision.URL)
	identity := videoIdentity(src.Extractor, src.VideoID)
	id := identity
	if id == "" {
		id = alias
	}
	key := api.Digest(fmt.Sprintf("%s|%s|%s|%s|%s|%s|%s|%d|%t|%s", sel.Scope, id, f.ID, f.VideoCodec, f.AudioCodec, f.Ext, f.ETag, f.Size, persistent, up.Exit))
	if processed(c) {
		key = api.Digest(key + ":" + processingKey(c) + ":" + quality)
		f.Ext = "mp4"
		if !explicit && up.Input.Player != "unity" {
			key = api.Digest(key + ":stream:" + up.Input.Player)
		}
	}
	title := src.Title
	if rules.Secret(up.Decision.URL) || strings.Contains(title, "://") {
		title = up.Host
	}
	v := library.Video{ID: api.ID(), Key: key, Scope: sel.Scope, Profile: sel.Profile, Generation: sel.Generation, Alias: alias, Identity: identity, Source: up.Host, Title: title, Extractor: src.Extractor, VideoID: src.VideoID, ChannelID: src.ChannelID, Uploader: src.Uploader, Ext: f.Ext, VideoCodec: f.VideoCodec, AudioCodec: f.AudioCodec, ETag: f.ETag, Size: f.Size, Bitrate: f.Bitrate, Height: f.Height, Duration: src.Duration, FPS: f.FPS, Policy: up.Decision.Policy, Quality: quality, Primary: quality == s.C.Settings.Get("quality.default"), State: "partial"}
	return s.attach(ctx, v, up, persistent, func(t *transfer) error {
		if !explicit {
			t.foreground.Add(1)
			defer t.foreground.Add(-1)
		}
		var err error
		if persistent {
			v.Metadata, err = s.sealURL(up.Decision.URL+"\x00"+src.Thumbnail, key)
			if err != nil {
				return err
			}
			v, err = s.library.Begin(v)
			if err != nil {
				return err
			}
			s.pool.mu.Lock()
			t.v = v
			s.pool.mu.Unlock()
			t.dir = s.library.Dir(v.ID)
			if v.State == "ready" {
				t.published = true
				return nil
			}
		} else {
			t.dir = filepath.Join(s.workDir(), "session-"+v.ID)
		}
		if err = os.MkdirAll(t.dir, 0700); err != nil {
			return err
		}
		return s.startPipeline(ctx, t, c, explicit)
	})
}
func (s *Server) publish(t *transfer) error {
	if !t.persistent || t.file == nil || !t.file.Ready() {
		return nil
	}
	t.publishMu.Lock()
	defer t.publishMu.Unlock()
	if t.published {
		return nil
	}
	if t.ctx.Err() != nil || !s.Credentials.Valid(t.v.Scope) {
		return missing()
	}
	if err := t.file.Close(); err != nil {
		return err
	}
	_, size := t.file.Progress()
	return s.publishFile(t, t.file.Path(), size)
}
func (s *Server) serveTransfer(w http.ResponseWriter, r *http.Request, t *transfer, name string) error {
	if p := t.processing; p != nil {
		if p.segments != nil {
			return p.segments.Serve(w, r, name)
		}
		if !t.persistent && name == t.name && p.output != "" {
			http.ServeFile(w, r, p.output)
			return nil
		}
	}
	if name != t.name {
		return missing()
	}
	t.publishMu.RLock()
	if t.published {
		t.publishMu.RUnlock()
		v, err := s.library.Get(t.v.ID)
		if err != nil {
			return missing()
		}
		file, err := s.openVideo(v)
		if err != nil {
			return missing()
		}
		defer file.Close()
		http.ServeContent(w, r, t.name, time.Time{}, file)
		return nil
	}
	err := t.file.Serve(w, r, "video/"+t.v.Ext)
	t.publishMu.RUnlock()
	if err == nil && t.persistent {
		if t.file.Ready() {
			return s.publish(t)
		}
		if s.finishAutomatically(t) {
			s.prefetch(t)
		}
	}
	return err
}
func (s *Server) prefetch(t *transfer) {
	if t.ctx.Err() != nil || !t.queued.CompareAndSwap(false, true) {
		return
	}
	_, err := s.queue.Add(t.v.Scope, t.up.Input.URL, t.v.Quality, false, true)
	if err != nil {
		t.queued.Store(false)
	}
}

// Auto completion must consume the viewer's existing tracks, including any
// HLS segments already fetched. A restarted job has no live transfer to join.
func (s *Server) autoTransfer(j jobs.Job, raw string) (*transfer, error) {
	p := &s.pool
	p.mu.Lock()
	var current *transfer
	for _, t := range p.tasks {
		if t.queued.Load() && t.v.Scope == j.Scope && t.v.Quality == j.Quality && t.up.Input.URL == raw {
			current = t
			t.refs++
			break
		}
	}
	p.mu.Unlock()
	if current == nil {
		return nil, nil
	}
	plan, err := s.plan(current.up.Input)
	if err != nil || plan.Selection.Scope != j.Scope || !s.persistent(plan, false) ||
		plan.Decision.Action != "allow" || plan.Decision.URL != current.up.Decision.URL ||
		plan.Decision.Proxy != current.up.Decision.Proxy || plan.Decision.Quality != current.up.Decision.Quality ||
		plan.Decision.MaxHeight != current.up.Decision.MaxHeight || plan.Decision.MaxBitrate != current.up.Decision.MaxBitrate {
		s.release(current)
		if err != nil {
			return nil, err
		}
		return nil, missing()
	}
	return current, nil
}

func (s *Server) runJob(ctx context.Context, j jobs.Job, raw string, progress func(int64, int64)) (string, error) {
	var t *transfer
	var err error
	if j.Auto {
		t, err = s.autoTransfer(j, raw)
	}
	if t == nil && err == nil {
		t, _, err = s.obtain(ctx, api.ResolveRequest{URL: raw, Player: "unity", Quality: j.Quality}, "cli", true, j.Scope)
	}
	if err != nil {
		return "", err
	}
	defer s.release(t)
	s.pool.mu.Lock()
	if t.ctx.Err() != nil {
		s.pool.mu.Unlock()
		return "", missing()
	}
	t.readers.Add(1)
	s.pool.mu.Unlock()
	defer t.readers.Done()
	if t.processing != nil {
		if err = s.assemble(ctx, t); err != nil {
			return "", err
		}
	}
	t.publishMu.RLock()
	if !t.published {
		stop := make(chan struct{})
		done := make(chan struct{})
		go func() {
			defer close(done)
			tick := time.NewTicker(250 * time.Millisecond)
			defer tick.Stop()
			for {
				select {
				case <-stop:
					return
				case <-tick.C:
					progress(t.file.Progress())
				}
			}
		}()
		err = t.file.Complete(ctx)
		close(stop)
		<-done
		progress(t.file.Progress())
	}
	t.publishMu.RUnlock()
	if err != nil {
		return "", err
	}
	if err = s.publish(t); err != nil {
		return "", err
	}
	if j.Pin {
		err = s.library.Pin(t.v.ID, true)
	}
	return t.v.ID, err
}
func (s *Server) obtain(ctx context.Context, in api.ResolveRequest, client string, explicit bool, scope string) (*transfer, rules.Input, error) {
	input := rules.Input{URL: in.URL, Client: client, Player: in.Player}
	p, err := s.plan(input)
	if err != nil {
		return nil, input, err
	}
	if scope != "" && p.Selection.Scope != scope {
		return nil, input, missing()
	}
	if explicit && !s.persistent(p, true) {
		return nil, input, persistenceDisabled()
	}
	vs, err := s.cached(p)
	if err != nil {
		return nil, input, err
	}
	if t, matched, e := s.selectCached(ctx, p, in, vs, explicit); t != nil || e != nil {
		return t, matched, e
	}
	up, _, err := s.extract(ctx, p, "")
	if err != nil {
		if len(vs) > 0 {
			formats := make([]resolver.Format, 0, len(vs))
			for _, v := range vs {
				if v.State == "ready" && (p.Decision.MaxHeight == 0 || v.Height <= p.Decision.MaxHeight) && (p.Decision.MaxBitrate == 0 || v.Bitrate <= p.Decision.MaxBitrate) {
					formats = append(formats, cachedFormat(v))
				}
			}
			if offline, e := quality.Offline(s.C.Settings, formats, in.Player, in.Quality, p.Decision.Quality); e == nil {
				for _, v := range vs {
					if v.ID == offline.Video.ID {
						input.Meta = metadata(v)
						d, e := s.decide(input)
						if e != nil {
							return nil, input, e
						}
						if d.MaxHeight > 0 && v.Height > d.MaxHeight || d.MaxBitrate > 0 && v.Bitrate > d.MaxBitrate {
							return nil, input, err
						}
						offline, e = quality.Offline(s.C.Settings, []resolver.Format{cachedFormat(v)}, in.Player, in.Quality, d.Quality)
						if e != nil {
							return nil, input, e
						}
						if !explicit && processed(offline) {
							return s.processCached(ctx, v, input, offline)
						}
						t, e := s.hit(ctx, v)
						return t, input, e
					}
				}
			}
		}
		return nil, input, err
	}
	c, err := s.selectChoice(up.Source.Formats, in.Player, in.Quality, up.Decision, false)
	if err != nil {
		up.Route.Close()
		return nil, input, err
	}
	if (c.TranscodeVideo || c.TranscodeAudio) && s.media.Busy() {
		if fallback, e := quality.WithoutEncoder(s.C.Settings, up.Source.Formats, in.Player, in.Quality, up.Decision.Quality, false); e == nil && (up.Decision.MaxHeight == 0 || fallback.Video.Height <= up.Decision.MaxHeight) && (up.Decision.MaxBitrate == 0 || fallback.Video.Bitrate <= up.Decision.MaxBitrate) {
			c = fallback
		}
	}
	t, err := s.newTransfer(ctx, up, c, explicit)
	return t, up.Input, err
}
func (s *Server) resolve(w http.ResponseWriter, r *http.Request) error {
	var in api.ResolveRequest
	if err := api.Decode(r, &in); err != nil {
		return err
	}
	if in.Player != "avpro" && in.Player != "unity" && in.Player != "web" {
		return api.Err(400, "invalid_player", "unknown player")
	}
	client := "wrapper"
	if in.Player == "web" {
		client = "web"
	}
	t, input, err := s.obtain(r.Context(), in, client, false, "")
	if err != nil {
		return err
	}
	res, err := s.issue(t, input)
	if err != nil {
		s.release(t)
		return err
	}
	if s.finishAutomatically(t) {
		s.prefetch(t)
	}
	s.record(t.v, r)
	api.JSON(w, 200, res)
	return nil
}
