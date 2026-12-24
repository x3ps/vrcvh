package server

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"vrcvh/internal/api"
)

func TestIssueWaitingForPool(t *testing.T) {
	for _, want := range []error{context.Canceled, context.DeadlineExceeded} {
		t.Run(want.Error(), func(t *testing.T) {
			s, _ := fixtureServer(t, http.NotFoundHandler(), temporaryCache)
			tr := &transfer{ctx: s.pool.ctx, refs: 1}
			tr.v.Scope = "public"
			timeout := 5 * time.Second
			if want == context.DeadlineExceeded {
				timeout = 50 * time.Millisecond
			}
			ctx, cancel := context.WithTimeout(t.Context(), timeout)
			defer cancel()
			started := make(chan struct{})
			done := make(chan struct{})
			var res api.Resolution
			var err error
			s.pool.mu.Lock()
			go func() {
				close(started)
				res, err = s.issue(ctx, tr, playback{})
				close(done)
			}()
			<-started
			if want == context.Canceled {
				cancel()
			}
			<-ctx.Done()
			s.pool.mu.Unlock()
			<-done
			if !errors.Is(err, want) || res != (api.Resolution{}) {
				t.Fatalf("issue returned %+v, %v; want no ticket and %v", res, err, want)
			}
			if len(s.pool.sessions) != 0 || tr.foreground.Load() != 0 || tr.refs != 1 || tr.ctx.Err() != nil {
				t.Fatal("rejected ticket changed transfer ownership")
			}
		})
	}
}

// Stop resolve between selection and ticket registration, using the same
// bounded context as the handler rather than a timer on the HTTP client.
type selectedBarrier struct {
	slog.Handler
	wait func(context.Context)
}

func (b selectedBarrier) Enabled(context.Context, slog.Level) bool { return true }
func (b selectedBarrier) WithAttrs([]slog.Attr) slog.Handler       { return b }
func (b selectedBarrier) Handle(ctx context.Context, r slog.Record) error {
	r.Attrs(func(a slog.Attr) bool {
		if a.Key == "stage" && a.Value.String() == "selected" {
			b.wait(ctx)
			return false
		}
		return true
	})
	return nil
}

func TestIssueAfterSelection(t *testing.T) {
	for _, want := range []error{context.Canceled, context.DeadlineExceeded} {
		t.Run(want.Error(), func(t *testing.T) {
			data := strings.Repeat("x", 8192)
			s, token := fixtureServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "video/mp4")
				w.Header().Set("ETag", `"stable"`)
				http.ServeContent(w, r, "clip.mp4", time.Time{}, strings.NewReader(data))
			}), "[cache]\nmode='persistent'\npolicy='always'\nmin_free_space='0'", "[history]\nenabled=true")
			s.budget.total, s.budget.reserve = 500*time.Millisecond, 100*time.Millisecond
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var selected *transfer
			s.logger = slog.New(selectedBarrier{slog.DiscardHandler, func(at context.Context) {
				s.pool.mu.Lock()
				for _, tr := range s.pool.tasks {
					selected = tr
				}
				s.pool.mu.Unlock()
				if selected == nil || !s.finishAutomatically(selected) || at.Err() != nil {
					t.Error("expected a live selection eligible for automatic completion")
				}
				if want == context.Canceled {
					cancel()
				}
				select {
				case <-at.Done():
				case <-time.After(2 * time.Second):
					t.Error("selection context did not end")
					return
				}
				if at.Err() != want {
					t.Errorf("selection interrupted by %v, want %v", at.Err(), want)
				}
			}})
			r := httptest.NewRequestWithContext(ctx, "POST", "/api/v1/resolve", strings.NewReader(`{"url":"http://media.example.org/clip.mp4","player":"avpro"}`))
			r.Header.Set("Authorization", "Bearer "+token)
			w := httptest.NewRecorder()
			s.Mux.ServeHTTP(w, r)
			if selected == nil {
				t.Fatal("resolve did not reach selection")
			}
			if want == context.Canceled {
				if w.Body.Len() != 0 {
					t.Fatalf("response after disconnect: %s", w.Body)
				}
			} else {
				var body struct {
					Error api.Error `json:"error"`
				}
				if ctx.Err() != nil || w.Code != 504 || json.Unmarshal(w.Body.Bytes(), &body) != nil || body.Error.Code != "preparation_timeout" {
					t.Fatalf("late preparation timeout: HTTP %d, %s", w.Code, w.Body)
				}
			}
			if len(s.pool.sessions) != 0 || len(s.pool.tasks) != 0 || selected.foreground.Load() != 0 || selected.ctx.Err() == nil {
				t.Error("failed resolve retained a ticket or transfer")
			}
			if jobs, err := s.queue.List(); err != nil || len(jobs) != 0 {
				t.Errorf("automatic completion after failed resolve: %d jobs, %v", len(jobs), err)
			}
			var history, resolves int
			if err := s.DB.QueryRow(`SELECT (SELECT count(*) FROM history), resolves FROM stats WHERE id=1`).Scan(&history, &resolves); err != nil || history != 0 || resolves != 0 {
				t.Errorf("failed resolve recorded: history=%d resolves=%d err=%v", history, resolves, err)
			}
		})
	}
}
