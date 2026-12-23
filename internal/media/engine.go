// Package media processes private, server-owned files and seekable local inputs.
package media

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"vrcvh/internal/api"
	"vrcvh/internal/config"
	"vrcvh/internal/process"
	"vrcvh/internal/settings"
)

type Engine struct {
	tools   config.Tools
	reg     *settings.Values
	mu      sync.Mutex
	active  int64
	changed chan struct{}
}

func New(tools config.Tools, reg *settings.Values) *Engine {
	return &Engine{tools: tools, reg: reg, changed: make(chan struct{})}
}

func (e *Engine) Busy() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.active >= e.reg.Int("transcode.concurrent")
}

func (e *Engine) acquire(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, e.reg.Duration("transcode.queue_timeout"))
	defer cancel()
	e.mu.Lock()
	defer e.mu.Unlock()
	for e.active >= e.reg.Int("transcode.concurrent") {
		changed := e.changed
		e.mu.Unlock()
		select {
		case <-changed:
		case <-ctx.Done():
			e.mu.Lock()
			if ctx.Err() == context.Canceled {
				return ctx.Err()
			}
			return api.Err(503, "transcode_busy", "Media processing queue is full")
		}
		e.mu.Lock()
	}
	e.active++
	return nil
}
func (e *Engine) release() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.active--
	close(e.changed)
	e.changed = make(chan struct{})
}

func unsupported() error { return api.Err(422, "unsupported_format", "Invalid or unsupported media") }

// Commands never inherit proxy settings, credentials or FFREPORT (which could
// write a command trace including private input capabilities to disk).
func command(ctx context.Context, name string, args ...string) *exec.Cmd {
	cmd := process.Command(ctx, name, args...)
	cmd.Env = []string{"LC_ALL=C"}
	for _, k := range []string{"SystemRoot", "TEMP", "TMP", "TMPDIR"} {
		if v := os.Getenv(k); v != "" {
			cmd.Env = append(cmd.Env, k+"="+v)
		}
	}
	return cmd
}

func (e *Engine) args() []string {
	return []string{"-hide_banner", "-loglevel", "error", "-nostdin", "-xerror", "-filter_threads", e.reg.Get("transcode.threads"), "-y"}
}

// Whitelist the demuxers as well as protocols. In particular a playlist renamed
// to .mp4 must never cause a second open of a local file or a network URL.
const containers = "mov,matroska,webm,avi,mpegts,mpeg,flv,ogg,asf,h264,hevc,av1"
const audioContainers = ",aac,mp3,flac,wav,ac3,eac3,opus"
const images = ",jpeg_pipe,png_pipe,webp_pipe,gif,bmp_pipe"

type Info struct {
	VideoCodec, AudioCodec string
	Width, Height          int
	Duration, FPS          float64
	Bitrate                int64
}

type probeData struct {
	Format struct {
		Duration string
		Bitrate  string `json:"bit_rate"`
	}
	Streams []struct {
		Codec         string `json:"codec_name"`
		Kind          string `json:"codec_type"`
		Rate          string `json:"avg_frame_rate"`
		Width, Height int
		Duration      string
		Disposition   struct {
			Attached int `json:"attached_pic"`
		}
	}
}

func seconds(raw string) float64 {
	f, err := strconv.ParseFloat(raw, 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) || f < 0 {
		return 0
	}
	return f
}
func (e *Engine) Probe(ctx context.Context, path string) (Info, error) {
	return e.probe(ctx, path, false)
}
func (e *Engine) probe(ctx context.Context, path string, verify bool) (Info, error) {
	var info Info
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cmd := command(ctx, e.tools.FFprobe, "-v", "error", "-threads", e.reg.Get("transcode.threads"), "-protocol_whitelist", "file", "-format_whitelist", containers, "-show_entries", "format=duration,bit_rate:stream=codec_name,codec_type,width,height,avg_frame_rate,duration:stream_disposition=attached_pic", "-of", "json", "-i", "file:"+path)
	pipe, err := cmd.StdoutPipe()
	if err != nil || cmd.Start() != nil {
		return info, api.Err(503, "probe_unavailable", "Media probe unavailable")
	}
	data, err := io.ReadAll(io.LimitReader(pipe, 1<<20))
	pipe.Close()
	var result probeData
	if cmd.Wait() != nil || err != nil || json.Unmarshal(data, &result) != nil {
		return info, unsupported()
	}
	info.Duration = seconds(result.Format.Duration)
	info.Bitrate, _ = strconv.ParseInt(result.Format.Bitrate, 10, 64)
	for _, s := range result.Streams {
		if s.Disposition.Attached != 0 {
			continue
		}
		if verify && (s.Kind == "video" || s.Kind == "audio") && math.Abs(seconds(s.Duration)-info.Duration) > math.Max(0.5, info.Duration*0.01) {
			return Info{}, unsupported()
		}
		switch s.Kind {
		case "video":
			if info.VideoCodec != "" {
				continue
			}
			info.VideoCodec = s.Codec
			info.Width = s.Width
			info.Height = s.Height
			n, d, _ := strings.Cut(s.Rate, "/")
			if den := seconds(d); den > 0 {
				info.FPS = seconds(n) / den
			}
		case "audio":
			if info.AudioCodec == "" {
				info.AudioCodec = s.Codec
			}
		}
	}
	if info.VideoCodec == "" || info.Width <= 0 || info.Height <= 0 || info.Duration <= 0 {
		return Info{}, unsupported()
	}
	return info, nil
}

func tempOutput(out string) (string, error) {
	f, err := os.CreateTemp(filepath.Dir(out), ".media-*")
	if err != nil {
		return "", err
	}
	if err = f.Close(); err != nil {
		os.Remove(f.Name())
		return "", err
	}
	return f.Name(), nil
}

func (e *Engine) Thumbnail(ctx context.Context, path, out string) error {
	if err := e.acquire(ctx); err != nil {
		return err
	}
	defer e.release()
	tmp, err := tempOutput(out)
	if err != nil {
		return err
	}
	defer os.Remove(tmp)
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	args := append(e.args(), "-protocol_whitelist", "file", "-format_whitelist", containers+images, "-threads", e.reg.Get("transcode.threads"), "-i", "file:"+path, "-map", "0:v:0", "-frames:v", "1", "-vf", "scale=480:-2", "-c:v", "libwebp", "-quality", "80", "-threads", e.reg.Get("transcode.threads"), "-f", "webp", "file:"+tmp)
	if command(ctx, e.tools.FFmpeg, args...).Run() != nil {
		return unsupported()
	}
	var header [12]byte
	f, err := os.Open(tmp)
	if err != nil {
		return err
	}
	_, err = io.ReadFull(f, header[:])
	f.Close()
	if err != nil || !bytes.Equal(header[:4], []byte("RIFF")) || !bytes.Equal(header[8:], []byte("WEBP")) {
		return unsupported()
	}
	return os.Rename(tmp, out)
}
