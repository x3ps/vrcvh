package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"vrcvh/internal/api"
	"vrcvh/internal/bandwidth"
	"vrcvh/internal/cache"
	"vrcvh/internal/demand"
	"vrcvh/internal/jobs"
	"vrcvh/internal/library"
	"vrcvh/internal/observe"
	"vrcvh/internal/quality"
	"vrcvh/internal/resolver"
	"vrcvh/internal/rules"
	"vrcvh/internal/virtualmp4"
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
	} else if p := t.processing; p != nil && (p.movie != nil || p.lazy != nil) {
		total = 0
		for _, file := range p.files {
			n, size := file.Progress()
			done += n
			total += size
		}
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

type attemptCause struct{}

func attemptDeadline(ctx context.Context, end time.Time, cause error) (context.Context, context.CancelFunc) {
	return context.WithDeadlineCause(context.WithValue(ctx, attemptCause{}, cause), end, cause)
}

// A transfer owns preparation. Its first viewer supplies the absolute budget
// and trace, not the lifetime of the work or the published ticket.
func (t *transfer) initialize(parent context.Context, init func(context.Context, *transfer) error) {
	defer close(t.initialized)
	base := context.WithoutCancel(parent)
	var work context.Context
	var cancel context.CancelFunc
	if end, ok := parent.Deadline(); ok {
		cause, _ := parent.Value(attemptCause{}).(error)
		work, cancel = context.WithDeadlineCause(base, end, cause)
	} else {
		work, cancel = context.WithCancel(base)
	}
	defer cancel()
	stopWork := context.AfterFunc(t.ctx, cancel)
	defer stopWork()
	stopTransfer := context.AfterFunc(work, t.cancel)
	t.err = init(work, t)
	stopTransfer()
	if err := work.Err(); err != nil {
		t.err = err
	}
}

func (s *Server) attach(ctx context.Context, v library.Video, up *upstream, persistent bool, init func(context.Context, *transfer) error) (*transfer, error) {
	p := &s.pool
	key := v.Key
	if up == nil && persistent {
		// A published file and the virtual layout of existing tickets can
		// coexist. New cache hits must not reattach to that live layout.
		key = "ready:" + key
	}
	p.mu.Lock()
	t := p.tasks[key]
	for t != nil && t.retiring != nil {
		done := t.retiring
		p.mu.Unlock()
		select {
		case <-ctx.Done():
			if up != nil {
				up.Route.Close()
			}
			return nil, ctx.Err()
		case <-done:
		}
		p.mu.Lock()
		t = p.tasks[key]
	}
	if p.ctx.Err() != nil || ctx.Err() != nil {
		p.mu.Unlock()
		if up != nil {
			up.Route.Close()
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return nil, p.ctx.Err()
	}
	first := t == nil
	if first {
		t = &transfer{v: v, persistent: persistent, initialized: make(chan struct{}), name: "media." + v.Ext, poolKey: key}
		if up != nil {
			owned := *up
			t.up = &owned
		}
		t.ctx, t.cancel = context.WithCancel(p.ctx)
		p.tasks[key] = t
		p.wg.Go(func() { t.initialize(ctx, init) })
	}
	t.refs++
	p.mu.Unlock()
	var end func(error)
	if !first {
		if up != nil {
			up.Route.Close()
		}
		end = observe.Start(ctx, "shared_wait")
	}
	var err error
	select {
	case <-ctx.Done():
		err = ctx.Err()
	case <-t.initialized:
		err = t.err
		if ctx.Err() != nil {
			err = ctx.Err()
		}
	}
	if end != nil {
		end(err)
	}
	if err != nil {
		cleanup := observe.Start(ctx, "cleanup")
		s.release(t)
		cleanup(nil)
		return nil, err
	}
	if !s.Credentials.Valid(v.Scope) || t.ctx.Err() != nil {
		s.release(t)
		return nil, missing()
	}
	return t, nil
}
func (s *Server) hit(ctx context.Context, v library.Video) (*transfer, error) {
	return s.attach(ctx, v, nil, true, func(_ context.Context, t *transfer) error {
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
	return s.reserveTemporary(&t.reserved, n)
}

func (s *Server) reserveTemporary(reserved *atomic.Int64, n int64) error {
	if s.pool.temporary.Add(n) > s.C.Settings.Int("temporary.max_size") {
		s.pool.temporary.Add(-n)
		return api.Err(507, "storage_full", "temporary space exhausted")
	}
	reserved.Add(n)
	return nil
}

func (up *upstream) flow() bandwidth.Flow {
	return bandwidth.Flow{Stream: api.Digest(up.Selection.Scope + ":" + up.Decision.URL), Source: up.Host, Proxy: up.Exit}
}

func (up *upstream) probeTrack(ctx context.Context, src *resolver.Source, f *resolver.Format) error {
	if src.Extractor == "direct" || src.Live || segmented(*f) {
		return nil
	}
	return resolver.ProbeTrack(ctx, up.Client, f, len(up.Selection.Cookies) != 0)
}

func (s *Server) cacheOptions(lifetime context.Context, up *upstream, format resolver.Format, dir string, background func() bool, reserve func(int64) error) cache.Options {
	flow := up.flow()
	return cache.Options{Context: lifetime, Dir: dir, URL: format.URL, Size: format.Size, ETag: format.ETag, Prefix: format.Prefix, Seekable: format.Seekable, Client: up.Client, Headers: format.Headers, Reserve: reserve,
		Acquire: func(ctx context.Context, seek bool) (func(), error) {
			f := flow
			f.Seek = seek
			f.Background = demand.Speculative(ctx) || background()
			return s.bandwidth.Acquire(ctx, f)
		},
		Wait: func(ctx context.Context, n int, seek bool) error {
			f := flow
			f.Seek = seek
			f.Background = demand.Speculative(ctx) || background()
			return s.bandwidth.Wait(ctx, f, n)
		},
		Refresh: func(ctx context.Context) (string, http.Header, string, error) {
			ctx = resolver.WithRefresh(ctx)
			s.invalidate(up)
			if !s.Credentials.Valid(up.Selection.Scope) {
				return "", nil, "", missing()
			}
			src, err := s.resolver.Resolve(ctx, up.Decision.URL, up.Client, up.Route, up.Selection)
			if err != nil {
				return "", nil, "", err
			}
			if src.Extractor != up.Source.Extractor || src.VideoID != up.Source.VideoID || !s.Credentials.Valid(up.Selection.Scope) {
				return "", nil, "", api.Err(502, "representation_changed", "Source identity changed")
			}
			for _, f := range src.Formats {
				if f.ID != format.ID || segmented(f) || src.Live {
					continue
				}
				if err := up.probeTrack(ctx, &src, &f); err != nil {
					return "", nil, "", err
				}
				// A renewal may change the URL, not the representation for
				// which the ticket was issued. Re-evaluate the fresh metadata
				// on a private copy: the transfer can have several readers.
				fresh := *up
				fresh.Source = src
				if err := s.recheckSource(&fresh, &f); err != nil {
					return "", nil, "", err
				}
				if f.Progressive {
					f.Height = f.ProgressiveHeight
				}
				if f.Size != format.Size || f.Seekable != format.Seekable || f.Progressive != format.Progressive ||
					f.Height != format.Height || f.VideoCodec != format.VideoCodec || f.AudioCodec != format.AudioCodec ||
					f.HDR != format.HDR || f.FPS != format.FPS || f.Bitrate != format.Bitrate ||
					fresh.Decision.MaxHeight != up.Decision.MaxHeight || fresh.Decision.MaxBitrate != up.Decision.MaxBitrate {
					break
				}
				return f.URL, f.Headers, f.ETag, nil
			}
			return "", nil, "", api.Err(502, "representation_changed", "source format changed")
		}}
}

func (s *Server) openCache(t *transfer, format resolver.Format, dir string, primary bool) (*cache.File, error) {
	v := t.v
	o := s.cacheOptions(t.ctx, t.up, format, dir, func() bool { return t.foreground.Load() == 0 }, func(n int64) error { return s.reserve(t, n) })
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

type audioTrackError struct{ error }

func (e audioTrackError) Unwrap() error { return e.error }

func failedAudio(err error) bool {
	var audio audioTrackError
	return errors.As(err, &audio) || virtualmp4.IsAudioError(err)
}

func verifiedHeight(c *quality.Choice) error {
	if h := c.Video.ProgressiveHeight; c.Video.Progressive && h > 0 {
		c.Video.Height = h
		if h < c.MinHeight || h > c.MaxHeight && !c.TranscodeVideo {
			return api.Err(422, "no_compatible_format", "MP4 dimensions outside playback limits")
		}
	}
	return nil
}

func (s *Server) recheckSource(up *upstream, f *resolver.Format) error {
	input := up.Input
	input.Meta = sourceMetadata(up.Source, up.Decision.URL, f)
	d, err := s.decide(input)
	if err != nil {
		return err
	}
	old := up.Decision
	if d.Action != "allow" || d.URL != old.URL || d.Proxy != old.Proxy || d.Cookies != old.Cookies ||
		d.Mode != old.Mode || d.Policy != old.Policy || d.Quality != old.Quality || !s.Credentials.Valid(up.Selection.Scope) {
		return api.Err(403, "denied", "Source unavailable under current policy")
	}
	// A later attempt cannot relax a limit learned from another format.
	if old.MaxHeight > 0 && (d.MaxHeight == 0 || old.MaxHeight < d.MaxHeight) {
		d.MaxHeight = old.MaxHeight
	}
	if old.MaxBitrate > 0 && (d.MaxBitrate == 0 || old.MaxBitrate < d.MaxBitrate) {
		d.MaxBitrate = old.MaxBitrate
	}
	up.Input, up.Decision = input, d
	return nil
}

func applyLimits(d rules.Decision, c *quality.Choice) error {
	f := &c.Video
	if d.MaxHeight > 0 && d.MaxHeight < c.MaxHeight {
		c.MaxHeight = d.MaxHeight
		c.TargetHeight = min(c.TargetHeight, c.MaxHeight)
		if c.MinHeight > c.MaxHeight || !f.Progressive && f.Height > c.MaxHeight {
			return api.Err(422, "no_compatible_format", "Height outside playback limits")
		}
	}
	if d.MaxBitrate > 0 && (c.MaxBitrate == 0 || d.MaxBitrate < c.MaxBitrate) {
		c.MaxBitrate = d.MaxBitrate
		if f.Bitrate > c.MaxBitrate || c.Audio != nil && c.Audio.Bitrate > c.MaxBitrate-f.Bitrate {
			return api.Err(422, "no_compatible_format", "Bitrate outside playback limits")
		}
	}
	return verifiedHeight(c)
}

func (s *Server) newTransfer(ctx context.Context, up *upstream, c quality.Choice, explicit bool) (*transfer, error) {
	if err := ctx.Err(); err != nil {
		up.Route.Close()
		return nil, err
	}
	if up.Source.Live && (explicit || up.Input.Player == "unity") {
		up.Route.Close()
		return nil, api.Err(422, "unsupported_format", "live requires AVPro or web playback")
	}
	persistent := s.persistent(up.sourcePlan, explicit) && !up.Source.Live && (explicit || !segmented(c.Video) || up.Source.Duration > 0)
	if explicit && !persistent {
		up.Route.Close()
		return nil, persistenceDisabled()
	}
	if c.Audio != nil {
		audio := *c.Audio
		c.Audio = &audio
	}
	probe := *up
	if up.Source.Extractor != "direct" && !up.Source.Live {
		client := *up.Client
		client.Transport = segmentTransport{s: s, base: client.Transport, flow: up.flow(), scope: up.Selection.Scope}
		probe.Client = &client
	}
	if err := probe.probePair(ctx, &c); err != nil {
		up.Route.Close()
		if ctx.Err() == nil {
			s.invalidate(up)
		}
		return nil, err
	}
	if f := &c.Video; f.Progressive && f.ProgressiveHeight != f.Height && up.Source.Extractor != "direct" {
		if err := s.recheckSource(up, f); err != nil {
			up.Route.Close()
			return nil, err
		}
	}
	if err := applyLimits(up.Decision, &c); err != nil {
		up.Route.Close()
		return nil, err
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
	discardPartial := !processed(c) && !explicit && (cache.StrongETag(f.ETag) == "" || f.Size <= 0)
	if !processed(c) && !explicit {
		if discardPartial {
			key = api.Digest(key + api.ID())
		} else {
			key = api.Digest(fmt.Sprintf("%s:%q:%d:%q", key, []string{alias, f.URL, up.Decision.Proxy, up.Decision.Policy, sel.Profile}, sel.Generation, f.Headers))
		}
	}
	if processed(c) {
		key = api.Digest(fmt.Sprintf("%s:%s:%s:%d:%t", key, s.processingKey(c, up.Input.Player), quality, sel.Generation, explicit))
		if c.Virtual && !explicit {
			// A representation cannot be shared more widely than its inputs.
			key = api.Digest(key + sourceKey(up, c.Video, persistent) + sourceKey(up, *c.Audio, persistent))
		}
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
	// Index time belongs to this resolve, including time spent waiting on
	// another viewer. A reused transfer's old deadline is not our budget.
	if c.Virtual && up.indexDeadline.IsZero() {
		up.indexDeadline = time.Now().Add(s.budget.index)
	}
	t, err := s.attach(ctx, v, up, persistent, func(ctx context.Context, t *transfer) error {
		up := t.up
		t.progressive = f.Progressive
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
			newID := v.ID
			v, err = s.library.Begin(v)
			if err != nil {
				return err
			}
			s.pool.mu.Lock()
			t.v = v
			t.discardPartial = discardPartial && v.ID == newID && v.State == "partial"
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
		err = s.startPipeline(ctx, t, c, explicit)
		if err != nil && ctx.Err() == nil && canFallback(err) {
			s.invalidate(up)
		}
		return err
	})
	if err != nil || !c.Virtual {
		return t, err
	}
	// The index belongs to the transfer; the policy belongs to each caller,
	// including viewers joining a previously prepared layout.
	_, height := t.representation()
	if height != c.Video.Height {
		c.Video.Height = height
		err = s.recheckSource(up, &c.Video)
	}
	if err == nil {
		err = applyLimits(up.Decision, &c)
	}
	if err == nil && (height < c.MinHeight || height > c.MaxHeight) {
		err = api.Err(422, "no_compatible_format", "MP4 dimensions outside playback limits")
	}
	if err != nil {
		s.release(t)
		return nil, err
	}
	return t, nil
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
	info, err := s.media.Probe(t.ctx, t.file.Path())
	if err != nil {
		return err
	}
	return s.publishFile(t, t.file.Path(), size, info)
}
func (s *Server) serveTransfer(w *limitedWriter, r *http.Request, t *transfer, name string) error {
	if p := t.processing; p != nil {
		if p.segments != nil || p.movie != nil {
			if p.segments != nil {
				if err := p.segments.Serve(w, r, name); err != nil || p.lazy == nil {
					return err
				}
			} else {
				if name != t.name {
					return missing()
				}
				w.Header().Set("Content-Type", "video/mp4")
				w.Header().Set("Cache-Control", "private, no-store")
				w.Header().Set("Referrer-Policy", "no-referrer")
				body := io.NewSectionReader(p.movie.Reader(r.Context()), 0, p.movie.Size())
				http.ServeContent(w, r, name, time.Time{}, body)
			}
			if w.played(r, nil) && !t.failed() && !t.queued.Load() && s.finishAutomatically(t) {
				s.prefetch(t)
			}
			return nil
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
		if w.played(r, nil) && s.finishAutomatically(t) {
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
		if t.retiring == nil && t.queued.Load() && t.v.Scope == j.Scope && t.v.Quality == j.Quality && t.up.Input.URL == raw {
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

const (
	resolveTimeout  = 18 * time.Second
	fallbackReserve = 3 * time.Second
	indexTimeout    = 9 * time.Second
)

func canFallback(err error) bool {
	if errors.Is(err, context.Canceled) {
		return false
	}
	var status *api.Error
	return !errors.As(err, &status) || status.Status >= 500 || status.Code == "no_compatible_format" ||
		status.Code == "unsupported_format" || status.Code == "range_unavailable"
}

// Only failures local to the selected media warrant another expensive attempt.
// In particular, changing tracks cannot fix storage pressure or a busy worker.
func retryableTrack(code string) bool {
	switch code {
	case "range_unavailable", "unsupported_format", "no_compatible_format", "representation_changed", "upstream", "upstream_error":
		return true
	}
	return false
}

func fallbackReason(err error) string {
	if err == nil {
		return "no_better_format"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "preparation_timeout"
	}
	var status *api.Error
	if errors.As(err, &status) {
		switch status.Code {
		case "range_unavailable", "unsupported_format", "no_compatible_format", "transcode_busy", "storage_full", "representation_changed":
			return status.Code
		}
	}
	return "source_unavailable"
}

// A pinned copy is a floor for online selection only while still eligible.
// Probing a different format can tighten either source-wide limit.
func pinnedHeight(t *transfer, d rules.Decision) int {
	if t == nil || d.MaxHeight > 0 && t.v.Height > d.MaxHeight || d.MaxBitrate > 0 && t.v.Bitrate > d.MaxBitrate {
		return 0
	}
	return t.v.Height
}

func (s *Server) obtain(ctx context.Context, in api.ResolveRequest, client string, explicit bool, scope string) (*transfer, playback, error) {
	input := playback{input: rules.Input{URL: in.URL, Client: client, Player: in.Player}}
	p, err := s.plan(input.input)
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
	local := p.Decision.Action == "cache_only" || p.Decision.Action == "serve_local"
	direct := !explicit && in.Player != "web" && len(vs) > 0 && vs[0].Extractor == "direct"
	if !explicit && in.Player != "web" && len(vs) > 0 && vs[0].Imported {
		local = true
	}
	// A compatible direct copy needs no upgrade, but a master playlist
	// may also offer a rendition that is absent from the local library.
	cached, matched, err := s.selectCached(ctx, p, in, vs, explicit, local || direct)
	if err != nil {
		return nil, input, err
	}
	if local && cached == nil {
		return nil, input, api.Err(404, "cache_miss", "no matching cached variant")
	}
	if cached != nil {
		v := cached.v
		if explicit || local || in.Player == "web" || v.Imported || v.Extractor == "direct" || v.Height == 0 || cached.processing != nil {
			return cached, playback{input: matched}, nil
		}
		d, e := s.decide(matched)
		if e != nil {
			s.release(cached)
			return nil, input, e
		}
		c, _, e := s.choices([]resolver.Format{cachedFormat(v)}, in, d, quality.Cached, false, false)
		if e != nil || d.Action != "allow" || v.Height >= c.TargetHeight {
			return cached, playback{input: matched}, nil
		}
		// Pin the ready alternative against eviction until preparation finishes.
		defer func() {
			if cached != nil {
				s.release(cached)
			}
		}()
	}
	var up *upstream
	useCache := func(cause error) (*transfer, playback, error) {
		if ctx.Err() != nil {
			return nil, input, ctx.Err()
		}
		if !canFallback(cause) {
			return nil, input, cause
		}
		if cached != nil {
			end := observe.Start(observe.Attempt(ctx, 0, "cache", cached.v.Height), "local_fallback")
			current, err := s.plan(matched)
			if err == nil && up != nil {
				_, _, err = s.choices([]resolver.Format{cachedFormat(cached.v)}, in, up.Decision, quality.Cached, false, false)
			}
			if err == nil {
				v, e := s.video(cached.v.ID)
				if e != nil || v.State != "ready" || cached.ctx.Err() != nil || current.Selection.Scope != v.Scope ||
					current.Selection.Generation != v.Generation || current.Decision.Proxy != p.Decision.Proxy || current.Decision.URL != p.Decision.URL {
					err = missing()
				} else {
					err = ctx.Err()
				}
			}
			end(err)
			if err != nil {
				return nil, input, err
			}
			t := cached
			cached = nil
			return t, playback{input: matched, reason: fallbackReason(cause)}, nil
		}
		return nil, input, cause
	}
	primary := ctx
	game := !explicit && in.Player != "web"
	if game {
		end, ok := ctx.Deadline()
		var cancel context.CancelFunc
		if limit := time.Now().Add(s.budget.total); !ok || end.After(limit) {
			end = limit
			ctx, cancel = context.WithDeadline(ctx, end)
			defer cancel()
		}
		primary, cancel = attemptDeadline(ctx, end.Add(-s.budget.reserve), observe.Primary)
		defer cancel()
	}
	up, _, err = s.extract(primary, p, "")
	if err != nil {
		if cached == nil && len(vs) > 0 && !local && ctx.Err() == nil {
			var status *api.Error
			if !errors.As(err, &status) || status.Status >= 500 {
				end := observe.Start(ctx, "offline_fallback")
				t, hit, e := s.selectCached(ctx, p, in, vs, explicit, true)
				if t != nil || e != nil {
					end(e)
					return t, playback{input: hit, reason: fallbackReason(err)}, e
				}
				end(missing())
			}
		}
		return useCache(err)
	}
	if cached != nil {
		// Metadata may impose a different profile or a tighter server limit.
		if _, _, e := s.choices([]resolver.Format{cachedFormat(cached.v)}, in, up.Decision, quality.Cached, false, false); e != nil || up.Source.Live {
			s.release(cached)
			cached = nil
		}
	}
	use := quality.Playback
	if explicit {
		use = quality.Download
	}
	c, backup, err := s.choices(up.Source.Formats, in, up.Decision, use, false, up.Source.Live)
	if err != nil || cached != nil && c.Video.Height > 0 && c.Video.Height <= cached.v.Height {
		up.Route.Close()
		return useCache(err)
	}
	// The final third of the reserve belongs to an already pinned copy.
	// A stalled network alternative must not consume the time to revalidate it.
	fallback := ctx
	if game && cached != nil {
		end, _ := ctx.Deadline()
		var cancel context.CancelFunc
		fallback, cancel = attemptDeadline(ctx, end.Add(-s.budget.reserve/3), observe.Reserve)
		defer cancel()
	}
	if game && in.Player == "unity" && !up.Source.Live && (c.Virtual || !processed(c)) {
		t, selected, err := s.unity(fallback, primary, in, up, c, cached)
		if err != nil {
			return useCache(err)
		}
		return t, selected, nil
	}
	up.verifyStart = !explicit && in.Player == "avpro" && (cached != nil || backup.Name != "" || c.TranscodeVideo || c.TranscodeAudio)
	selected := playback{input: up.Input}
	step, ready := false, false
	attempt := primary
	for n := 1; ; n++ {
		work := observe.Attempt(attempt, n, s.candidateRoute(up, c), c.Video.Height)
		stage := "prepare"
		if ready {
			stage = "fallback"
		}
		end := observe.Start(work, stage)
		t, err := s.newTransfer(work, up, c, explicit)
		localHeight := pinnedHeight(cached, up.Decision)
		floor := max(backup.Video.Height, localHeight)
		if err == nil {
			_, height := t.representation()
			if localHeight > 0 && height <= localHeight || step && height > 0 && height <= floor {
				// Extractor dimensions are only a prediction. Do not trade a
				// pinned file or a better ready route for a worse actual track.
				s.release(t)
				err = api.Err(422, "no_compatible_format", "No improvement over ready media")
			} else {
				if selected.reason == "" && height > 0 && height < c.TargetHeight {
					selected.reason = "below_target"
				}
				selected.input = up.Input
				end(nil)
				return t, selected, nil
			}
		}
		if attempt.Err() != nil {
			err = attempt.Err()
		}
		end(err)
		if ready || !game || ctx.Err() != nil || !canFallback(err) {
			return useCache(err)
		}
		var status *api.Error
		if errors.As(err, &status) && status.Status == http.StatusInsufficientStorage {
			return useCache(err)
		}
		if selected.reason == "" {
			selected.reason = fallbackReason(err)
		}
		var retry quality.Choice
		if !up.Source.Live && primary.Err() == nil && status != nil && retryableTrack(status.Code) &&
			(up.indexDeadline.IsZero() || time.Now().Before(up.indexDeadline)) {
			badAudio := failedAudio(err)
			if !step {
				retry = c.LowerVirtual(up.Source.Formats, floor, badAudio)
				step = retry.Name != ""
			}
			// FFmpeg may understand a layout the indexer doesn't. Verify
			// one segment within the original primary budget.
			if retry.Name == "" && c.Virtual && !badAudio && status.Code == "unsupported_format" &&
				in.Player == "avpro" && up.Source.Duration > 0 && s.C.Settings.Get("transcode.mode") != "never" && !s.media.Busy() {
				retry = c
				retry.Virtual = false
				up.verifyStart = true
			}
		}
		if retry.Name == "" {
			if backup.Name == "" || backup.Video.Height > 0 && backup.Video.Height <= localHeight {
				return useCache(err)
			}
			// Only the ready alternative can use the final reserve.
			step, ready = false, true
			attempt, retry = fallback, backup
		}
		up, err = s.nextAttempt(up)
		if err != nil {
			return useCache(err)
		}
		c = retry
	}
}
func (s *Server) resolve(w http.ResponseWriter, r *http.Request) (result error) {
	start := time.Now()
	var in api.ResolveRequest
	if err := api.Decode(r, &in); err != nil {
		return err
	}
	if in.MaxHeight < 0 {
		return api.Err(400, "invalid_height", "Invalid player height")
	}
	if in.Player != "avpro" && in.Player != "unity" && in.Player != "web" {
		return api.Err(400, "invalid_player", "unknown player")
	}
	client := "wrapper"
	if in.Player == "web" {
		client = "web"
	}
	ctx := r.Context()
	if client == "wrapper" {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, start.Add(s.budget.total))
		defer cancel()
	}
	ctx = observe.With(ctx, s.logger, in.Player)
	end := observe.Start(ctx, "resolve")
	defer func() {
		if errors.Is(result, context.DeadlineExceeded) {
			result = api.Err(504, "preparation_timeout", "Playback preparation timed out")
		}
		end(result)
	}()
	t, input, err := s.obtain(ctx, in, client, false, "")
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		s.release(t)
		return err
	}
	route, height := t.representation()
	observe.Start(observe.Attempt(ctx, 0, route, height), "selected")(nil)
	res, err := s.issue(ctx, t, input)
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
