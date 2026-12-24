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
)

func windowPolicy(t *testing.T, files map[string][]byte) {
	video := files["/video"]
	// Stop the ordinary block producer at the first GOP. Only an independent
	// preview can then fetch the second mdat, not just its moof metadata.
	parts := burstExtents(t, video)
	cutoff := parts[0][1]
	preview := fmt.Sprintf("bytes=%d-%d", parts[1][0], parts[1][1]-1)
	block := fmt.Sprintf("bytes=0-%d", len(video)-1)
	for _, policy := range []string{"partial", "always", "auto"} {
		t.Run(policy, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			config := "[cache]\nmode='persistent'\nmin_free_space='0'\ncomplete_percent=85\npolicy='" + policy + "'"
			if policy == "always" {
				config += "\nauto_max_size='1B'"
			}
			var metrics burstMetrics
			var blocks, previews atomic.Int32
			s, token := fixtureServer(t, metrics.wrap(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/watch" {
					w.Header().Set("Content-Type", "text/html")
					return
				}
				w.Header().Set("ETag", `"stable"`)
				if policy == "partial" && r.URL.Path == "/video" && r.Method == http.MethodGet {
					switch r.Header.Get("Range") {
					case block:
						blocks.Add(1)
						w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", len(video)-1, len(video)))
						w.Header().Set("Content-Length", fmt.Sprint(len(video)))
						w.WriteHeader(http.StatusPartialContent)
						w.Write(video[:cutoff])
						w.(http.Flusher).Flush()
						select {
						case <-r.Context().Done():
						case <-ctx.Done():
						}
						return
					case preview:
						previews.Add(1)
					}
				}
				http.ServeContent(w, r, "track.mp4", time.Time{}, bytes.NewReader(files[r.URL.Path]))
			}), burstConfig, config)
			hostedDuration(t, s, splitHigh, "12.375")
			res := resolvePlayer(t, s, token, watchURL, "avpro")
			checkLazyRoute(t, s, res, "lazy_hls")
			task := s.pool.sessions[res.SessionID].task
			closeTicket := func() {
				privateRequest(t, s, token, "DELETE", "/sessions/"+res.SessionID, nil, 204)
				metrics.finish(t, ctx)
			}
			if policy != "partial" {
				// These policies must assemble even without a single media GET.
				jobs, err := s.queue.List()
				if err != nil || len(jobs) != 1 || !jobs[0].Auto {
					t.Fatal("missing automatic completion at resolve", jobs, err)
				}
				if err := s.startWorkers(); err != nil {
					t.Fatal(err)
				}
				if id := privateReady(t, s, token, jobs[0].ID); id != task.v.ID {
					t.Fatal("assembled a different variant", id)
				}
				closeTicket()
				checkBurstReleased(t, s)
				if v, err := s.library.Get(task.v.ID); err != nil || v.State != "ready" || v.Bytes == 0 {
					t.Fatal("completed copy not retained", v.State, v.Bytes, err)
				}
				return
			}

			returned := make(chan struct{}, 1)
			player := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				s.Mux.ServeHTTP(w, r)
				returned <- struct{}{}
			}))
			defer player.Close()
			fetch := func(method, url string) []byte {
				t.Helper()
				result := burstFetch(ctx, player.Client(), url, method, "")
				if result.err != nil || result.code != 200 || (method == "HEAD") != (len(result.body) == 0) {
					t.Fatal(method, result.code, len(result.body), result.err)
				}
				<-returned
				task.readers.Wait()
				jobs, err := s.queue.List()
				if err != nil || len(jobs) != 0 {
					t.Fatal("unexpected completion", jobs, err)
				}
				if v, err := s.library.Get(task.v.ID); err != nil || v.State != "partial" || v.Bytes != 0 {
					t.Fatal("unexpected publication", v.State, v.Bytes, err)
				}
				return result.body
			}
			playlist := burstURL(s, player, res.PlaybackURL)
			if !bytes.Contains(fetch("GET", playlist), []byte("\n0.m4s\n")) {
				t.Fatal("missing first segment")
			}
			segment := strings.TrimSuffix(playlist, "master.m3u8") + "0.m4s"
			fetch("HEAD", segment)
			if blocks.Load() != 0 || previews.Load() != 0 {
				t.Fatal("playlist or HEAD downloaded video payload")
			}
			fetch("GET", segment)
			if blocks.Load() != 1 || previews.Load() != 1 {
				t.Fatal("expected first GOP and second payload preview", blocks.Load(), previews.Load())
			}
			done, total := task.processing.files[0].Progress()
			audioDone, audioTotal := task.processing.files[1].Progress()
			if done != 0 || (done+audioDone)*100 >= (total+audioTotal)*85 {
				t.Fatal("preview counted as durable media or reached completion threshold", done, total, audioDone, audioTotal)
			}
			closeTicket()
			checkBurstClosed(t, s)
			if variants, err := s.library.List(); err != nil || len(variants) != 0 {
				t.Fatal("partial output survived ticket", variants, err)
			}
		})
	}
}
