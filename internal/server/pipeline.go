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
	"vrcvh/internal/library"
	"vrcvh/internal/manifest"
	"vrcvh/internal/media"
	"vrcvh/internal/quality"
	"vrcvh/internal/resolver"
	"vrcvh/internal/rules"
)

type segmentServer interface {
	Serve(http.ResponseWriter, *http.Request, string) error
	Close() error
}
type processing struct {
	dir      string
	segments segmentServer
	options  media.Options
	choice   quality.Choice
	close    []func() error
	lock     sync.Mutex
	output   string
}

func (s *Server) selectChoice(formats []resolver.Format, player, requested string, d rules.Decision, cached bool) (quality.Choice, error) {
	if d.MaxHeight > 0 || d.MaxBitrate > 0 {
		allowed := make([]resolver.Format, 0, len(formats))
		for _, f := range formats {
			if d.MaxHeight > 0 && f.Height > d.MaxHeight || d.MaxBitrate > 0 && f.Bitrate > d.MaxBitrate {
				continue
			}
			allowed = append(allowed, f)
		}
		formats = allowed
	}
	c, err := quality.Select(s.C.Settings, formats, player, requested, d.Quality, cached)
	if d.MaxHeight > 0 && (c.MaxHeight == 0 || d.MaxHeight < c.MaxHeight) {
		c.MaxHeight = d.MaxHeight
		c.TargetHeight = min(c.TargetHeight, d.MaxHeight)
	}
	if d.MaxBitrate > 0 && (c.MaxBitrate == 0 || d.MaxBitrate < c.MaxBitrate) {
		c.MaxBitrate = d.MaxBitrate
	}
	return c, err
}
func cachedFormat(v library.Video) resolver.Format {
	return resolver.Format{ID: v.ID, Ext: v.Ext, VideoCodec: v.VideoCodec, AudioCodec: v.AudioCodec, Size: v.Size, Seekable: true, Height: v.Height, FPS: v.FPS, Bitrate: v.Bitrate, Protocol: "http"}
}
func (s *Server) selectCached(ctx context.Context, p sourcePlan, in api.ResolveRequest, vs []library.Video, explicit bool) (*transfer, rules.Input, error) {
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
	choice, err := s.selectChoice(formats, in.Player, in.Quality, p.Decision, true)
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
				choice, err = s.selectChoice([]resolver.Format{cachedFormat(v)}, in.Player, in.Quality, p.Decision, true)
				if err != nil {
					return nil, input, nil
				}
			}
			d := p.Decision
			if choice.Upgrade && !v.Imported && s.persistent(p, false) && d.Action != "cache_only" && d.Action != "serve_local" {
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
	key := api.Digest("derived:" + v.Key + ":" + c.Name)
	out := v
	out.Key = key
	out.ID = api.ID()
	out.Ext = "mp4"
	out.Quality = c.Name
	t, err := s.attach(ctx, out, nil, false, func(t *transfer) error {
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
		t.processing = &processing{options: media.Options{Video: media.Input{Name: "media." + v.Ext, Handler: h}, Dir: t.dir, Duration: v.Duration, TranscodeAudio: c.TranscodeAudio, TranscodeVideo: c.TranscodeVideo, Height: c.TargetHeight, Reserve: func(n int64) error { return s.reserve(t, n) }}}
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
func processingKey(c quality.Choice) string {
	audio := ""
	if c.Audio != nil {
		audio = fmt.Sprintf("%s:%d:%s", c.Audio.ID, c.Audio.Size, c.Audio.ETag)
	}
	return fmt.Sprintf("%s:%t:%t:%t:%d", audio, c.TranscodeVideo, c.TranscodeAudio, c.Remux, c.Video.Height)
}
func (s *Server) releaseBytes(t *transfer) func(int64) {
	return func(n int64) {
		if !t.persistent {
			t.reserved.Add(-n)
			s.pool.temporary.Add(-n)
		}
	}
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
	p.options = media.Options{Video: video, Dir: p.dir, Duration: t.v.Duration, TranscodeVideo: c.TranscodeVideo, TranscodeAudio: c.TranscodeAudio, Height: c.Video.Height, Adaptive: t.up.Input.Player == "web", Bitrate: c.MaxBitrate, RequireAudio: c.Audio != nil, Reserve: func(n int64) error { return s.reserve(t, n) }}
	p.options.Release = s.releaseBytes(t)
	if c.Audio != nil {
		audio, _, err := s.track(t, *c.Audio, "audio")
		if err != nil {
			return err
		}
		p.options.Audio = &audio
	}
	if t.live && (explicit || t.up.Input.Player == "unity") {
		if t.persistent {
			s.library.Remove(t.v.ID, true)
		}
		return api.Err(422, "unsupported_format", "live requires AVPro or web playback")
	}
	if !explicit && t.up.Input.Player != "unity" {
		if stream != nil && c.Audio == nil && !c.TranscodeVideo && !c.TranscodeAudio {
			p.segments = stream
		} else if t.v.Duration > 0 && c.Video.Seekable && (c.Audio == nil || c.Audio.Seekable) && s.C.Settings.Get("transcode.mode") != "never" {
			seg, err := s.media.Segments(t.ctx, p.options)
			if err != nil {
				return err
			}
			p.segments = seg
			p.close = append(p.close, seg.Close)
		}
		if p.segments != nil {
			t.name = "master.m3u8"
			return nil
		}
	}
	if t.live {
		return api.Err(422, "unsupported_format", "live format not supported")
	}
	return s.assemble(ctx, t)
}
func (s *Server) track(t *transfer, f resolver.Format, label string) (media.Input, *manifest.Stream, error) {
	p := t.processing
	dir := filepath.Join(p.dir, label)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return media.Input{}, nil, err
	}
	if segmented(f) {
		client := *t.up.Client
		client.Transport = segmentTransport{s, t, client.Transport}
		stream, err := manifest.New(t.ctx, manifest.Options{Dir: dir, Client: &client, Format: f, Height: p.choice.TargetHeight, MaxHeight: p.choice.MaxHeight, MaxBitrate: p.choice.MaxBitrate, Adaptive: t.up.Input.Player == "web", Settings: s.C.Settings, Reserve: func(n int64) error { return s.reserve(t, n) }, Release: s.releaseBytes(t)})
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
	file, err := s.openCache(t, f, dir, false)
	if err != nil {
		return media.Input{}, nil, err
	}
	p.close = append(p.close, file.Close)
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
	if err := s.media.Convert(work, p.options, target); err != nil {
		return err
	}
	st, err := os.Stat(target)
	if err != nil {
		return err
	}
	if t.persistent {
		t.publishMu.Lock()
		defer t.publishMu.Unlock()
		if err = s.publishFile(t, target, st.Size()); err != nil {
			return err
		}
		p.output = s.library.Path(t.v)
	} else {
		p.output = target
	}
	return nil
}
func (s *Server) publishFile(t *transfer, path string, size int64) error {
	info, err := s.media.Probe(t.ctx, path)
	if err != nil {
		return err
	}
	if !s.Credentials.Valid(t.v.Scope) || t.ctx.Err() != nil {
		return missing()
	}
	if _, err = s.DB.Exec(`UPDATE variants SET height=?,duration=?,video_codec=?,audio_codec=?,fps=?,bitrate=? WHERE id=? AND state='partial'`, info.Height, info.Duration, info.VideoCodec, info.AudioCodec, info.FPS, info.Bitrate, t.v.ID); err != nil {
		return err
	}
	if err = s.library.Publish(t.v.ID, path, size); err != nil {
		return err
	}
	t.published = true
	return nil
}

type segmentTransport struct {
	s    *Server
	t    *transfer
	base http.RoundTripper
}

func (st segmentTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	f := bandwidth.Flow{Stream: st.t.v.Key, Source: st.t.v.Source, Proxy: st.t.up.Exit, Background: st.t.foreground.Load() == 0}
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
