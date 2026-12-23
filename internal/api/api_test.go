package api

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestOrigin(t *testing.T) {
	for _, base := range []string{"http://127.0.0.1:8080/", "http://[::1]", "http://localhost", "https://server.example"} {
		if err := ValidateBase(base); err != nil {
			t.Errorf("%s: %v", base, err)
		}
	}
	for _, base := range []string{"http://example.org", "//localhost", "https://", "http://localhost.invalid", "https://token@localhost", "https://localhost:65536", "https://localhost#token", "https://example.org/path", "https://example.org/?token", "ftp://localhost", "http://[::1%25zone]"} {
		if _, err := New(base, "", 0); err == nil || strings.Contains(err.Error(), "token") {
			t.Errorf("unsafe origin %s: %v", base, err)
		}
	}
}

const secret = "test-bearer-marker"

func newClient(t *testing.T, base string) *Client {
	t.Helper()
	client, err := New(base+"/", secret, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func TestNoRedirectOrPathEscape(t *testing.T) {
	var hits atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits.Add(1) }))
	defer target.Close()
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/test" {
			t.Error("escaped API route")
		}
		http.Redirect(w, r, target.URL+"/?"+secret, http.StatusTemporaryRedirect)
	}))
	defer origin.Close()
	client := newClient(t, origin.URL)
	for _, route := range []string{"/test", target.URL, "//example.org", "/%2e%2e/other", "/%ZZ?" + secret} {
		err := client.Do(t.Context(), "GET", route, nil, nil)
		if err == nil || CanFailover(err) || strings.Contains(err.Error(), secret) {
			t.Fatalf("unsafe redirect or path: %v", err)
		}
	}
	if hits.Load() != 0 {
		t.Fatal("redirect destination contacted")
	}
}

func TestResolve(t *testing.T) {
	in := ResolveRequest{URL: "https://source.example/watch?id=x", Player: "avpro", Quality: "low"}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var got ResolveRequest
		if r.Method != "POST" || r.URL.Path != "/api/v1/resolve" || r.Header.Get("Authorization") != "Bearer "+secret || Decode(r, &got) != nil || got != in {
			t.Error("bad resolve request")
		}
		io.WriteString(w, `{"session_id":"123","playback_url":"https://public.example/stream/ticket/media.mp4","expires_at":"2031-04-02T03:04:05Z"}`)
	}))
	defer server.Close()
	result, err := newClient(t, server.URL).Resolve(t.Context(), in)
	if err != nil || result.PlaybackURL != "https://public.example/stream/ticket/media.mp4" || result.SessionID != "123" || result.ExpiresAt.Year() != 2031 {
		t.Fatalf("resolve: %+v %v", result, err)
	}
}

func TestRejectUnsafePlayback(t *testing.T) {
	for _, playback := range []string{"https://cdn.example/file.mp4", "http://public.example/stream/token/media.mp4", "https://token@example.org/stream/token/media.mp4", "https://example.org/stream/../file.mp4"} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			JSON(w, 200, Resolution{SessionID: "session", PlaybackURL: playback, ExpiresAt: time.Now().UTC()})
		}))
		result, err := newClient(t, server.URL).Resolve(t.Context(), ResolveRequest{})
		server.Close()
		if err == nil || CanFailover(err) || strings.Contains(err.Error(), "token") || result.PlaybackURL != "" {
			t.Errorf("unsafe playback accepted: %v", err)
		}
	}
}

func TestFailures(t *testing.T) {
	for _, tc := range []struct {
		status              int
		code, message, want string
		retry               bool
	}{
		{401, "unauthorized", "Sign in", "unauthorized", false},
		{403, "denied", "Denied", "denied", false},
		{502, "upstream", secret, "http_error", false},
		{503, "credentials_required", "Unavailable", "credentials_required", false},
		{503, "busy", "Busy", "busy", true},
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			Fail(w, fmt.Errorf("private %s: %w", secret, Err(tc.status, tc.code, tc.message)))
		}))
		err := newClient(t, server.URL).Do(t.Context(), "GET", "/private?"+secret, nil, nil)
		server.Close()
		var e *Error
		if !errors.As(err, &e) || e.Status != tc.status || e.Code != tc.want || CanFailover(err) != tc.retry || strings.Contains(err.Error(), secret) {
			t.Errorf("status %d: %v", tc.status, err)
		}
	}
	rec := httptest.NewRecorder()
	Fail(rec, errors.New(secret))
	if rec.Code != 500 || strings.Contains(rec.Body.String(), secret) {
		t.Fatal("internal error disclosed")
	}
}

func TestConnectionFailover(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { t.Error("untrusted TLS accepted") }))
	client := newClient(t, server.URL)
	if err := client.Do(t.Context(), "GET", "/test", nil, nil); err == nil || CanFailover(err) {
		t.Errorf("TLS: %v", err)
	}
	server.Close()
	if err := client.Do(t.Context(), "GET", "/test", nil, nil); !CanFailover(err) {
		t.Errorf("connection refusal: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := client.Do(ctx, "GET", "/test", nil, nil); !errors.Is(err, context.Canceled) || CanFailover(err) {
		t.Errorf("cancellation: %v", err)
	}
}

func TestRequestBoundary(t *testing.T) {
	for _, body := range []string{`{"url":"x","unknown":true}`, `{} {}`, `{}garbage`, `null`, `{} ` + strings.Repeat(" ", maxRequest)} {
		var e *Error
		r := httptest.NewRequest("POST", "/", strings.NewReader(body))
		if err := Decode(r, &ResolveRequest{}); !errors.As(err, &e) || e.Status != 400 {
			t.Errorf("body prefix %.20q: %v", body, err)
		}
	}
}
