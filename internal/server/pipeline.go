package server

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"vrcvh/internal/api"
	"vrcvh/internal/bandwidth"
	"vrcvh/internal/cache"
	"vrcvh/internal/library"
	"vrcvh/internal/manifest"
	"vrcvh/internal/media"
	"vrcvh/internal/observe"
	"vrcvh/internal/quality"
	"vrcvh/internal/resolver"
	"vrcvh/internal/rules"
	"vrcvh/internal/virtualmp4"
)

type segmentServer interface {
	Height() int
	Serve(http.ResponseWriter, *http.Request, string) error
}
type indexedMovie interface {
	Size() int64
	Height() int
	Reader(context.Context) io.ReaderAt
}
type processing struct {
	dir      string
	segments segmentServer
	movie    indexedMovie
	lazy     *virtualmp4.Lazy
	files    []*cache.File
	options  media.Options
	choice   quality.Choice
	close    []func() error
	lock     sync.Mutex
	output   string
}

func (s *Server) choices(formats []resolver.Format, in api.ResolveRequest, d rules.Decision, use quality.Use, offline, live bool) (quality.Choice, quality.Choice, error) {
	limits := quality.Limits{MaxHeight: d.MaxHeight, MaxBitrate: d.MaxBitrate, Offline: offline, Live: live}
	if in.MaxHeight > 0 && (limits.MaxHeight == 0 || in.MaxHeight < limits.MaxHeight) {
		limits.MaxHeight = in.MaxHeight
	}
	limits.Busy = use == quality.Playback && s.media.Busy()
	return quality.Choose(s.C.Settings, formats, in.Player, in.Quality, d.Quality, use, limits)
}
func cachedFormat(v library.Video) resolver.Format {
	return resolver.Format{ID: v.ID, Ext: v.Ext, VideoCodec: v.VideoCodec, AudioCodec: v.AudioCodec, Size: v.Size, Seekable: true, Height: v.Height, FPS: v.FPS, Bitrate: v.Bitrate, Protocol: "http"}
}
func (s *Server) selectCached(ctx context.Context, p sourcePlan, in api.ResolveRequest, vs []library.Video, explicit, offline bool) (*transfer, rules.Input, error) {
	input := p.Input
	var formats []resolver.Format
	for _, v := range vs {
		if v.State == "ready" {
			formats = append(formats, cachedFormat(v))
		}
	}
	if len(formats) == 0 {
		return nil, input, nil
	}
	choice, _, err := s.choices(formats, in, p.Decision, quality.Cached, offline, false)
	if err != nil {
		return nil, input, nil
	}
	for _, v := range vs {
		if v.ID == choice.Video.ID {
			input.Meta = metadata(v)
			// A local import can have no origin. Never evaluate or queue an empty URL.
			if input.URL != "" {
				p.Decision, err = s.decide(input)
				if err != nil {
					return nil, input, err
				}
				choice, _, err = s.choices([]resolver.Format{cachedFormat(v)}, in, p.Decision, quality.Cached, offline, false)
				if err != nil {
					return nil, input, nil
				}
			}
			d := p.Decision
			if (explicit || in.Player == "web") && choice.Upgrade && !v.Imported && s.persistent(p, false) && d.Action != "cache_only" && d.Action != "serve_local" {
				if explicit {
					return nil, input, nil
				}
				s.queue.Add(v.Scope, input.URL, choice.Name, false, true)
			}
			// Jobs refer to durable originals, never the transient playback conversion.
			if !explicit && (choice.TranscodeVideo || choice.TranscodeAudio || choice.Remux) {
				return s.processCached(ctx, v, input, choice)
			}
			t, err := s.hit(ctx, v)
			return t, input, err
		}
	}
	return nil, input, nil
}
func (s *Server) processCached(ctx context.Context, v library.Video, input rules.Input, c quality.Choice) (*transfer, rules.Input, error) {
	key := api.Digest("derived:" + v.Key + ":" + c.Name + ":" + s.processingKey(c, input.Player))
	out := v
	out.Key = key
	out.ID = api.ID()
	out.Ext = "mp4"
	out.Quality = c.Name
	t, err := s.attach(ctx, out, nil, false, func(ctx context.Context, t *transfer) error {
		t.dir = filepath.Join(s.workDir(), "session-"+out.ID)
		if err := os.MkdirAll(t.dir, 0700); err != nil {
			return err
		}
		file, err := s.openVideo(v)
		if err != nil {
			return err
		}
		defer file.Close()
		h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.ServeContent(w, r, "clip."+v.Ext, time.Time{}, io.NewSectionReader(file, 0, v.Size))
		})
		video := media.Input{Name: "media." + v.Ext, Handler: h}
		t.processing = &processing{choice: c, options: s.outputOptions(t, c, video, t.dir)}
		return s.assemble(ctx, t)
	})
	return t, input, err
}
func segmented(f resolver.Format) bool {
	return f.Protocol == "m3u8" || f.Protocol == "dash" || len(f.Fragments) > 0
}
func processed(c quality.Choice) bool {
	return c.Remux || c.TranscodeVideo || c.TranscodeAudio || c.Audio != nil || segmented(c.Video)
}
func (s *Server) lazyPlayback(player string) bool {
	return player == "avpro" || player == "unity" && s.C.Settings.Bool("playback.unity_lazy_mp4")
}
func (s *Server) processingKey(c quality.Choice, player string) string {
	audio := ""
	if c.Audio != nil {
		audio = fmt.Sprintf("%q:%d:%q:%q", c.Audio.ID, c.Audio.Size, c.Audio.ETag, c.Audio.AudioCodec)
	}
	key := fmt.Sprintf("%s:%t:%t:%t:%d:%d:%d:%d:%d:virtual-v1=%t", audio, c.TranscodeVideo, c.TranscodeAudio, c.Remux,
		c.Video.Height, c.MinHeight, c.TargetHeight, c.MaxHeight, c.MaxBitrate, c.Virtual)
	if c.Virtual && s.lazyPlayback(player) {
		key += ":lazy:" + player
	}
	return key
}
func (s *Server) releaseBytes(t *transfer) func(int64) {
	if t.persistent {
		return func(n int64) { s.library.ReleaseBytes(t.v.ID, n) }
	}
	return func(n int64) {
		t.reserved.Add(-n)
		s.pool.temporary.Add(-n)
	}
}
func (s *Server) outputOptions(t *transfer, c quality.Choice, video media.Input, dir string) media.Options {
	// Segments always encodes video, even for an otherwise copyable remux.
	height := min(c.TargetHeight, c.MaxHeight)
	if c.Video.Height > 0 {
		height = min(height, c.Video.Height)
	}
	return media.Options{
		Video: video, Dir: dir, Duration: t.v.Duration, RequireAudio: c.Audio != nil,
		TranscodeVideo: c.TranscodeVideo, TranscodeAudio: c.TranscodeAudio, Bitrate: c.MaxBitrate,
		Height: height, MinHeight: c.MinHeight, MaxHeight: c.MaxHeight,
		Reserve: func(n int64) error { return s.reserve(t, n) }, Release: s.releaseBytes(t),
	}
}

// Segment files outlive publication of the MP4. Register their reservation
// first so disposal closes the stream before returning any remaining bytes.
func (s *Server) segmentSpace(t *transfer) (func(int64) error, func(int64)) {
	if !t.persistent {
		return func(n int64) error { return s.reserve(t, n) }, s.releaseBytes(t)
	}
	id := api.ID()
	p := t.processing
	p.close = append(p.close, func() error { s.library.Release(id); return nil })
	return func(n int64) error { return s.library.ReserveFor(id, n) },
		func(n int64) { s.library.ReleaseBytes(id, n) }
}

func (s *Server) startPipeline(ctx context.Context, t *transfer, c quality.Choice, explicit bool) error {
	t.live = t.up.Source.Live
	if !processed(c) {
		var err error
		t.file, err = s.openCache(t, c.Video, t.dir, true)
		return err
	}
	p := &processing{dir: filepath.Join(s.workDir(), "work-"+t.v.ID), choice: c}
	t.processing = p
	if err := os.MkdirAll(p.dir, 0700); err != nil {
		return err
	}
	video, stream, err := s.track(t, c.Video, "video")
	if err != nil {
		return err
	}
	if stream != nil && stream.Live() {
		t.live = true
	}
	// VOD playlists support time seeks by segment, not HTTP byte ranges.
	seekable := stream != nil || c.Video.Seekable
	p.options = s.outputOptions(t, c, video, p.dir)
	if c.Audio != nil {
		audio, audioStream, err := s.track(t, *c.Audio, "audio")
		if err != nil {
			if c.Virtual {
				return audioTrackError{err}
			}
			return err
		}
		if audioStream != nil && audioStream.Live() {
			t.live = true
		}
		seekable = seekable && (audioStream != nil || c.Audio.Seekable)
		p.options.Audio = &audio
	}
	if t.live && (explicit || t.up.Input.Player == "unity") {
		return api.Err(422, "unsupported_format", "live requires AVPro or web playback")
	}
	if c.Virtual && !explicit && !t.live {
		return s.startVirtual(ctx, t)
	}
	if !explicit && t.up.Input.Player != "unity" {
		if stream != nil && c.Audio == nil && !c.TranscodeVideo && !c.TranscodeAudio {
			p.segments = stream
		} else if !t.live && t.v.Duration > 0 && seekable && s.C.Settings.Get("transcode.mode") != "never" {
			prepare := t.up.verifyStart || t.up.Input.Player == "avpro" && c.Audio == nil
			if prepare && s.media.Busy() {
				return api.Err(503, "transcode_busy", "Media processor busy")
			}
			opts := p.options
			opts.Adaptive = t.up.Input.Player == "web"
			opts.Reserve, opts.Release = s.segmentSpace(t)
			seg, err := s.media.Segments(t.ctx, opts)
			if err != nil {
				return err
			}
			p.segments = seg
			p.close = append(p.close, seg.Close)
			if prepare {
				end := observe.Start(ctx, "first_segment")
				err := seg.Prepare(ctx)
				end(err)
				if err != nil {
					return err
				}
			}
		}
		if p.segments != nil {
			t.name = "master.m3u8"
			return nil
		}
		if t.up.verifyStart && !t.live && t.up.Input.Player == "avpro" && t.v.Duration > 0 && !seekable {
			return api.Err(422, "range_unavailable", "Random access unavailable")
		}
	}
	if t.live {
		return api.Err(422, "unsupported_format", "live format not supported")
	}
	return s.assemble(ctx, t)
}
func (s *Server) startVirtual(ctx context.Context, t *transfer) (result error) {
	ctx, cancel := context.WithDeadlineCause(ctx, t.up.indexDeadline, observe.Index)
	defer cancel()
	end := observe.Start(ctx, "index")
	defer func() {
		if ctx.Err() != nil {
			result = ctx.Err()
		}
		end(result)
	}()

	p := t.processing
	c := p.choice
	video := virtualmp4.Input{Source: p.files[0], Size: c.Video.Size}
	audio := virtualmp4.Input{Source: p.files[1], Size: c.Audio.Size}
	player := t.up.Input.Player
	var movie indexedMovie
	if s.lazyPlayback(player) {
		minReferences := 0
		if player == "unity" {
			minReferences = 32
		}
		lazy, err := virtualmp4.NewLazy(ctx, video, audio, minReferences)
		if err != nil {
			return err
		}
		if lazy != nil {
			p.lazy = lazy
			movie = lazy
		}
	}
	if movie == nil {
		file, err := virtualmp4.New(ctx, video, audio)
		if err != nil {
			return err
		}
		movie = file
	}
	if p.lazy != nil && player == "avpro" {
		p.segments = p.lazy
		t.name = "master.m3u8"
	} else {
		p.movie = movie
	}
	return nil
}

func (s *Server) track(t *transfer, f resolver.Format, label string) (media.Input, *manifest.Stream, error) {
	p := t.processing
	dir := filepath.Join(p.dir, label)
	if !p.choice.Virtual || segmented(f) {
		if err := os.MkdirAll(dir, 0700); err != nil {
			return media.Input{}, nil, err
		}
	}
	if segmented(f) {
		client := *t.up.Client
		client.Transport = segmentTransport{s: s, t: t, base: client.Transport, flow: t.up.flow()}
		c := p.choice
		bits := c.MaxBitrate
		if bits > 0 && c.Audio != nil {
			if label == "video" {
				bits -= c.Audio.Bitrate
			} else {
				bits -= c.Video.Bitrate
			}
			if bits <= 0 {
				return media.Input{}, nil, api.Err(422, "no_compatible_format", "Insufficient track bandwidth")
			}
		}
		reserve, release := s.segmentSpace(t)
		stream, err := manifest.New(t.ctx, manifest.Options{
			Dir: dir, Client: &client, Format: f, Settings: s.C.Settings,
			Height: c.TargetHeight, MinHeight: c.MinHeight, MaxHeight: c.MaxHeight,
			MaxFPS: c.MaxFPS, HDR: c.HDR, MaxBitrate: bits, AllowsCodec: c.AllowsCodec,
			Adaptive: t.up.Input.Player == "web", Reserve: reserve, Release: release,
		})
		if err != nil {
			return media.Input{}, nil, err
		}
		p.close = append(p.close, stream.Close)
		h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if err := stream.Serve(w, r, strings.TrimPrefix(r.URL.Path, "/")); err != nil {
				api.Fail(w, err)
			}
		})
		return media.Input{Handler: h, Name: "master.m3u8"}, stream, nil
	}
	var file *cache.File
	var closeFile func() error
	var err error
	if p.choice.Virtual {
		file, closeFile, err = s.acquireSource(t, f)
	} else {
		file, err = s.openCache(t, f, dir, false)
		if err == nil {
			closeFile = file.Close
		}
	}
	if err != nil {
		return media.Input{}, nil, err
	}
	p.close = append(p.close, closeFile)
	p.files = append(p.files, file)
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := file.Serve(w, r, "application/octet-stream"); err != nil {
			api.Fail(w, err)
		}
	})
	return media.Input{Handler: h, Name: "media." + f.Ext}, nil, nil
}
func (s *Server) assemble(ctx context.Context, t *transfer) error {
	p := t.processing
	p.lock.Lock()
	defer p.lock.Unlock()
	if p.output != "" {
		return nil
	}
	target := filepath.Join(t.dir, "converted.mp4")
	defer os.Remove(target + ".tmp")
	work, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(t.ctx, cancel)
	defer stop()
	info, err := s.media.Convert(work, p.options, target)
	if err != nil {
		return err
	}
	if p.movie == nil && p.segments == nil {
		// An encoder ceiling is not the measured output (no upscaling).
		p.options.Height = info.Height
	}
	st, err := os.Stat(target)
	if err != nil {
		return err
	}
	if t.persistent {
		t.publishMu.Lock()
		defer t.publishMu.Unlock()
		if err = s.publishFile(t, target, st.Size(), info); err != nil {
			return err
		}
		p.output = s.library.Path(t.v)
	} else {
		p.output = target
	}
	return nil
}
func (s *Server) publishFile(t *transfer, path string, size int64, info media.Info) error {
	if !s.Credentials.Valid(t.v.Scope) || t.ctx.Err() != nil {
		return missing()
	}
	if _, err := s.DB.Exec(`UPDATE variants SET height=?,duration=?,video_codec=?,audio_codec=?,fps=?,bitrate=? WHERE id=? AND state='partial'`, info.Height, info.Duration, info.VideoCodec, info.AudioCodec, info.FPS, info.Bitrate, t.v.ID); err != nil {
		return err
	}
	if err := s.library.Publish(t.v.ID, path, size); err != nil {
		return err
	}
	t.published = true
	return nil
}

type segmentTransport struct {
	scope string
	s     *Server
	t     *transfer
	base  http.RoundTripper
	flow  bandwidth.Flow
}

func (st segmentTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if st.scope != "" && !st.s.Credentials.Valid(st.scope) {
		return nil, missing()
	}
	f := st.flow
	if st.t != nil {
		f.Background = st.t.foreground.Load() == 0
	}
	release, err := st.s.bandwidth.Acquire(r.Context(), f)
	if err != nil {
		return nil, err
	}
	res, err := st.base.RoundTrip(r)
	if err != nil {
		release()
		return nil, err
	}
	res.Body = &meteredBody{res.Body, release, func(n int) error { return st.s.bandwidth.Wait(r.Context(), f, n) }}
	return res, nil
}

type meteredBody struct {
	io.ReadCloser
	release func()
	wait    func(int) error
}

func (b *meteredBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if n > 0 {
		if e := b.wait(n); e != nil {
			return 0, e
		}
	}
	return n, err
}
func (b *meteredBody) Close() error { defer b.release(); return b.ReadCloser.Close() }
