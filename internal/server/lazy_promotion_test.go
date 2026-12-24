package server

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"vrcvh/internal/demand"
)

func TestLazySharedPromotion(t *testing.T) {
	files := fragmentedTracks(t, "12.375")
	for _, malformed := range []bool{false, true} {
		t.Run(fmt.Sprintf("malformed=%t", malformed), func(t *testing.T) {
			video := files["/video"]
			if malformed {
				video = bytes.Clone(video)
				at := bytes.LastIndex(video, []byte("trun"))
				clear(video[at+8 : at+12])
			}
			lastRange := fmt.Sprintf("bytes=%d-", bytes.LastIndex(video, []byte("moof"))-4)
			started, release := make(chan struct{}), make(chan struct{})
			var calls atomic.Int32
			s, token := fixtureServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/watch" {
					w.Header().Set("Content-Type", "text/html")
					return
				}
				data := files[r.URL.Path]
				if r.URL.Path == "/video" {
					data = video
					if strings.HasPrefix(r.Header.Get("Range"), lastRange) && calls.Add(1) == 1 {
						close(started)
						select {
						case <-release:
						case <-r.Context().Done():
							return
						}
					}
				}
				w.Header().Set("ETag", `"stable"`)
				http.ServeContent(w, r, "track.mp4", time.Time{}, bytes.NewReader(data))
			}), temporaryCache, "[transcode]\nmode='never'")
			hostedFormats(t, s, splitHigh)
			a := resolvePlayer(t, s, token, watchURL, "avpro")
			b := resolvePlayer(t, s, token, watchURL, "avpro")
			first, second := s.pool.sessions[a.SessionID], s.pool.sessions[b.SessionID]
			if first == second || first.task != second.task {
				t.Fatal("expected two tickets sharing the same layout")
			}
			segments := lazySegments(t, s, b.PlaybackURL)
			last := len(segments) - 1
			// Start only the first ticket's lookahead, without an aligned
			// payload GET that could warm the final sample table first.
			lazy := first.task.processing.lazy
			ctx, cancel := context.WithCancel(first.ctx)
			defer cancel()
			first.task.readers.Go(func() {
				lazy.PrepareNext(demand.With(ctx, false, true), last-1, false, time.Second)
			})
			select {
			case <-started:
			case <-time.After(5 * time.Second):
				t.Fatal("no preview GET for last moof")
			}
			s.bandwidth.Pause(true)
			defer s.bandwidth.Pause(false)
			close(release)
			done := make(chan *httptest.ResponseRecorder, 1)
			go func() { done <- getStream(s, segments[last]) }()
			var w *httptest.ResponseRecorder
			select {
			case w = <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("mandatory segment waited for background resume")
			}
			if calls.Load() != 1 || !s.bandwidth.Paused() {
				t.Fatal("expected one shared index GET before resume", calls.Load())
			}
			if malformed {
				if w.Code < 400 || !lazy.Failed() || getStream(s, a.PlaybackURL).Code != 404 || getStream(s, b.PlaybackURL).Code != 404 || len(s.pool.tasks) != 0 {
					t.Fatal("invalid shared layout not retired", w.Code, lazy.Failed())
				}
				return
			}
			other := lazySegments(t, s, a.PlaybackURL)
			if w.Code != 200 || !bytes.Contains(w.Body.Bytes(), []byte("mdat")) || !bytes.Equal(w.Body.Bytes(), getStream(s, other[last]).Body.Bytes()) {
				t.Fatal("inconsistent promoted segment", w.Code, w.Body.Len())
			}
		})
	}
}
