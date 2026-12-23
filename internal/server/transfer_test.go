package server

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"vrcvh/internal/api"
)

func resolveFixture(t *testing.T, s *Server, token, raw string) api.Resolution {
	t.Helper()
	return resolvePlayer(t, s, token, raw, "avpro")
}

func resolvePlayer(t *testing.T, s *Server, token, raw, player string) api.Resolution {
	t.Helper()
	data := privateRequest(t, s, token, "POST", "/resolve", api.ResolveRequest{URL: raw, Player: player}, 200)
	var result api.Resolution
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&result); err != nil {
		t.Fatal(err)
	}
	if result.SessionID == "" || result.ExpiresAt.IsZero() || !strings.HasPrefix(result.PlaybackURL, s.C.Server.PublicURL+"/stream/") ||
		bytes.Contains(data, []byte(token)) || bytes.Contains(data, []byte(raw)) {
		t.Fatal("invalid or sensitive resolution")
	}
	return result
}
func getStream(s *Server, url string) *httptest.ResponseRecorder {
	r := httptest.NewRequest("GET", url, nil)
	w := httptest.NewRecorder()
	s.Mux.ServeHTTP(w, r)
	return w
}
func TestTemporarySharedTickets(t *testing.T) {
	data := bytes.Repeat([]byte("012345"), 8000)
	var requests atomic.Int32
	s, token := fixtureServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("ETag", `"same"`)
		w.Header().Set("Content-Type", "video/mp4")
		if r.Header.Get("Range") == "bytes=0-47999" {
			requests.Add(1)
		}
		http.ServeContent(w, r, "clip.mp4", time.Time{}, bytes.NewReader(data))
	}), temporaryCache)
	const raw = "http://media.example.org/clip.mp4"
	a, b := resolveFixture(t, s, token, raw), resolveFixture(t, s, token, raw)
	if a.PlaybackURL == b.PlaybackURL || a.SessionID == b.SessionID {
		t.Fatal("ticket reuse")
	}
	if len(s.pool.tasks) != 1 {
		t.Fatal("not sharing upstream")
	}
	var sessions api.Page[struct {
		ID  string `json:"id"`
		Own *bool  `json:"own"`
	}]
	body := privateRequest(t, s, token, "GET", "/sessions", nil, 200)
	if err := json.Unmarshal(body, &sessions); err != nil || len(sessions.Items) != 2 {
		t.Fatal("expected both playback sessions", err)
	}
	for _, item := range sessions.Items {
		if item.Own != nil || item.ID != a.SessionID && item.ID != b.SessionID {
			t.Fatal("unexpected session metadata")
		}
	}
	for _, ticket := range []api.Resolution{a, b} {
		w := getStream(s, ticket.PlaybackURL)
		if w.Code != 200 || !bytes.Equal(data, w.Body.Bytes()) {
			t.Fatal("wrong stream", w.Code, w.Body.Len())
		}
	}
	if requests.Load() != 1 {
		t.Fatalf("origin requests: %d", requests.Load())
	}
	forged := strings.Replace(a.PlaybackURL, a.SessionID+".", b.SessionID+".", 1)
	if got := getStream(s, forged); got.Code != 404 {
		t.Error("tampered ticket accepted")
	}
	privateRequest(t, s, token, "DELETE", "/sessions/"+a.SessionID, nil, 204)
	if getStream(s, a.PlaybackURL).Code != 404 || getStream(s, b.PlaybackURL).Code != 200 {
		t.Error("wrong ticket revoked")
	}
	entries, err := os.ReadDir(s.workDir())
	if err != nil || len(entries) != 1 {
		t.Fatal("missing active work directory", err)
	}
	s.expire(time.Now().Add(121 * time.Second))
	if getStream(s, b.PlaybackURL).Code != 404 {
		t.Fatal("expired ticket accepted")
	}
	entries, err = os.ReadDir(s.workDir())
	if err != nil || len(entries) != 0 {
		t.Fatal("idle files retained")
	}
	if videos, err := s.library.List(); err != nil || len(videos) > 0 {
		t.Fatal("temporary media entered library", err)
	}
}
func TestProfileStreamRevoked(t *testing.T) {
	s, token := fixtureServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := r.Cookie("SID")
		if err != nil {
			w.WriteHeader(403)
			return
		}
		w.Header().Set("Content-Type", "video/mp4")
		http.ServeContent(w, r, "clip.mp4", time.Time{}, strings.NewReader(c.Value))
	}), defaultProfile(t, "privatebytes"))
	res := resolvePlayer(t, s, token, "http://media.example.org/clip.mp4", "web")
	if w := getStream(s, res.PlaybackURL); w.Body.String() != "privatebytes" {
		t.Fatal("missing profile data", w.Code)
	}
	if err := os.Remove(s.C.Profiles["media"].Source); err != nil {
		t.Fatal(err)
	}
	if getStream(s, res.PlaybackURL).Code != 404 {
		t.Fatal("ticket not revoked")
	}
	s.expire(time.Now().Add(121 * time.Second))
	entries, err := os.ReadDir(s.workDir())
	if err != nil || len(entries) != 0 {
		t.Fatal("private data retained")
	}
}
