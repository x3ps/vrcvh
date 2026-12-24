package server

import (
	"bytes"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"vrcvh/internal/api"
	"vrcvh/internal/resolver"
)

func TestKnownPageColdStart(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX extractor fixture")
	}
	var pages, probes atomic.Int32
	var refuse atomic.Bool
	s, token := fixtureServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/low" {
			pages.Add(1)
			w.Header().Set("Content-Type", "text/html")
			return
		}
		probes.Add(1)
		if refuse.Load() {
			w.WriteHeader(403)
			return
		}
		w.Header().Set("ETag", `"stable"`)
		http.ServeContent(w, r, "clip.mp4", time.Time{}, strings.NewReader("clip"))
	}), temporaryCache)
	dir := t.TempDir()
	tools := s.C.Tools
	tools.YtDlp = filepath.Join(dir, "extract")
	script := `#!/bin/sh
printf x >> "$0.count"
cat <<'EOF'
{"id":"0123456789A","extractor":"youtube","duration":1,"formats":[` + combinedLow + `]}
EOF
`
	if err := os.WriteFile(tools.YtDlp, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	s.resolver = resolver.New(tools, s.workDir())
	count := func() int {
		b, err := os.ReadFile(tools.YtDlp + ".count")
		if err != nil {
			t.Fatal(err)
		}
		return len(b)
	}
	const raw = "http://www.youtube.com/watch?v=0123456789A"
	a := resolvePlayer(t, s, token, raw, "unity")
	b := resolvePlayer(t, s, token, raw, "avpro")
	if a.SessionID == b.SessionID || pages.Load() != 0 || count() != 1 || probes.Load() != 2 {
		t.Fatal("wrong cold start calls", pages.Load(), count(), probes.Load())
	}
	t.Logf("two players: HTML=%d extractor=%d validated tracks=%d", pages.Load(), count(), probes.Load())
	refuse.Store(true)
	privateRequest(t, s, token, "POST", "/resolve", api.ResolveRequest{URL: raw, Player: "unity"}, 502)
	refuse.Store(false)
	resolvePlayer(t, s, token, raw, "avpro")
	if count() != 2 {
		t.Fatal("refused CDN URL remained cached", count())
	}
	for _, url := range []string{raw + "&v=1234567890A", "http://youtube.com.example.org/watch?v=0123456789A", watchURL} {
		resolvePlayer(t, s, token, url, "unity")
	}
	if pages.Load() != 3 {
		t.Fatal("unknown URL bypassed direct probing", pages.Load())
	}
}

func TestResolveOfflineDiagnostics(t *testing.T) {
	movie := sampleMovie(t)
	s, token := fixtureServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/watch" {
			w.Header().Set("Content-Type", "text/html")
			return
		}
		http.ServeContent(w, r, "movie.mp4", time.Time{}, bytes.NewReader(movie))
	}), `[quality]
default='prefer'
[quality.profiles.prefer]
min_height=360
target_height=1080
max_height=1080
max_fps=60
max_bitrate='unlimited'
video_codecs=['h264']
audio_codecs=['aac']
cached_higher='accept'
cached_lower='download'`)
	id := cacheLow(t, s)
	tools := s.C.Tools
	tools.YtDlp = filepath.Join(t.TempDir(), "private-title")
	if err := os.WriteFile(tools.YtDlp, []byte("#!/bin/sh\necho 'origin-secret private-title' >&2\nexit 1\n"), 0700); err != nil {
		t.Fatal(err)
	}
	s.resolver = resolver.New(tools, s.workDir())
	log := capturePlayback(s)
	res := resolvePlayer(t, s, token, watchURL, "unity")
	if ss := s.pool.sessions[res.SessionID]; ss.task.v.ID != id || ss.reason != "source_unavailable" {
		t.Fatal("wrong offline result")
	}
	checkPlayback(t, log, token, playbackEvent{Stage: "extractor", Result: "unavailable"}, playbackEvent{Stage: "offline_fallback", Result: "ok"}, playbackEvent{Stage: "selected", Result: "ok", Route: "cache", Height: 480}, playbackEvent{Stage: "resolve", Result: "ok"})
}
func TestPinnedCopyOutlivesSlowNetworkReserve(t *testing.T) {
	movie := sampleMovie(t)
	var reserve atomic.Int32
	s, token := fixtureServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/watch":
			w.Header().Set("Content-Type", "text/html")
		case "/low":
			http.ServeContent(w, r, "low.mp4", time.Time{}, bytes.NewReader(movie))
		case "/high":
			reserve.Add(1)
			<-r.Context().Done()
		default:
			w.WriteHeader(200)
		}
	}), "[cache]\npolicy='manual'")
	id := cacheLow(t, s)
	hostedFormats(t, s, splitHigh+","+strings.Replace(combinedHigh, "1080", "720", 1))
	s.budget.total, s.budget.reserve = 600*time.Millisecond, 300*time.Millisecond
	log := capturePlayback(s)
	res := resolvePlayer(t, s, token, watchURL, "unity")
	if reserve.Load() != 1 || s.pool.sessions[res.SessionID].task.v.ID != id {
		t.Fatal("lost pinned file to network retry", reserve.Load())
	}
	checkPlayback(t, log, token, playbackEvent{Stage: "fallback", Result: "reserve_timeout"}, playbackEvent{Stage: "local_fallback", Result: "ok", Route: "cache", Height: 480}, playbackEvent{Stage: "selected", Result: "ok", Route: "cache", Height: 480}, playbackEvent{Stage: "resolve", Result: "ok"})
}
