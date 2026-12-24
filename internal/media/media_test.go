package media

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"vrcvh/internal/api"
	"vrcvh/internal/config"
	"vrcvh/internal/process"
	"vrcvh/internal/settings"
)

func engine(t *testing.T) *Engine {
	t.Helper()
	reg, err := settings.New(map[string]any{
		"transcode": map[string]any{"concurrent": int64(1), "queue_timeout": "100ms"},
		"playback":  map[string]any{"ahead": "4s"},
	})
	if err != nil {
		t.Fatal(err)
	}
	return New(config.Tools{FFmpeg: "ffmpeg", FFprobe: "ffprobe"}, reg)
}
func tool(t *testing.T, name string, args ...string) []byte {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	out, err := process.Command(ctx, name, append([]string{"-v", "error"}, args...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("%s: %v: %s", name, err, out)
	}
	return out
}
func fixture(t *testing.T) Options {
	t.Helper()
	dir := t.TempDir()
	v := filepath.Join(dir, "video.mp4")
	a := filepath.Join(dir, "audio.wav")
	tool(t, "ffmpeg", "-f", "lavfi", "-i", "testsrc2=s=640x512:r=10:d=10", "-f", "lavfi", "-i", "sine=d=10", "-map", "0:v", "-g", "20", "-c:v", "libx264", "-preset", "ultrafast", "-threads", "2", "-movflags", "faststart", v, "-map", "1:a", "-c:a", "pcm_s16le", a)
	input := func(path string) Input {
		return Input{Name: filepath.Base(path), Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/"+filepath.Base(path) {
				t.Errorf("Unexpected path %s", r.URL.Path)
			}
			http.ServeFile(w, r, path)
		})}
	}
	audio := input(a)
	return Options{Video: input(v), Audio: &audio, Duration: 10, Dir: dir, TranscodeAudio: true, Height: 512}
}
func TestMediaConvert(t *testing.T) {
	e := engine(t)
	o := fixture(t)
	ctx := t.Context()
	out := filepath.Join(o.Dir, "result.mp4")
	var used int64
	o.Reserve = func(n int64) error { used += n; return nil }
	if _, err := e.Convert(ctx, o, out); err != nil {
		t.Fatal(err)
	}
	info, err := e.Probe(ctx, out)
	if err != nil || info.VideoCodec != "h264" || info.AudioCodec != "aac" || info.Height != 512 || info.FPS != 10 || math.Abs(info.Duration-10) > 0.1 {
		t.Fatal(info, err)
	}
	b, err := os.ReadFile(out)
	if err != nil || used != int64(len(b)) || bytes.Index(b, []byte("moov")) >= bytes.Index(b, []byte("mdat")) {
		t.Fatal("wrong size or missing faststart", err)
	}
	thumb := filepath.Join(o.Dir, "thumb.webp")
	if err := e.Thumbnail(ctx, out, thumb); err != nil {
		t.Fatal(err)
	}
	if raw := tool(t, "ffprobe", "-show_entries", "stream=codec_name,width", "-of", "csv=p=0", thumb); strings.TrimSpace(string(raw)) != "webp,480" {
		t.Fatalf("bad thumbnail %q", raw)
	}
	o.Duration = 120
	bad := filepath.Join(o.Dir, "partial.mp4")
	if _, err := e.Convert(ctx, o, bad); err == nil {
		t.Fatal("truncated video was accepted")
	}
	if _, err := os.Stat(bad); !os.IsNotExist(err) {
		t.Fatal("published failed output")
	}
}

// Disallow the middle of the origin entirely. The header and a later
// keyframe are available, but a decoder reading through to the seek fails.
type sparseInput struct {
	*os.File
	pos, from, to int64
}

func (s *sparseInput) Seek(offset int64, whence int) (int64, error) {
	p, err := s.File.Seek(offset, whence)
	s.pos = p
	return p, err
}
func (s *sparseInput) Read(p []byte) (int, error) {
	if s.pos >= s.from && s.pos < s.to {
		return 0, io.ErrUnexpectedEOF
	}
	if s.pos < s.from && int64(len(p)) > s.from-s.pos {
		p = p[:s.from-s.pos]
	}
	n, err := s.File.Read(p)
	s.pos += int64(n)
	return n, err
}

func TestMediaSeekOverHole(t *testing.T) {
	e := engine(t)
	o := fixture(t)
	o.Video.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f, err := os.Open(filepath.Join(o.Dir, "video.mp4"))
		if err != nil {
			t.Error(err)
			return
		}
		defer f.Close()
		st, err := f.Stat()
		if err != nil {
			t.Error(err)
			return
		}
		file := &sparseInput{File: f, from: st.Size() / 3, to: st.Size() / 2}
		http.ServeContent(w, r, "video.mp4", time.Time{}, file)
	})
	s, err := e.Segments(t.Context(), o)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	response := httptest.NewRecorder()
	if err := s.Serve(response, httptest.NewRequest("GET", "/target-4.ts", nil), "target-4.ts"); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(o.Dir, "seek.ts")
	if err := os.WriteFile(path, response.Body.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	tool(t, "ffmpeg", "-xerror", "-i", path, "-f", "null", "-")
}

func TestMediaRemuxHLS(t *testing.T) {
	e := engine(t)
	dir := t.TempDir()
	tool(t, "ffmpeg", "-f", "lavfi", "-i", "testsrc2=s=160x128:r=10:d=4", "-f", "lavfi", "-i", "sine=d=4", "-c:v", "libx264", "-threads", "2", "-g", "20", "-c:a", "aac", "-f", "hls", "-hls_time", "2", "-hls_playlist_type", "vod", filepath.Join(dir, "master.m3u8"))
	in := Input{Handler: http.FileServer(http.Dir(dir)), Name: "master.m3u8"}
	result := filepath.Join(dir, "output.mp4")
	if _, err := e.Convert(t.Context(), Options{Video: in, RequireAudio: true, Duration: 4}, result); err != nil {
		t.Fatal(err)
	}
	info, err := e.Probe(t.Context(), result)
	if err != nil || info.VideoCodec != "h264" || info.AudioCodec != "aac" || math.Abs(info.Duration-4) > 0.2 {
		t.Fatal(info, err)
	}
	s, err := e.Segments(t.Context(), Options{Video: Input{Handler: in.Handler, Name: "output.mp4"}, RequireAudio: true, Duration: 4, Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	w := httptest.NewRecorder()
	if err := s.Serve(w, httptest.NewRequest("GET", "/target-1.ts", nil), "target-1.ts"); err != nil {
		t.Fatal(err)
	}
	segment := filepath.Join(dir, "seek.ts")
	if err = os.WriteFile(segment, w.Body.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	streams := tool(t, "ffprobe", "-show_entries", "stream=codec_name,start_time", "-of", "csv=p=0", segment)
	av := map[string]bool{}
	for line := range strings.Lines(string(streams)) {
		codec, pts, ok := strings.Cut(strings.TrimSpace(line), ",")
		if !ok {
			continue
		}
		start, err := strconv.ParseFloat(pts, 64)
		if err != nil || math.Abs(start-3.4) > 0.1 {
			t.Fatalf("out-of-sync seek: %q", streams)
		}
		av[codec] = true
	}
	if !av["aac"] || !av["h264"] {
		t.Fatalf("missing tracks %q", streams)
	}
}

func TestMediaSeekAligned(t *testing.T) {
	e := engine(t)
	o := fixture(t)
	o.Adaptive = true
	var reads atomic.Int32
	orig := o.Video.Handler
	o.Video.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { reads.Add(1); orig.ServeHTTP(w, r) })
	s, err := e.Segments(t.Context(), o)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	fetch := func(name string) []byte {
		t.Helper()
		w := httptest.NewRecorder()
		if err := s.Serve(w, httptest.NewRequest("GET", "/"+name, nil), name); err != nil {
			t.Fatal(name, err)
		}
		return w.Body.Bytes()
	}
	if master := string(fetch("master.m3u8")); strings.Count(master, "#EXT-X-STREAM-INF:") != 2 {
		t.Fatal(master)
	}
	for _, prefix := range []string{"low", "target"} {
		if raw := string(fetch(prefix + ".m3u8")); !strings.Contains(raw, "#EXT-X-ENDLIST") || strings.Count(raw, "#EXTINF:2.000000,") != 5 {
			t.Fatal(raw)
		}
	}
	if reads.Load() != 0 {
		t.Fatal("playlist required source data")
	}
	for _, idx := range []int{3, 4, 0} {
		var first float64
		for _, prefix := range []string{"low", "target"} {
			name := fmt.Sprintf("%s-%d.ts", prefix, idx)
			path := filepath.Join(o.Dir, name)
			if err := os.WriteFile(path, fetch(name), 0600); err != nil {
				t.Fatal(err)
			}
			raw := tool(t, "ffprobe", "-select_streams", "v:0", "-show_entries", "stream=start_time,height", "-of", "csv=p=0", path)
			h, pts, _ := strings.Cut(strings.Split(string(raw), "\n")[0], ",")
			start, err := strconv.ParseFloat(pts, 64)
			if err != nil || math.Abs(start-(1.4+float64(idx*2))) > 0.02 {
				t.Fatalf("%s: wrong timeline %q", name, raw)
			}
			if prefix == "low" {
				first = start
				if h != "480" {
					t.Fatalf("bad low height %s", h)
				}
			} else if start != first || h != "512" {
				t.Fatalf("unaligned target %q", raw)
			}
			tool(t, "ffmpeg", "-xerror", "-i", path, "-f", "null", "-")
		}
		if idx == 3 {
			before := reads.Load()
			fetch("low-4.ts")
			fetch("target-4.ts")
			if reads.Load() != before {
				t.Fatal("adjacent segments started new input")
			}
		}
	}
}
func TestMediaSegmentHeightAndEviction(t *testing.T) {
	e := engine(t)
	o := fixture(t)
	o.MinHeight, o.Height, o.MaxHeight = 500, 720, 720
	o.Adaptive = true
	var used atomic.Int64
	o.Reserve = func(n int64) error { used.Add(n); return nil }
	o.Release = func(n int64) { used.Add(-n) }
	s, err := e.Segments(t.Context(), o)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	w := httptest.NewRecorder()
	if err := s.Serve(w, httptest.NewRequest("GET", "/", nil), "master.m3u8"); err != nil ||
		strings.Contains(w.Body.String(), "low.m3u8") || !strings.Contains(w.Body.String(), "target.m3u8") {
		t.Fatalf("out-of-policy tier: %s (%v)", w.Body, err)
	}
	if err := s.Serve(httptest.NewRecorder(), httptest.NewRequest("GET", "/", nil), "low-0.ts"); err == nil {
		t.Fatal("addressable 480p segment below the floor")
	}
	if err := s.Prepare(t.Context()); err != nil {
		t.Fatal(err)
	}
	if s.Height() != 512 || used.Load() <= 0 {
		t.Fatalf("height %d, reserved %d", s.Height(), used.Load())
	}
	if !s.evict(time.Now().Add(time.Second)) || used.Load() != 0 {
		t.Fatal("eviction retained segment reservation", used.Load())
	}
}

func TestMediaQueueAndCancel(t *testing.T) {
	e := engine(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	entered := make(chan struct{}, 1)
	done := make(chan error, 1)
	o := Options{Video: Input{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case entered <- struct{}{}:
		default:
		}
		<-r.Context().Done()
	})}}
	out := filepath.Join(t.TempDir(), "out.mp4")
	go func() { _, err := e.Convert(ctx, o, out); done <- err }()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("no input request")
	}
	var problem *api.Error
	if _, err := e.Convert(t.Context(), o, out); !errors.As(err, &problem) || problem.Status != 503 {
		t.Fatalf("wrong queue result %v", err)
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("worker was not canceled")
	}
}
func TestMediaRejectExternalReferences(t *testing.T) {
	e := engine(t)
	var calls atomic.Int32
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls.Add(1) }))
	defer remote.Close()
	payload := "#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXTINF:2,\n" + remote.URL + "/leak.ts\n#EXT-X-ENDLIST\n"
	file := filepath.Join(t.TempDir(), "payload.mp4")
	if err := os.WriteFile(file, []byte(payload), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Probe(t.Context(), file); err == nil {
		t.Fatal("accepted remote playlist")
	}
	for _, name := range []string{"master.m3u8", "media.mp4"} {
		in := Input{Name: name, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, payload) })}
		if _, err := e.Convert(t.Context(), Options{Video: in}, file+".out"); err == nil {
			t.Fatal("accepted malicious input")
		}
	}
	if calls.Load() != 0 {
		t.Fatal("external URL reached")
	}
}
