package manifest

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"vrcvh/internal/api"
	"vrcvh/internal/resolver"
)

func run(t *testing.T, dir, tool string, args ...string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, tool, args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%s: %v: %s", tool, err, out)
	}
	return string(out)
}

func TestMediaRoundTrip(t *testing.T) {
	for _, tc := range []struct {
		name, protocol, file string
		flags                []string
	}{
		{"transport", "m3u8", "index.m3u8", []string{"-f", "hls", "-hls_time", "1", "-hls_list_size", "0"}},
		{"byte-ranges", "m3u8", "index.m3u8", []string{"-f", "hls", "-hls_time", "1", "-hls_list_size", "0", "-hls_segment_type", "fmp4", "-hls_flags", "single_file"}},
		{"timeline", "dash", "index.mpd", []string{"-f", "dash", "-seg_duration", "1"}},
		{"segment-list", "dash", "index.mpd", []string{"-f", "dash", "-seg_duration", "1", "-use_template", "0", "-use_timeline", "0"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			args := []string{"-loglevel", "error", "-f", "lavfi", "-i", "testsrc2=size=128x72:rate=10", "-f", "lavfi", "-i", "sine=sample_rate=48000", "-t", "4", "-c:v", "libx264", "-threads", "1", "-preset", "ultrafast", "-g", "10", "-c:a", "aac"}
			args = append(args, tc.flags...)
			run(t, dir, "ffmpeg", append(args, tc.file)...)
			var mu sync.Mutex
			hits := map[string]int{}
			files := http.FileServer(http.Dir(dir))
			origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				hits[r.URL.Path+" "+r.Header.Get("Range")]++
				mu.Unlock()
				files.ServeHTTP(w, r)
			}))
			defer origin.Close()
			data, err := os.ReadFile(filepath.Join(dir, tc.file))
			if err != nil {
				t.Fatal(err)
			}
			s, err := New(t.Context(), Options{Dir: t.TempDir(), Client: origin.Client(), Format: resolver.Format{URL: origin.URL + "/" + tc.file, Protocol: tc.protocol, Manifest: data}})
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if err := s.Serve(w, r, strings.TrimPrefix(r.URL.Path, "/")); err != nil {
					api.Fail(w, err)
				}
			}))
			defer proxy.Close()
			if len(hits) != 0 {
				t.Fatal("downloaded media during resolution")
			}
			name := s.Index()
			if tc.protocol == "dash" {
				name = "t0.m3u8"
			}
			body := readLocal(t, s, name)
			if strings.Contains(body, origin.URL) || !strings.Contains(body, "#EXT-X-ENDLIST") {
				t.Fatal(body)
			}
			lines := strings.Split(strings.TrimSpace(body), "\n")
			last := lines[len(lines)-2]
			readLocal(t, s, last)
			readLocal(t, s, last)
			mu.Lock()
			if len(hits) != 1 {
				t.Errorf("far seek touched intermediate media: %v", hits)
			}
			mu.Unlock()
			out := run(t, dir, "ffprobe", "-v", "error", "-show_entries", "stream=codec_name", "-of", "csv=p=0", proxy.URL+"/master.m3u8")
			if !strings.Contains(out, "h264") || !strings.Contains(out, "aac") {
				t.Fatalf("missing track: %s", out)
			}
			run(t, dir, "ffmpeg", "-loglevel", "error", "-xerror", "-ss", "2", "-i", proxy.URL+"/master.m3u8", "-frames:v", "2", "-f", "null", "-")
			mu.Lock()
			defer mu.Unlock()
			for k, n := range hits {
				if n != 1 {
					t.Errorf("%s fetched %d times", k, n)
				}
			}
		})
	}
}

func readLocal(t *testing.T, s *Stream, name string) string {
	t.Helper()
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, "/"+name, nil)
	if err := s.Serve(w, r, name); err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	if w.Code != 200 {
		t.Fatal(fmt.Sprint(w.Code))
	}
	return w.Body.String()
}
