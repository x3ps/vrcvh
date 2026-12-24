package server

import (
	"bytes"
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
	"vrcvh/internal/api"
	"vrcvh/internal/jobs"
)

func sampleMovie(t *testing.T) []byte {
	t.Helper()
	data, err := exec.CommandContext(t.Context(), "ffmpeg", "-nostdin", "-v", "error", "-f", "lavfi", "-i", "testsrc2=size=854x480:rate=10", "-f", "lavfi", "-i", "sine", "-t", "1", "-c:v", "libx264", "-c:a", "aac", "-movflags", "frag_keyframe+empty_moov", "-f", "mp4", "pipe:1").Output()
	if err != nil {
		t.Fatal(err)
	}
	return data
}
func TestCacheDirectMasterIncompatibleCopy(t *testing.T) {
	segment := func(size string) []byte {
		data, err := exec.CommandContext(t.Context(), "ffmpeg", "-nostdin", "-v", "error", "-f", "lavfi", "-i", "color=size="+size+":rate=5", "-f", "lavfi", "-i", "sine", "-t", "1", "-c:v", "libx264", "-threads", "1", "-c:a", "aac", "-f", "mpegts", "pipe:1").Output()
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	highTS, lowTS := segment("1920x1080"), segment("1280x720")
	var low atomic.Int32
	s, token := fixtureServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		switch r.URL.Path {
		case "/master.m3u8":
			w.Write([]byte("#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=2000000,RESOLUTION=1920x1080\nhigh.m3u8\n#EXT-X-STREAM-INF:BANDWIDTH=800000,RESOLUTION=1280x720\nlow.m3u8\n"))
		case "/low.m3u8", "/high.m3u8":
			name := "high.ts"
			if r.URL.Path == "/low.m3u8" {
				low.Add(1)
				name = "low.ts"
			}
			w.Write([]byte("#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXTINF:1,\n" + name + "\n#EXT-X-ENDLIST\n"))
		case "/low.ts":
			w.Write(lowTS)
		case "/high.ts":
			w.Write(highTS)
		default:
			http.NotFound(w, r)
		}
	}), "[cache]\npolicy='manual'")
	const raw = "http://media.example.org/master.m3u8"
	id, err := s.runJob(t.Context(), jobs.Job{Scope: "public"}, raw, func(int64, int64) {})
	if err != nil {
		t.Fatal(err)
	}
	if v, err := s.library.Get(id); err != nil || v.Height != 1080 || low.Load() != 0 {
		t.Fatal("expected only the high rendition cached", v.Height, err)
	}
	body := privateRequest(t, s, token, "POST", "/resolve", api.ResolveRequest{URL: raw, Player: "avpro", MaxHeight: 720}, 200)
	var res api.Resolution
	if err := json.Unmarshal(body, &res); err != nil || !bytes.Equal(firstHLSResource(t, s, res.PlaybackURL, token), lowTS) {
		t.Fatal("did not play the 720p source", err)
	}
	if rows := s.sessionList(); len(rows) != 1 || rows[0]["height"] != 720 || rows[0]["route"] != "native_hls" || low.Load() != 1 {
		t.Fatalf("compatible online rendition not selected: %+v", rows)
	}
}

func TestCacheOfflinePolicy(t *testing.T) {
	data := sampleMovie(t)
	var requests atomic.Int32
	s, token := fixtureServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Header().Set("ETag", `"stable"`)
		w.Header().Set("Content-Type", "video/mp4")
		http.ServeContent(w, r, "movie.mp4", time.Time{}, bytes.NewReader(data))
	}))
	raw := "http://media.example.org/movie.mp4"
	res := resolveFixture(t, s, token, raw)
	w := getStream(s, res.PlaybackURL)
	if w.Code != 200 || !bytes.Equal(w.Body.Bytes(), data) {
		t.Fatalf("initial play: HTTP %d", w.Code)
	}
	if w = getStream(s, res.PlaybackURL); w.Code != 200 || !bytes.Equal(data, w.Body.Bytes()) {
		t.Fatal("same ticket after publication", w.Code)
	}
	count := requests.Load()
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	next, err := New(s.C, token)
	if err != nil {
		t.Fatal(err)
	}
	defer next.Close()
	next.newRoute = s.newRoute
	again := resolveFixture(t, next, token, raw)
	w = getStream(next, again.PlaybackURL)
	if !bytes.Equal(data, w.Body.Bytes()) || requests.Load() != count {
		t.Fatal("offline copy missed", requests.Load(), count, w.Code)
	}
	if getStream(next, res.PlaybackURL).Code != 404 {
		t.Error("ticket survived restart")
	}
	c := fixtureConfig(t, filepath.Dir(s.C.Storage.Data), `[[rules]]
name = "deny"
action = "deny"
match.host = "media.example.org"`)
	if got := getStream(next, again.PlaybackURL).Code; got != 200 {
		t.Fatalf("disk change affected running server: %d", got)
	}
	if err := next.Close(); err != nil {
		t.Fatal(err)
	}
	denied, err := New(c, token)
	if err != nil {
		t.Fatal(err)
	}
	defer denied.Close()
	denied.newRoute = s.newRoute
	privateRequest(t, denied, token, "POST", "/resolve", api.ResolveRequest{URL: raw, Player: "avpro"}, 403)
	if requests.Load() != count {
		t.Fatal("denied playback contacted origin")
	}
}

func TestProfilePinnedGeneration(t *testing.T) {
	data := sampleMovie(t)
	s, token := fixtureServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if c, err := r.Cookie("SID"); err != nil || c.Value != "private" {
			t.Error("profile request without credentials")
			w.WriteHeader(403)
			return
		}
		w.Header().Set("Content-Type", "video/mp4")
		w.Header().Set("ETag", `"private"`)
		http.ServeContent(w, r, "clip.mp4", time.Time{}, bytes.NewReader(data))
	}), defaultProfile(t, "private"))
	sel, err := s.Credentials.Select("media.example.org", "media")
	if err != nil {
		t.Fatal(err)
	}
	raw := "http://media.example.org/clip.mp4"
	id, err := s.runJob(t.Context(), jobs.Job{Scope: sel.Scope, Pin: true}, raw, func(int64, int64) {})
	if err != nil {
		t.Fatal(err)
	}
	path := s.C.Profiles["media"].Source
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	next, err := New(s.C, token)
	if err != nil {
		t.Fatal(err)
	}
	defer next.Close()
	next.newRoute = s.newRoute
	body := privateRequest(t, next, token, "POST", "/resolve", api.ResolveRequest{URL: raw, Player: "avpro"}, 403)
	if !bytes.Contains(body, []byte("credentials_required")) {
		t.Fatal("missing profile did not require credentials")
	}
	privateRequest(t, next, token, "GET", "/videos/"+id, nil, 404)
	// A temporary read error must not destroy the pinned copy.
	writeProfile(t, path, "private")
	privateRequest(t, next, token, "GET", "/videos/"+id, nil, 200)
	res := resolveFixture(t, next, token, raw)
	if !bytes.Equal(getStream(next, res.PlaybackURL).Body.Bytes(), data) {
		t.Fatal("lost private copy")
	}
	writeProfile(t, path, "changed")
	if getStream(next, res.PlaybackURL).Code != 404 {
		t.Fatal("ticket survived profile replacement")
	}
	privateRequest(t, next, token, "GET", "/videos/"+id+"/export", nil, 404)
	if err = next.Close(); err != nil {
		t.Fatal(err)
	}
	restarted, err := New(s.C, token)
	if err != nil {
		t.Fatal(err)
	}
	defer restarted.Close()
	if _, err = restarted.library.Get(id); err == nil {
		t.Fatal("pinned video retained after profile replacement")
	}
	current, err := restarted.Credentials.Select("media.example.org", "media")
	if err != nil || current.Profile != sel.Profile || current.Generation != sel.Generation+1 {
		t.Fatal("wrong generation after profile replacement", err)
	}
	restarted.newRoute = s.newRoute
	if _, err := restarted.runJob(t.Context(), jobs.Job{Scope: sel.Scope, Pin: true}, raw, func(int64, int64) {}); err == nil {
		t.Fatal("stale job accepted the new profile generation")
	}
}

func TestTemporaryCannotAdd(t *testing.T) {
	s, _ := fixtureServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { t.Error("unexpected origin request") }), temporaryCache)
	_, _, err := s.obtain(t.Context(), api.ResolveRequest{URL: "https://example.org/a.mp4", Player: "unity"}, "cli", true, "public")
	if e, ok := err.(*api.Error); !ok || e.Status != 409 || e.Code != "persistence_disabled" {
		t.Fatal(err)
	}
}
