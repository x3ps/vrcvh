package server

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"vrcvh/internal/api"
	"vrcvh/internal/config"
)

func noPersistentMedia(t *testing.T, s *Server) {
	t.Helper()
	for _, table := range []string{"videos", "variants", "jobs"} {
		var count int
		if err := s.DB.DB.QueryRow("SELECT count(*) FROM " + table).Scan(&count); err != nil || count != 0 {
			t.Fatalf("%s after temporary playback: %d rows, %v", table, count, err)
		}
	}
	if err := filepath.WalkDir(s.C.Storage.Cache, func(path string, entry fs.DirEntry, err error) error {
		if err == nil && !entry.IsDir() {
			return fmt.Errorf("unexpected persistent file %s", path)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

func playbackByte(t *testing.T, s *Server, url string, offset int) {
	t.Helper()
	r := httptest.NewRequest("GET", url, nil)
	r.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", offset, offset))
	w := httptest.NewRecorder()
	s.Mux.ServeHTTP(w, r)
	if w.Code != 206 || w.Body.String() != "x" {
		t.Fatalf("range at %d: HTTP %d, %d bytes", offset, w.Code, w.Body.Len())
	}
}

func TestTemporaryCrashRecovery(t *testing.T) {
	var state struct {
		Config string
		Work   string
		Ticket string
	}
	if os.Args[len(os.Args)-1] == "--crash-during-playback" {
		s, token := fixtureServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "video/mp4")
			w.Header().Set("ETag", `"stable"`)
			if r.Header.Get("Range") == "bytes=0-4095" {
				http.ServeContent(w, r, "movie.mp4", time.Time{}, strings.NewReader(strings.Repeat("x", 8192)))
				return
			}
			// Leave the download open after sending a playable prefix.
			w.Header().Set("Content-Range", "bytes 0-8191/8192")
			w.Header().Set("Content-Length", "8192")
			w.WriteHeader(206)
			io.WriteString(w, "xxxx")
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		}), temporaryCache)
		res := resolveFixture(t, s, token, "http://media.example.org/movie.mp4")
		playbackByte(t, s, res.PlaybackURL, 3)
		state.Config = filepath.Join(filepath.Dir(s.C.Storage.Data), "config.toml")
		state.Work, state.Ticket = s.workDir(), res.PlaybackURL
		if err := json.NewEncoder(os.Stdout).Encode(state); err != nil {
			t.Fatal(err)
		}
		// The parent kills this process without running any cleanup handlers.
		io.Copy(io.Discard, os.Stdin)
		return
	}

	root := t.TempDir()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestTemporaryCrashRecovery$", "--", "--crash-during-playback")
	for _, entry := range os.Environ() {
		if !strings.HasPrefix(entry, "VRCVH_") {
			cmd.Env = append(cmd.Env, entry)
		}
	}
	cmd.Env = append(cmd.Env, "TMPDIR="+root, "TEMP="+root, "TMP="+root)
	cmd.Stderr = os.Stderr
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	decodeErr := json.NewDecoder(out).Decode(&state)
	killErr := cmd.Process.Kill()
	waitErr := cmd.Wait()
	if decodeErr != nil || killErr != nil || waitErr == nil || ctx.Err() != nil {
		t.Fatalf("child readiness: %v; kill: %v; wait: %v; context: %v", decodeErr, killErr, waitErr, ctx.Err())
	}
	var prefix bool
	err = filepath.WalkDir(state.Work, func(path string, entry fs.DirEntry, err error) error {
		if err == nil && entry.Type().IsRegular() {
			data, err := os.ReadFile(path)
			prefix = prefix || strings.HasPrefix(string(data), "xxxx")
			return err
		}
		return err
	})
	if err != nil || !prefix {
		t.Fatalf("missing in-flight bytes after crash: %v", err)
	}
	keep := filepath.Join(state.Work, "unrelated")
	if err := os.WriteFile(keep, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	c, err := config.Load(state.Config)
	if err != nil {
		t.Fatal(err)
	}
	s, err := New(c, fixtureToken)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if entries, err := os.ReadDir(state.Work); err != nil || len(entries) != 1 {
		t.Fatalf("orphaned playback files: %v, %v", entries, err)
	}
	if data, err := os.ReadFile(keep); err != nil || string(data) != "keep" {
		t.Fatalf("foreign file modified during recovery: %v", err)
	}
	if w := getStream(s, state.Ticket); w.Code != 404 {
		t.Fatalf("pre-crash ticket: HTTP %d", w.Code)
	}
	noPersistentMedia(t, s)
}

func TestTemporaryStorageFull(t *testing.T) {
	const data = "abcdefgh"
	s, token := fixtureServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "video/mp4")
		http.ServeContent(w, r, "clip.mp4", time.Time{}, strings.NewReader(data))
	}), `[cache]
max_size = "7B"
min_free_space = "0"
[temporary]
max_size = "8B"`)
	const first = "http://media.example.org/first.mp4"
	const second = "http://media.example.org/second.mp4"
	_, _, err := s.obtain(t.Context(), api.ResolveRequest{URL: first, Player: "unity"}, "cli", true, "public")
	if e, ok := err.(*api.Error); !ok || e.Status != 507 || e.Code != "storage_full" {
		t.Fatalf("oversize prefetch: %v", err)
	}
	// Playback may fall back to temporary storage, but cannot oversubscribe it.
	a := resolveFixture(t, s, token, first)
	play := func(url string) {
		t.Helper()
		if w := getStream(s, url); w.Code != 200 || w.Body.String() != data {
			t.Fatalf("temporary playback: HTTP %d, %d bytes", w.Code, w.Body.Len())
		}
	}
	play(a.PlaybackURL)
	b := resolveFixture(t, s, token, second)
	w := getStream(s, b.PlaybackURL)
	var failure struct{ Error api.Error }
	if w.Code != 507 || json.Unmarshal(w.Body.Bytes(), &failure) != nil || failure.Error.Code != "storage_full" {
		t.Fatalf("temporary limit: HTTP %d, %s", w.Code, w.Body.String())
	}
	if entries, err := os.ReadDir(s.workDir()); err != nil || len(entries) != 1 {
		t.Errorf("failed transfer not cleaned up: %v, %v", entries, err)
	}
	play(a.PlaybackURL)
	r := httptest.NewRequest("DELETE", "/api/v1/sessions/"+a.SessionID, nil)
	r.Header.Set("Authorization", "Bearer "+token)
	w = httptest.NewRecorder()
	s.Mux.ServeHTTP(w, r)
	if w.Code != 204 {
		t.Fatalf("close first session: HTTP %d", w.Code)
	}
	play(resolveFixture(t, s, token, second).PlaybackURL)
	noPersistentMedia(t, s)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if entries, err := os.ReadDir(s.workDir()); err != nil || len(entries) != 0 {
		t.Fatalf("temporary files survived shutdown: %v, %v", entries, err)
	}
}

func TestCacheAutoCompletion(t *testing.T) {
	// A single durable 4 MiB block crosses 85% for one of two adjacent sizes.
	const block = 4 << 20
	const threshold = block * 100 / 85
	data := strings.Repeat("x", threshold+1)
	s, token := fixtureServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		size := threshold
		if r.URL.Path == "/below.mp4" {
			size++
		}
		w.Header().Set("Content-Type", "video/mp4")
		w.Header().Set("ETag", `"stable"`)
		http.ServeContent(w, r, "clip.mp4", time.Time{}, strings.NewReader(data[:size]))
	}), `[cache]
min_free_space = "0"
policy = "auto"
auto_max_duration = "20m"
auto_max_size = "1GiB"
complete_percent = 85`)
	for _, tc := range []struct {
		duration float64
		size     int64
		finish   bool
	}{
		{1, 1, true},
		{1200, 1 << 30, true},
		{1201, 1, false},
		{1, 1<<30 + 1, false},
		{0, 1, false},
		{1, 0, false},
	} {
		tr := &transfer{persistent: true, up: &upstream{}}
		tr.up.Decision.Policy = "auto"
		tr.v.Scope = "public"
		tr.v.Duration, tr.v.Size = tc.duration, tc.size
		if got := s.finishAutomatically(tr); got != tc.finish {
			t.Errorf("duration %g s, size %d: auto completion = %t", tc.duration, tc.size, got)
		}
	}
	for _, scope := range []string{"private", "server:fixture:1"} {
		tr := &transfer{persistent: true, up: &upstream{}}
		tr.up.Decision.Policy = "always"
		tr.v.Scope = scope
		if s.finishAutomatically(tr) {
			t.Errorf("automatic completion allowed for %s", scope)
		}
	}
	// Direct files have unknown duration. Check admission to the actual queue
	// without running its workers, so they cannot race the threshold checks.
	for _, path := range []string{"below", "above"} {
		res := resolveFixture(t, s, token, "http://media.example.org/"+path+".mp4")
		if jobs, err := s.queue.List(); err != nil || len(jobs) != 0 {
			t.Fatalf("premature completion at resolve: %v, %v", jobs, err)
		}
		playbackByte(t, s, res.PlaybackURL, block-1)
		jobs, err := s.queue.List()
		if err != nil {
			t.Fatal(err)
		}
		if path == "below" && len(jobs) != 0 || path == "above" && (len(jobs) != 1 || !jobs[0].Auto) {
			t.Fatalf("%s 85%%: unexpected completion jobs %v", path, jobs)
		}
	}
}
