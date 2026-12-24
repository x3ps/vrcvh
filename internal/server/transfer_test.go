package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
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
func TestDirectPartialLifetime(t *testing.T) {
	data := bytes.Repeat([]byte("xy"), (2<<20)+2)
	for _, tag := range []string{"", `W/"weak"`, `"strong"`} {
		t.Run(tag, func(t *testing.T) {
			s, token := fixtureServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tag != "" {
					w.Header().Set("ETag", tag)
				}
				w.Header().Set("Content-Type", "video/mp4")
				http.ServeContent(w, r, "clip.mp4", time.Time{}, bytes.NewReader(data))
			}), "[cache]\nmode='persistent'\npolicy='partial'\nmax_variants=3\nmin_free_space='0'")
			var previous string
			for i := range 9 {
				res := resolveFixture(t, s, token, "http://media.example.org/clip.mp4")
				tr := s.pool.sessions[res.SessionID].task
				if i >= 4 {
					if w := ticketRange(s, res.PlaybackURL, "GET", "bytes=-2"); w.Code != 206 || w.Body.String() != "xy" {
						t.Fatal(w.Code, w.Body.String())
					}
				}
				switch i {
				case 8:
					if err := s.stopWorkers(); err != nil {
						t.Fatal(err)
					}
				case 7:
					s.expire(time.Now().Add(3 * time.Minute))
				default:
					privateRequest(t, s, token, "DELETE", "/sessions/"+res.SessionID, nil, 204)
				}
				vs, err := s.library.List()
				if err != nil {
					t.Fatal(err)
				}
				if tag == `"strong"` {
					if len(vs) != 1 || previous != "" && previous != tr.v.ID {
						t.Fatal("lost resumable variant", vs)
					}
					previous = tr.v.ID
				} else if _, err := os.Stat(tr.dir); !os.IsNotExist(err) || len(vs) != 0 {
					t.Fatal("orphaned partial", vs, err)
				}
			}
		})
	}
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
func TestTransferCancelSharedIndex(t *testing.T) {
	files := splitMovie(t)
	for _, mode := range []string{"first", "second", "both", "shutdown"} {
		t.Run(mode, func(t *testing.T) {
			ctx, stop := context.WithTimeout(t.Context(), 5*time.Second)
			defer stop()
			blocked, resume, aborted := make(chan struct{}), make(chan struct{}), make(chan struct{})
			var first sync.Once
			var indexRange string
			var requests atomic.Int32
			s, token := fixtureServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/watch" {
					w.Header().Set("Content-Type", "text/html")
					return
				}
				w.Header().Set("ETag", `"stable"`)
				// The probes have no validator. Hold the first validated index
				// range, not subsequent reads of other boxes or media payload.
				if r.URL.Path == "/video" && r.Header.Get("If-Range") == `"stable"` {
					span := r.Header.Get("Range")
					first.Do(func() { indexRange = span })
					if span == indexRange && requests.Add(1) == 1 {
						close(blocked)
						select {
						case <-resume:
						case <-r.Context().Done():
							close(aborted)
							return
						case <-ctx.Done():
							return
						}
					}
				}
				http.ServeContent(w, r, "track.mp4", time.Time{}, bytes.NewReader(files[r.URL.Path]))
			}), temporaryCache, "[download]\nconnections_per_video=2")
			hostedFormats(t, s, splitHigh)

			type result struct {
				w   *httptest.ResponseRecorder
				err error
			}
			start := func() (context.CancelFunc, <-chan result) {
				viewer, cancel := context.WithCancel(ctx)
				done := make(chan result, 1)
				body := strings.NewReader(`{"url":"` + watchURL + `","player":"unity"}`)
				r := httptest.NewRequestWithContext(viewer, "POST", "/api/v1/resolve", body)
				r.Header.Set("Content-Type", "application/json")
				go func() {
					w := httptest.NewRecorder()
					done <- result{w, s.resolve(w, r)}
				}()
				return cancel, done
			}
			wait := func(done <-chan result) result {
				t.Helper()
				select {
				case got := <-done:
					return got
				case <-ctx.Done():
					t.Fatal("resolve did not finish")
					return result{}
				}
			}
			cancelA, a := start()
			defer cancelA()
			select {
			case <-blocked:
			case got := <-a:
				t.Fatal("resolve finished before index", got.err)
			case <-ctx.Done():
				t.Fatal("no index request")
			}
			cancelB, b := start()
			defer cancelB()
			var tr *transfer
			tick := time.NewTicker(time.Millisecond)
			defer tick.Stop()
			for tr == nil {
				s.pool.mu.Lock()
				for _, task := range s.pool.tasks {
					if task.refs == 2 {
						tr = task
					}
				}
				s.pool.mu.Unlock()
				if tr == nil {
					select {
					case <-tick.C:
					case <-ctx.Done():
						t.Fatal("second viewer did not join the blocked index")
					}
				}
			}
			switch mode {
			case "both", "shutdown":
				if mode == "both" {
					cancelA()
					cancelB()
				} else if err := s.Close(); err != nil {
					t.Fatal(err)
				}
				for _, got := range []result{wait(a), wait(b)} {
					if got.err == nil || got.w.Body.Len() != 0 || mode == "both" && !errors.Is(got.err, context.Canceled) {
						t.Fatalf("unexpected resolve after %s: %v, %d bytes", mode, got.err, got.w.Body.Len())
					}
				}
				select {
				case <-aborted:
				case <-ctx.Done():
					t.Fatal("origin still serving index without owners")
				}
			default:
				cancel, departing, remaining := cancelA, a, b
				if mode == "second" {
					cancel, departing, remaining = cancelB, b, a
				}
				cancel()
				if got := wait(departing); !errors.Is(got.err, context.Canceled) || got.w.Body.Len() != 0 {
					t.Fatalf("canceled viewer: %v, %d bytes", got.err, got.w.Body.Len())
				}
				s.pool.mu.Lock()
				refs, sessions := tr.refs, len(s.pool.sessions)
				s.pool.mu.Unlock()
				if refs != 1 || sessions != 0 || tr.ctx.Err() != nil {
					t.Fatalf("blocked index: refs=%d sessions=%d err=%v", refs, sessions, tr.ctx.Err())
				}
				close(resume)
				got := wait(remaining)
				if got.err != nil || got.w.Code != 200 {
					t.Fatal("surviving resolve", got.w.Code, got.err)
				}
				var ticket api.Resolution
				if err := json.Unmarshal(got.w.Body.Bytes(), &ticket); err != nil {
					t.Fatal(err)
				}
				if w := getStream(s, ticket.PlaybackURL); w.Code != 200 || w.Body.Len() < 8 || string(w.Body.Bytes()[4:8]) != "ftyp" {
					t.Fatal("surviving ticket did not serve MP4", w.Code, w.Body.Len())
				}
				privateRequest(t, s, token, "DELETE", "/sessions/"+ticket.SessionID, nil, 204)
			}
			if n := requests.Load(); n != 1 {
				t.Fatalf("index %s fetched %d times", indexRange, n)
			}
			s.pool.mu.Lock()
			tasks, sessions := len(s.pool.tasks), len(s.pool.sessions)
			s.pool.mu.Unlock()
			s.pool.sources.mu.Lock()
			tracks := len(s.pool.sources.tracks)
			s.pool.sources.mu.Unlock()
			entries, err := os.ReadDir(s.workDir())
			if err != nil || len(entries) != 0 || tasks != 0 || sessions != 0 || tracks != 0 || s.pool.temporary.Load() != 0 {
				t.Fatalf("after cleanup: tasks=%d sessions=%d tracks=%d reserved=%d work=%v err=%v", tasks, sessions, tracks, s.pool.temporary.Load(), entries, err)
			}
			if mode != "shutdown" {
				flow := tr.up.flow()
				for range 2 {
					release, err := s.bandwidth.Acquire(ctx, flow)
					if err != nil {
						t.Fatal("connection permit not returned", err)
					}
					defer release()
				}
			}
		})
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
