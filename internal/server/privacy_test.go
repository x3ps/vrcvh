package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"vrcvh/internal/api"
	"vrcvh/internal/jobs"
)

func privateRequest(t *testing.T, s *Server, token, method, path string, body any, status int) []byte {
	t.Helper()
	var payload bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&payload).Encode(body); err != nil {
			t.Fatal(err)
		}
	}
	r := httptest.NewRequestWithContext(t.Context(), method, "/api/v1"+path, &payload)
	r.Header.Set("Authorization", "Bearer "+token)
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	s.Mux.ServeHTTP(w, r)
	if w.Code != status {
		t.Fatalf("%s %s: got HTTP %d, want %d", method, path, w.Code, status)
	}
	return w.Body.Bytes()
}

func writeProfile(t *testing.T, path, value string) {
	t.Helper()
	cookies := "# Netscape HTTP Cookie File\n.example.org\tTRUE\t/\tFALSE\t0\tSID\t" + value + "\n"
	if err := os.WriteFile(path, []byte(cookies), 0600); err != nil {
		t.Fatal(err)
	}
}

func fileProfile(t *testing.T, name, value string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "cookies.txt")
	writeProfile(t, path, value)
	return fmt.Sprintf(`[profiles.%s]
service = "example.org"
kind = "file"
source = %q`, name, path)
}

func defaultProfile(t *testing.T, value string) string {
	t.Helper()
	return fileProfile(t, "media", value) + "\n[cookies]\ndefault='media'"
}

func TestConcurrentServerProfiles(t *testing.T) {
	movie := sampleMovie(t)
	// Equal-size MP4s and the same validator: only the cookies distinguish the bytes.
	clip := func(marker byte) []byte {
		return append(movie[:len(movie):len(movie)], 0, 0, 0, 9, 'f', 'r', 'e', 'e', marker)
	}
	clips := map[string][]byte{"alice": clip('A'), "bob": clip('B')}
	arrived := make(chan string, 2)
	release := make(chan struct{})
	s, token := fixtureServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := r.Cookie("SID")
		if err != nil || clips[c.Value] == nil {
			w.WriteHeader(403)
			return
		}
		if r.Header.Get("If-Range") != "" {
			select {
			case arrived <- c.Value:
			case <-r.Context().Done():
				return
			}
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
		}
		w.Header().Set("ETag", `"same"`)
		w.Header().Set("Content-Type", "video/mp4")
		http.ServeContent(w, r, "movie.mp4", time.Time{}, bytes.NewReader(clips[c.Value]))
	}), fileProfile(t, "first", "alice"), fileProfile(t, "second", "bob"), `[[rules]]
name = "first-player"
match.player = "avpro"
cookies = "first"
action = "allow"
[[rules]]
name = "second-player"
match.player = "unity"
cookies = "second"
action = "allow"`)
	const raw = "http://media.example.org/movie.mp4"
	a := resolvePlayer(t, s, token, raw, "avpro")
	b := resolvePlayer(t, s, token, raw, "unity")
	read := func(url string) <-chan *httptest.ResponseRecorder {
		done := make(chan *httptest.ResponseRecorder, 1)
		go func() { done <- getStream(s, url) }()
		return done
	}
	alice, bob := read(a.PlaybackURL), read(b.PlaybackURL)
	seen := map[string]bool{}
	deadline := time.After(5 * time.Second)
	for len(seen) < 2 {
		select {
		case name := <-arrived:
			seen[name] = true
		case <-deadline:
			close(release)
			t.Fatal("did not receive concurrent downloads for both profiles")
		}
	}
	close(release)
	for name, response := range map[string]<-chan *httptest.ResponseRecorder{"alice": alice, "bob": bob} {
		if w := <-response; w.Code != 200 || !bytes.Equal(w.Body.Bytes(), clips[name]) {
			t.Errorf("%s received wrong private content: HTTP %d", name, w.Code)
		}
	}
	if items, err := s.library.List(); err != nil || len(items) != 0 {
		t.Fatal("ordinary private playback persisted media", err)
	}
	var queued int
	if err := s.DB.QueryRow(`SELECT count(*) FROM jobs`).Scan(&queued); err != nil || queued != 0 {
		t.Fatal("ordinary private playback queued a download", err)
	}
}

func privateAdd(t *testing.T, s *Server, token, raw string) string {
	t.Helper()
	data := privateRequest(t, s, token, "POST", "/jobs", addRequest{URL: raw, Pin: true}, 200)
	var result api.Page[addResult]
	if err := json.Unmarshal(data, &result); err != nil || len(result.Items) != 1 || result.Items[0].State != "queued" {
		t.Fatal("expected a queued private download", err)
	}
	return result.Items[0].ID
}

func privateReady(t *testing.T, s *Server, token, id string) string {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		var j jobs.Job
		if err := json.Unmarshal(privateRequest(t, s, token, "GET", "/jobs/"+id, nil, 200), &j); err != nil {
			t.Fatal(err)
		}
		if j.State == "ready" && j.VideoID != "" {
			return j.VideoID
		}
		if time.Now().After(deadline) || j.State != "queued" && j.State != "running" {
			t.Fatalf("private job did not finish: %s %s", j.State, j.Error)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestProfileAddOfflineAndCancelDuringDownload(t *testing.T) {
	data := sampleMovie(t)
	var offline atomic.Bool
	started, cancelled := make(chan struct{}), make(chan struct{})
	s, token := fixtureServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if offline.Load() {
			t.Error("offline playback contacted origin")
			w.WriteHeader(503)
			return
		}
		if c, err := r.Cookie("SID"); err != nil || c.Value != "alice" {
			w.WriteHeader(403)
			return
		}
		w.Header().Set("ETag", `"stable"`)
		w.Header().Set("Content-Type", "video/mp4")
		if r.URL.Path == "/slow.mp4" && r.Header.Get("If-Range") != "" {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", len(data)-1, len(data)))
			w.Header().Set("Content-Length", fmt.Sprint(len(data)))
			w.WriteHeader(206)
			w.Write(data[:len(data)/2])
			w.(http.Flusher).Flush()
			close(started)
			select {
			case <-r.Context().Done():
				close(cancelled)
			case <-time.After(5 * time.Second):
				w.Write(data[len(data)/2:])
			}
			return
		}
		http.ServeContent(w, r, "movie.mp4", time.Time{}, bytes.NewReader(data))
	}), defaultProfile(t, "alice"))
	if err := s.startWorkers(); err != nil {
		t.Fatal(err)
	}
	const raw = "http://media.example.org/movie.mp4"
	job := privateAdd(t, s, token, raw)
	id := privateReady(t, s, token, job)
	old := resolveFixture(t, s, token, raw)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	offline.Store(true)
	const rotated = "rotated-fixture-token-0123456789abcdef"
	next, err := New(s.C, rotated)
	if err != nil {
		t.Fatal(err)
	}
	defer next.Close()
	next.newRoute = s.newRoute
	if err := next.startWorkers(); err != nil {
		t.Fatal(err)
	}
	privateRequest(t, next, token, "GET", "/jobs/"+job, nil, 401)
	if w := getStream(next, old.PlaybackURL); w.Code != 404 {
		t.Fatal("pre-rotation ticket accepted", w.Code)
	}
	if got := privateReady(t, next, rotated, job); got != id {
		t.Fatal("job lost its video across rotation")
	}
	play := resolveFixture(t, next, rotated, raw)
	if w := getStream(next, play.PlaybackURL); w.Code != 200 || !bytes.Equal(w.Body.Bytes(), data) {
		t.Fatal("private offline playback failed", w.Code)
	}
	video := "/videos/" + id
	if !bytes.Equal(privateRequest(t, next, rotated, "GET", video+"/export", nil, 200), data) {
		t.Fatal("wrong private export")
	}
	preview := privateRequest(t, next, rotated, "GET", video+"/thumbnail", nil, 200)
	if len(preview) < 12 || string(preview[8:12]) != "WEBP" {
		t.Fatal("expected WebP preview")
	}
	offline.Store(false)
	slow := privateAdd(t, next, rotated, "http://media.example.org/slow.mp4")
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("second private download never started")
	}
	privateRequest(t, next, token, "POST", "/jobs/"+slow+"/cancel", nil, 401)
	before, err := next.library.List()
	if err != nil || len(before) != 2 {
		t.Fatal("expected both ready and partial private media", err)
	}
	privateRequest(t, next, rotated, "POST", "/jobs/"+slow+"/cancel", nil, 200)
	select {
	case <-cancelled:
	case <-time.After(2 * time.Second):
		t.Fatal("cancellation did not stop the active origin request")
	}
	if err := next.Close(); err != nil {
		t.Fatal(err)
	}
	// A profile removed from TOML must retire even pinned and incomplete copies.
	c := fixtureConfig(t, filepath.Dir(s.C.Storage.Data), "")
	clean, err := New(c, rotated)
	if err != nil {
		t.Fatal(err)
	}
	defer clean.Close()
	for _, v := range before {
		if _, err := os.Stat(clean.library.Dir(v.ID)); !os.IsNotExist(err) {
			t.Errorf("private variant directory retained: %v", err)
		}
	}
	var retained int
	if err := clean.DB.QueryRow(`SELECT (SELECT count(*) FROM server_cookie_profiles) + (SELECT count(*) FROM videos) + (SELECT count(*) FROM variants) + (SELECT count(*) FROM ranges)`).Scan(&retained); err != nil || retained != 0 {
		t.Fatalf("private rows survived profile removal: %d (%v)", retained, err)
	}
	if entries, err := os.ReadDir(clean.workDir()); err != nil || len(entries) != 0 {
		t.Fatal("private working files retained", err)
	}
	if j, err := clean.queue.Get(slow); err != nil || j.State != "cancelled" {
		t.Fatalf("cancelled job after restart: %s (%v)", j.State, err)
	}
}
