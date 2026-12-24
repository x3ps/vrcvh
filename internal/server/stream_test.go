package server

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"vrcvh/internal/observe"
)

func TestStreamServeContentIncomplete(t *testing.T) {
	s, _ := fixtureServer(t, http.NotFoundHandler(), temporaryCache)
	var logs bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	ss := &session{task: &transfer{}}
	ctx := observe.WithStream(t.Context())
	r := httptest.NewRequestWithContext(ctx, "GET", "/secret", nil)
	r.Header.Set("Range", "bytes=1-7")
	r.SetPathValue("name", "23.m4s")
	rec := httptest.NewRecorder()
	out := &limitedWriter{ResponseWriter: rec, manager: s.bandwidth, ctx: ctx, start: time.Now()}
	out.flow.Upload = true
	// A truncated reader still advertises its original length when seeking.
	body := io.NewSectionReader(strings.NewReader("abcd"), 0, 8)
	http.ServeContent(out, r, "23.m4s", time.Time{}, body)
	out.logStream(ctx, logger, ss, r, nil)
	if rec.Code != 206 || rec.Body.String() != "bcd" || out.played(r, nil) {
		t.Fatalf("truncated range treated as delivered: HTTP %d %q", rec.Code, rec.Body.String())
	}
	var event struct {
		Result, Range  string
		Segment, Bytes int
		Incomplete     bool
	}
	if err := json.Unmarshal(logs.Bytes(), &event); err != nil || event.Result != "incomplete" || !event.Incomplete || event.Range != "1-7" || event.Segment != 23 || event.Bytes != 3 {
		t.Fatalf("missing short response diagnostics: %v %s", err, logs.String())
	}
}

func TestStreamDebugPrivacyAndCache(t *testing.T) {
	s, token := fixtureServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "video/mp4")
		w.Header().Set("ETag", `"secret-validator"`)
		http.ServeContent(w, r, "clip.mp4", time.Time{}, strings.NewReader("0123456789"))
	}), temporaryCache)
	res := resolveFixture(t, s, token, "http://media.example.org/clip.mp4?token=secret-origin")
	var logs bytes.Buffer
	s.logger = slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	for _, tc := range []struct {
		method, span, result, cache string
		status, size                int
	}{
		{"HEAD", "bytes=1-6", "head", "none", 206, 0},
		{"GET", "bytes=secret-range", "failed", "none", 416, 0},
		{"GET", "bytes=1-6", "complete", "miss", 206, 6},
		{"GET", "bytes=1-6", "complete", "hit", 206, 6},
	} {
		logs.Reset()
		r := httptest.NewRequest(tc.method, res.PlaybackURL+"?secret-query", nil)
		r.Header.Set("Range", tc.span)
		r.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		s.Mux.ServeHTTP(w, r)
		if w.Code != tc.status || w.Body.Len() != tc.size {
			t.Fatalf("unexpected delivery: HTTP %d %d bytes", w.Code, w.Body.Len())
		}
		for _, private := range []string{"secret", "media.example.org", res.SessionID, token} {
			if strings.Contains(logs.String(), private) {
				t.Fatal("private data in stream diagnostics")
			}
		}
		var event struct {
			Result, Cache string
			Status, Bytes int
			Wait          int64 `json:"network_wait"`
			First         int64 `json:"first_byte"`
		}
		if err := json.Unmarshal(logs.Bytes(), &event); err != nil || event.Status != tc.status || event.Bytes != tc.size || event.Cache != tc.cache || event.Result != tc.result || (event.Wait > 0) != (tc.cache == "miss") || (event.First > 0) != (tc.size > 0) {
			t.Fatalf("wrong stream diagnostics: %v %s", err, logs.String())
		}
		s.pool.mu.Lock()
		started := s.pool.sessions[res.SessionID].started
		s.pool.mu.Unlock()
		if started != (tc.size > 0) {
			t.Fatal("session start does not match playback")
		}
	}
}

func TestStreamCancelledAfterHeaders(t *testing.T) {
	s, token := fixtureServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "video/mp4")
		w.Header().Set("ETag", `"stable"`)
		http.ServeContent(w, r, "clip.mp4", time.Time{}, strings.NewReader("0123456789"))
	}), temporaryCache)
	res := resolveFixture(t, s, token, "http://media.example.org/clip.mp4")
	var logs bytes.Buffer
	s.logger = slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	r := httptest.NewRequestWithContext(ctx, "GET", res.PlaybackURL, nil)
	r.Header.Set("Range", "bytes=0-4")
	w := &cancelOnHeaders{ResponseRecorder: httptest.NewRecorder(), cancel: cancel}
	s.Mux.ServeHTTP(w, r)
	if w.Code != 206 || w.headers != 1 || w.Body.Len() != 0 || !strings.Contains(logs.String(), `"result":"client_cancelled"`) || !strings.Contains(logs.String(), `"incomplete":true`) {
		t.Fatalf("cancelled response: HTTP %d, %d headers, %d bytes, %s", w.Code, w.headers, w.Body.Len(), logs.String())
	}
	if next := getStream(s, res.PlaybackURL); next.Code != 200 || next.Body.String() != "0123456789" {
		t.Fatal("cancelled reader broke a valid transfer")
	}
}

type interruptPlayback struct {
	*httptest.ResponseRecorder
	interrupt func()
}

func (w *interruptPlayback) Write(data []byte) (int, error) {
	n, err := w.ResponseRecorder.Write(data)
	w.interrupt()
	return n, err
}

func TestStreamSeekAfterInterruptedFirstGET(t *testing.T) {
	data := bytes.Repeat([]byte("abcd"), 1<<15)
	s, token := fixtureServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("ETag", `"stable"`)
		http.ServeContent(w, r, "clip.mp4", time.Time{}, bytes.NewReader(data))
	}), temporaryCache)
	res := resolveFixture(t, s, token, "http://media.example.org/clip.mp4")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	w := &interruptPlayback{httptest.NewRecorder(), func() {
		s.pool.mu.Lock()
		s.pool.sessions[res.SessionID].expiry = time.Now().Add(-time.Second)
		s.pool.mu.Unlock()
		cancel()
	}}
	s.Mux.ServeHTTP(w, httptest.NewRequestWithContext(ctx, "GET", res.PlaybackURL, nil))
	if w.Code != 200 || w.Body.Len() == 0 || w.Body.Len() >= len(data) {
		t.Fatalf("expected partial delivery: HTTP %d, %d bytes", w.Code, w.Body.Len())
	}
	if next := ticketRange(s, res.PlaybackURL, "GET", "bytes=-3"); next.Code != 206 || next.Body.String() != "bcd" {
		t.Fatalf("seek after cancellation: HTTP %d, %q", next.Code, next.Body)
	}
}

type cancelOnHeaders struct {
	*httptest.ResponseRecorder
	cancel  context.CancelFunc
	headers int
}

func (w *cancelOnHeaders) WriteHeader(code int) {
	w.headers++
	w.ResponseRecorder.WriteHeader(code)
	w.cancel()
}
