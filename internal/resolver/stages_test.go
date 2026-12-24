package resolver

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"vrcvh/internal/config"
	"vrcvh/internal/credentials"
	"vrcvh/internal/egress"
	"vrcvh/internal/observe"
)

func debugContext(t *testing.T, log *strings.Builder) context.Context {
	logger := slog.New(slog.NewTextHandler(log, &slog.HandlerOptions{Level: slog.LevelDebug}))
	return observe.With(t.Context(), logger, "unity")
}

func TestProbeDeadline(t *testing.T) {
	for _, tc := range []struct {
		name, path, stage string
		track, sendBody   bool
	}{
		{"page", "/watch", "page", false, false},
		{"sniff", "/unknown", "page", false, true},
		{"manifest", "/media.m3u8", "page", false, true},
		{"headers", "/track", "probe_headers", true, false},
		{"body", "/track", "probe_body", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.sendBody {
					w.Header().Set("Content-Type", "application/octet-stream")
					w.Header().Set("Content-Length", "4")
					if tc.track {
						w.Header().Set("Content-Range", "bytes 0-3/42")
						w.WriteHeader(http.StatusPartialContent)
					}
					w.Write([]byte("x"))
					w.(http.Flusher).Flush()
				}
				<-r.Context().Done()
			}))
			defer s.Close()
			var log strings.Builder
			ctx, cancel := context.WithTimeout(debugContext(t, &log), 250*time.Millisecond)
			defer cancel()
			raw := s.URL + tc.path + "?token=sensitive"
			var err error
			if tc.track {
				err = ProbeTrack(ctx, s.Client(), &Format{URL: raw}, false)
			} else {
				_, err = New(config.Tools{}, t.TempDir()).Resolve(ctx, raw, s.Client(), nil, credentials.Selection{})
			}
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("expected deadline, got %v", err)
			}
			if !strings.Contains(log.String(), "first_error="+tc.stage+":request_timeout") || strings.Contains(log.String(), "sensitive") {
				t.Fatalf("wrong deadline attribution or leaked URL: %s", log.String())
			}
		})
	}
}

func TestExtractorFailureAfterPage(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.WriteHeader(http.StatusOK)
	}))
	defer s.Close()
	route, err := egress.New(egress.Profile{Name: "direct", Type: "direct"}, "")
	if err != nil {
		t.Fatal(err)
	}
	defer route.Close()
	dir := t.TempDir()
	r := New(config.Tools{YtDlp: filepath.Join(dir, "missing-sensitive-tool")}, dir)
	var log strings.Builder
	_, err = r.Resolve(debugContext(t, &log), s.URL+"/?token=sensitive", s.Client(), route, credentials.Selection{})
	if err != upstream || !strings.Contains(log.String(), "first_error=extractor:") || strings.Contains(log.String(), "sensitive") {
		t.Fatalf("wrong extractor failure or leaked details: %v, %s", err, log.String())
	}
}

func TestBrowserCancellationIsNotCredentialRefusal(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	dir := t.TempDir()
	r := New(config.Tools{YtDlp: filepath.Join(dir, "missing")}, dir)
	_, err := r.Browser(ctx, credentials.Selection{Browser: "firefox"})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected cancellation, got %v", err)
	}
}
