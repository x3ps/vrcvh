package server

import (
	"bytes"
	"fmt"
	"net/http"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestSharedIndexedSources(t *testing.T) {
	files := fragmentedTracks(t, "12.375")
	for _, tc := range []struct {
		name, tag string
		shared    bool
	}{
		{"strong", `"same"`, true}, {"absent", "", false}, {"revoked", `"same"`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var payload atomic.Int32
			opts := []string{temporaryCache}
			if tc.name == "revoked" {
				opts = append(opts, defaultProfile(t, "secret"))
			}
			s, token := fixtureServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/watch" {
					w.Header().Set("Content-Type", "text/html")
					return
				}
				data := files[r.URL.Path]
				if tc.tag != "" {
					w.Header().Set("ETag", tc.tag)
				}
				if r.Header.Get("Range") == fmt.Sprintf("bytes=0-%d", len(data)-1) {
					payload.Add(1)
				}
				http.ServeContent(w, r, "movie.mp4", time.Time{}, bytes.NewReader(data))
			}), opts...)
			hostedFormats(t, s, splitHigh)
			u := resolvePlayer(t, s, token, watchURL, "unity")
			a := resolvePlayer(t, s, token, watchURL, "avpro")
			x, y := s.pool.sessions[u.SessionID].task, s.pool.sessions[a.SessionID].task
			if x == y {
				t.Fatal("layouts shared")
			}
			for i := range 2 {
				if (x.processing.files[i] == y.processing.files[i]) != tc.shared {
					t.Fatalf("track %d wrong ownership", i)
				}
			}
			seg := lazySegments(t, s, a.PlaybackURL)[0]
			if tc.name == "revoked" {
				if err := os.Remove(s.C.Profiles["media"].Source); err != nil {
					t.Fatal(err)
				}
				if getStream(s, seg).Code != 404 || getStream(s, u.PlaybackURL).Code != 404 {
					t.Fatal("revoked track still readable")
				}
			} else {
				payload.Store(0)
				var wg sync.WaitGroup
				for _, url := range []string{seg, u.PlaybackURL} {
					wg.Go(func() {
						if got := getStream(s, url); got.Code != 200 || got.Body.Len() == 0 {
							t.Errorf("HTTP %d, bytes %d", got.Code, got.Body.Len())
						}
					})
				}
				wg.Wait()
				want := int32(2)
				if !tc.shared {
					want = 4
				}
				if payload.Load() != want {
					t.Fatalf("payload downloads %d want %d", payload.Load(), want)
				}
			}
			privateRequest(t, s, token, "DELETE", "/sessions/"+u.SessionID, nil, 204)
			if tc.name == "strong" && (s.pool.temporary.Load() == 0 || getStream(s, seg).Code != 200 || payload.Load() != 2) {
				t.Fatal("closing first owner invalidated shared media")
			}
			privateRequest(t, s, token, "DELETE", "/sessions/"+a.SessionID, nil, 204)
			entries, err := os.ReadDir(s.workDir())
			if err != nil || len(entries) != 0 || s.pool.temporary.Load() != 0 || len(s.pool.sources.tracks) != 0 {
				t.Fatal("source survived last owner", entries, err)
			}
			noPersistentMedia(t, s)
		})
	}
}
