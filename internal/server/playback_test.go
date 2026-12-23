package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"vrcvh/internal/api"
)

func TestRangeFirstFrameThroughLimiter(t *testing.T) {
	gate := make(chan struct{})
	s, token := fixtureServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "video/mp4")
		w.Header().Set("ETag", `"stable"`)
		if r.Header.Get("If-Range") == "" {
			http.ServeContent(w, r, "clip.mp4", time.Time{}, strings.NewReader("startend"))
			return
		}
		w.Header().Set("Content-Range", "bytes 0-7/8")
		w.WriteHeader(206)
		io.WriteString(w, "start")
		w.(http.Flusher).Flush()
		select {
		case <-gate:
			io.WriteString(w, "end")
		case <-r.Context().Done():
		}
	}), temporaryCache, "[bandwidth]\nupload='1MiB/s'")
	res := resolveFixture(t, s, token, "http://media.example.org/clip.mp4")
	path, err := url.Parse(res.PlaybackURL)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(s.Mux)
	defer server.Close()
	defer close(gate)
	server.Client().Timeout = 3 * time.Second
	resp, err := server.Client().Get(server.URL + path.Path)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var prefix [5]byte
	if _, err = io.ReadFull(resp.Body, prefix[:]); err != nil || string(prefix[:]) != "start" {
		t.Fatalf("missing progressive prefix: %v", err)
	}
}

func TestRangeHostedSeek(t *testing.T) {
	s, token := fixtureServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/watch":
			w.Header().Set("Content-Type", "text/html")
			io.WriteString(w, `<!doctype html><html><head><title>Clip</title></head><body><video controls><source src="/clip.mp4" type="video/mp4"></video></body></html>`)
		case "/clip.mp4":
			w.Header().Set("Content-Type", "video/mp4")
			w.Header().Set("ETag", `"clip"`)
			switch r.Header.Get("Range") {
			case "bytes=0-4095":
				w.Header().Set("Content-Range", "bytes 0-4095/8388612")
				w.WriteHeader(206)
				w.Write(make([]byte, 4096))
			case "bytes=8388608-8388611":
				if r.Header.Get("If-Range") != `"clip"` {
					t.Error("missing CDN validator")
				}
				w.Header().Set("Content-Range", "bytes 8388608-8388611/8388612")
				w.WriteHeader(206)
				io.WriteString(w, "tail")
			default:
				t.Errorf("unexpected linear or intermediate download: %q", r.Header.Get("Range"))
				w.WriteHeader(400)
			}
		default:
			http.NotFound(w, r)
		}
	}), temporaryCache)
	res := resolveFixture(t, s, token, "http://media.example.org/watch")
	req := httptest.NewRequest("GET", res.PlaybackURL, nil)
	req.Header.Set("Range", "bytes=-4")
	w := httptest.NewRecorder()
	s.Mux.ServeHTTP(w, req)
	if w.Code != 206 || w.Body.String() != "tail" || w.Header().Get("Content-Range") != "bytes 8388608-8388611/8388612" {
		t.Fatalf("hosted seek: HTTP %d, %d bytes", w.Code, w.Body.Len())
	}
}

func TestJobsPlaylistContinuesAfterDenial(t *testing.T) {
	movie := sampleMovie(t)
	var fetched atomic.Int32
	s, token := fixtureServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/playlist" {
			w.Header().Set("Content-Type", "text/html")
			io.WriteString(w, "<!doctype html><html><head><title>Selections</title></head><body>")
			for _, name := range []string{"first", "first", "blocked", "last"} {
				fmt.Fprintf(w, `<video controls><source src="/%s.mp4" type="video/mp4"></video>`, name)
			}
			io.WriteString(w, "</body></html>")
			return
		}
		if r.URL.Path == "/blocked.mp4" {
			t.Error("requested denied entry")
		}
		fetched.Add(1)
		w.Header().Set("Content-Type", "video/mp4")
		w.Header().Set("ETag", `"stable"`)
		http.ServeContent(w, r, "movie.mp4", time.Time{}, bytes.NewReader(movie))
	}), `[[rules]]
name = "blocked"
action = "deny"
match.exact_url = "http://media.example.org/blocked.mp4"`)
	privateRequest(t, s, token, "POST", "/jobs/pause", nil, 200)
	if err := s.startWorkers(); err != nil {
		t.Fatal(err)
	}
	var entries []addResult
	for _, preview := range []bool{true, false} {
		data := privateRequest(t, s, token, "POST", "/jobs", addRequest{URL: "http://media.example.org/playlist", Playlist: true, Items: "1-4", DryRun: preview}, 200)
		var results api.Page[addResult]
		if err := json.Unmarshal(data, &results); err != nil {
			t.Fatal(err)
		}
		entries = results.Items
		want := "paused"
		if preview {
			want = "eligible"
		}
		if len(entries) != 4 || entries[0].State != want || entries[1].State != "duplicate" || entries[2].State != "failed" || entries[2].Error == "" || entries[3].State != want {
			t.Fatalf("playlist results: %+v", entries)
		}
		queue, err := s.queue.List()
		if err != nil || preview && len(queue) != 0 || !preview && len(queue) != 2 || fetched.Load() != 0 {
			t.Fatalf("unexpected queue or media access: %d, %d, %v", len(queue), fetched.Load(), err)
		}
	}
	privateRequest(t, s, token, "POST", "/jobs/resume", nil, 200)
	if privateReady(t, s, token, entries[0].ID) == privateReady(t, s, token, entries[3].ID) {
		t.Fatal("distinct entries shared a variant")
	}
}

func TestMediaReusePlayingSegmentsForCompletion(t *testing.T) {
	segment, err := exec.CommandContext(t.Context(), "ffmpeg", "-nostdin", "-v", "error", "-f", "lavfi", "-i", "testsrc2=size=854x480:rate=10", "-f", "lavfi", "-i", "sine", "-t", "2", "-c:v", "libx264", "-c:a", "aac", "-f", "mpegts", "pipe:1").Output()
	if err != nil {
		t.Fatal(err)
	}
	var count atomic.Int32
	s, token := fixtureServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/watch.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			io.WriteString(w, "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:2\n#EXTINF:2,\npart.ts\n#EXT-X-ENDLIST\n")
		case "/part.ts":
			count.Add(1)
			w.Write(segment)
		default:
			http.NotFound(w, r)
		}
	}), "[cache]\npolicy='always'")
	res := resolveFixture(t, s, token, "http://media.example.org/watch.m3u8")
	base, _ := url.Parse(res.PlaybackURL)
	manifest := getStream(s, res.PlaybackURL)
	for line := range strings.SplitSeq(manifest.Body.String(), "\n") {
		if line != "" && !strings.HasPrefix(line, "#") {
			next, err := base.Parse(line)
			if err != nil {
				t.Fatal(err)
			}
			w := getStream(s, next.String())
			if !bytes.Equal(w.Body.Bytes(), segment) {
				t.Fatalf("unexpected segment: HTTP %d", w.Code)
			}
			break
		}
	}
	if count.Load() != 1 {
		t.Fatal("player did not receive segment")
	}
	queue, err := s.queue.List()
	if err != nil || len(queue) != 1 {
		t.Fatal("missing auto job", err)
	}
	if err := s.startWorkers(); err != nil {
		t.Fatal(err)
	}
	id := privateReady(t, s, token, queue[0].ID)
	if count.Load() != 1 {
		t.Fatalf("downloaded segment %d times", count.Load())
	}
	v, err := s.library.Get(id)
	if err != nil || v.State != "ready" || v.VideoCodec != "h264" || v.AudioCodec != "aac" {
		t.Fatalf("invalid assembled media: %v %s %s %s", err, v.State, v.VideoCodec, v.AudioCodec)
	}
}
