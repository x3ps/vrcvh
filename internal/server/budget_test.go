package server

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"vrcvh/internal/api"
)

type playbackEvent struct {
	Op                   uint64
	Stage, Result, Route string
	Height               int
}

func capturePlayback(s *Server) *bytes.Buffer {
	log := new(bytes.Buffer)
	s.logger = slog.New(slog.NewJSONHandler(log, &slog.HandlerOptions{Level: slog.LevelDebug}))
	return log
}

// Require ordered stages of the same operation, not a timeout string from
// first_error, a concurrent probe, or an earlier request.
func checkPlayback(t *testing.T, log *bytes.Buffer, token string, want ...playbackEvent) {
	t.Helper()
	for _, secret := range []string{token, "media.example.org", "/video", "/watch", "/high", "/low", "origin-secret", "private-title", "Authorization", "Bearer ", "http://", "/stream/"} {
		if strings.Contains(log.String(), secret) {
			t.Fatal("private data in diagnostics")
		}
	}
	var op uint64
	var selected, resolved int
	for line := range bytes.Lines(log.Bytes()) {
		var got playbackEvent
		if err := json.Unmarshal(line, &got); err != nil {
			t.Fatal(err)
		}
		if got.Stage == "" {
			continue
		}
		if op == 0 {
			op = got.Op
		}
		if op == 0 || got.Op != op {
			t.Fatal("wrong operation", got)
		}
		if got.Stage == "selected" {
			selected++
		}
		if got.Stage == "resolve" {
			resolved++
		}
		if len(want) > 0 && got.Stage == want[0].Stage && got.Result == want[0].Result && (want[0].Route == "" || got.Route == want[0].Route && got.Height == want[0].Height) {
			want = want[1:]
		}
	}
	if len(want) != 0 || resolved != 1 || selected > 1 {
		t.Fatalf("missing stages %+v or duplicate outcome: %s", want, log.String())
	}
}

func TestPrimaryTimeoutReturnsPinnedCopy(t *testing.T) {
	movie := sampleMovie(t)
	s, token := fixtureServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/watch":
			w.Header().Set("Content-Type", "text/html")
		case "/low":
			http.ServeContent(w, r, "movie.mp4", time.Time{}, bytes.NewReader(movie))
		default:
			<-r.Context().Done()
		}
	}), "[cache]\npolicy='manual'")
	id := cacheLow(t, s)
	s.budget.total, s.budget.reserve = 450*time.Millisecond, 150*time.Millisecond
	hostedFormats(t, s, splitHigh+","+combinedLow)
	res := resolvePlayer(t, s, token, watchURL, "unity")
	if ss := s.pool.sessions[res.SessionID]; ss.task.v.ID != id || ss.reason != "preparation_timeout" {
		t.Fatal("primary timeout lost the pinned ready file")
	}
}

func TestResolveBudgets(t *testing.T) {
	for _, tc := range []struct {
		name, stall, want string
		status            int
	}{
		{"slow page", "page", "primary_timeout", 504},
		{"slow index fast reserve", "index", "index_timeout", 200},
		{"slow probe fast reserve", "video", "primary_timeout", 200},
		{"immediate failure slow reserve", "reserve", "request_timeout", 504},
		{"slow primary and reserve", "both", "request_timeout", 504},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, token := fixtureServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/watch":
					if tc.stall == "page" {
						<-r.Context().Done()
						return
					}
					w.Header().Set("Content-Type", "text/html")
					return
				case "/video":
					if tc.stall == "reserve" {
						w.WriteHeader(500)
						return
					}
					if tc.stall == "video" || tc.stall == "both" {
						w.Header().Set("Content-Range", "bytes 0-4095/99999")
						w.WriteHeader(206)
						w.(http.Flusher).Flush()
						<-r.Context().Done()
						return
					}
				case "/low":
					if tc.stall == "reserve" || tc.stall == "both" {
						<-r.Context().Done()
						return
					}
				}
				if tc.stall == "index" && r.URL.Path != "/low" && r.Header.Get("Range") != "bytes=0-4095" {
					<-r.Context().Done()
					return
				}
				http.ServeContent(w, r, "movie.mp4", time.Time{}, bytes.NewReader(make([]byte, 128<<10)))
			}), temporaryCache)
			s.budget.total, s.budget.reserve, s.budget.index = 450*time.Millisecond, 150*time.Millisecond, 90*time.Millisecond
			log := capturePlayback(s)
			hostedFormats(t, s, splitHigh+","+combinedLow)
			privateRequest(t, s, token, "POST", "/resolve", api.ResolveRequest{URL: watchURL, Player: "unity"}, tc.status)
			stage := map[string]string{"page": "page", "index": "index", "video": "video_probe", "reserve": "fallback", "both": "fallback"}[tc.stall]
			want := []playbackEvent{{Stage: stage, Result: tc.want}}
			if tc.status == 200 {
				want = append(want, playbackEvent{Stage: "fallback", Result: "ok"}, playbackEvent{Stage: "selected", Result: "ok", Route: "direct", Height: 360}, playbackEvent{Stage: "resolve", Result: "ok"})
			} else {
				if len(s.pool.tasks) != 0 || len(s.pool.sessions) != 0 || strings.Contains(log.String(), `"stage":"selected"`) {
					t.Fatal("timeout retained task or ticket")
				}
				result := "request_timeout"
				if tc.stall == "page" {
					result = "preparation_timeout"
				}
				want = append(want, playbackEvent{Stage: "resolve", Result: result})
			}
			checkPlayback(t, log, token, want...)
		})
	}
}
