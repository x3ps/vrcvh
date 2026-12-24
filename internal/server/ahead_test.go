package server

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

type timedRecorder struct {
	*httptest.ResponseRecorder
	first time.Time
}

func (w *timedRecorder) Write(b []byte) (int, error) {
	if w.first.IsZero() {
		w.first = time.Now()
	}
	return w.ResponseRecorder.Write(b)
}

func TestLazyAheadTraffic(t *testing.T) {
	files := fragmentedTracks(t, "12.375")
	v := files["/video"]
	at := bytes.Index(v, []byte("moof")) + 4
	cutoff := at + bytes.Index(v[at:], []byte("moof")) - 4
	var reference []byte
	for _, window := range []string{"1ms", "20s"} {
		var calls atomic.Int32
		var first atomic.Bool
		first.Store(true)
		s, token := fixtureServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/watch" {
				w.Header().Set("Content-Type", "text/html")
				return
			}
			b := files[r.URL.Path]
			w.Header().Set("ETag", `"same"`)
			if r.URL.Path == "/video" {
				calls.Add(1)
				if r.Header.Get("Range") == fmt.Sprintf("bytes=0-%d", len(v)-1) && first.Swap(false) {
					// The first GET consumes the first GOP, but not the next one. Its
					// producer must release the socket when that reader leaves.
					w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", len(v)-1, len(v)))
					w.Header().Set("Content-Length", fmt.Sprint(len(v)))
					w.WriteHeader(206)
					w.Write(v[:cutoff])
					w.(http.Flusher).Flush()
					<-r.Context().Done()
					return
				}
				select {
				case <-r.Context().Done():
					return
				case <-time.After(12 * time.Millisecond):
				}
			}
			http.ServeContent(w, r, "movie.mp4", time.Time{}, bytes.NewReader(b))
		}), temporaryCache, "[playback]\nahead='"+window+"'")
		hostedFormats(t, s, splitHigh)
		res := resolvePlayer(t, s, token, watchURL, "avpro")
		task := s.pool.sessions[res.SessionID].task
		before := calls.Load()
		seg := lazySegments(t, s, res.PlaybackURL)
		if w := ticketRange(s, seg[0], "HEAD", ""); w.Code != 200 {
			t.Fatal(w.Code)
		}
		task.readers.Wait()
		if calls.Load() != before {
			t.Fatal("playlist or HEAD started preloading")
		}
		get := func(url string) (*timedRecorder, time.Duration) {
			w := &timedRecorder{ResponseRecorder: httptest.NewRecorder()}
			r := httptest.NewRequest("GET", url, nil)
			start := time.Now()
			s.Mux.ServeHTTP(w, r)
			return w, w.first.Sub(start)
		}
		w, firstDuration := get(seg[0])
		if w.Code != 200 || w.Body.Len() == 0 || calls.Load() != before+1 {
			t.Fatal("unexpected first segment traffic", w.Code, calls.Load()-before)
		}
		task.readers.Wait()
		warm := calls.Load()
		w, secondDuration := get(seg[1])
		additional := calls.Load() - warm
		if w.Code != 200 || w.Body.Len() == 0 {
			t.Fatal("second segment unavailable", w.Code)
		}
		if window == "1ms" {
			reference = w.Body.Bytes()
			if additional == 0 {
				t.Fatal("cold segment unexpectedly cached")
			}
		} else if !bytes.Equal(reference, w.Body.Bytes()) || additional != 0 {
			t.Fatal("warmed segment changed or fetched again", additional)
		}
		t.Logf("first=%s next=%s preload requests=%d next requests=%d", firstDuration, secondDuration, warm-before-1, additional)
		privateRequest(t, s, token, "DELETE", "/sessions/"+res.SessionID, nil, 204)
		if s.pool.temporary.Load() != 0 || len(s.pool.tasks) != 0 {
			t.Fatal("speculative data survived ticket")
		}
		noPersistentMedia(t, s)
	}
}
