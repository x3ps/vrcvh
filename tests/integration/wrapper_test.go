package integration_test

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"vrcvh/internal/api"
	"vrcvh/internal/wrapper"
)

const (
	wrapperSource   = "https://m.youtube.com/watch?v=private-marker&t=42"
	wrapperPlayback = "https://public.example/stream/ticket/media.mp4"
)

func runWrapper(t *testing.T, cfg, want string, args ...string) {
	t.Helper()
	file := filepath.Join(t.TempDir(), "vrcvh.toml")
	if cfg != "" {
		if err := os.WriteFile(file, []byte(cfg), 0600); err != nil {
			t.Fatal(err)
		}
	}
	var stdout, stderr bytes.Buffer
	code := wrapper.Run(t.Context(), args, file, &stdout, &stderr)
	if want == "" {
		if code != 1 || stdout.Len() != 0 || stderr.Len() == 0 || strings.Contains(stderr.String(), "private-marker") {
			t.Errorf("unsafe failure: code %d, stdout %q, stderr %q", code, &stdout, &stderr)
		}
	} else if code != 0 || stdout.String() != want+"\n" || stderr.Len() != 0 {
		t.Errorf("unexpected result: code %d, stdout %q, stderr %q", code, &stdout, &stderr)
	}
}

func wrapperReply(w http.ResponseWriter, target string) {
	api.JSON(w, 200, api.Resolution{PlaybackURL: target, SessionID: "session", ExpiresAt: time.Now().Add(time.Minute)})
}

func TestWrapperArgv(t *testing.T) {
	runWrapper(t, "", "VRCVH wrapper 0.1.0", "--version")
	t.Setenv("WRAP_PRIMARY", "private-marker-primary")
	for _, tc := range []struct {
		player string
		args   []string
	}{
		{"avpro", []string{"--no-check-certificate", "--no-cache-dir", "--rm-cache-dir", "-f", "(mp4/best)[height<=?2160][height>=?64][width>=?64]", "--get-url", wrapperSource, "--exp-allow", "facebook.com,youtube.com,youtu.be"}},
		{"unity", []string{"-g", "--format=best[protocol^=http]", "--exp-allow=YOUTUBE.COM", "--", wrapperSource}},
	} {
		t.Run(tc.player, func(t *testing.T) {
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req api.ResolveRequest
				if r.Method != "POST" || r.URL.RequestURI() != "/api/v1/resolve" || r.Header.Get("Authorization") != "Bearer private-marker-primary" || api.Decode(r, &req) != nil || req != (api.ResolveRequest{URL: wrapperSource, Player: tc.player, Quality: "low"}) {
					t.Error("incorrect resolver request")
				}
				wrapperReply(w, wrapperPlayback)
			}))
			defer s.Close()
			runWrapper(t, fmt.Sprintf(`[client]
quality="low"
[[backends]]
name="primary"
url=%q
token_env="WRAP_PRIMARY"`, s.URL), wrapperPlayback, tc.args...)
		})
	}
}

func TestWrapperHeightHint(t *testing.T) {
	t.Setenv("WRAP_PRIMARY", "private-marker-primary")
	for _, tc := range []struct {
		name, setting string
		args          []string
		want          int
	}{
		{"default", "", []string{"-f", "best[protocol^=http][height<=?720]"}, 0},
		{"disabled", "respect_player_height=false", []string{"--format=best[protocol^=http][height<=720]"}, 0},
		{"enabled", "respect_player_height=true", []string{"-f", "best[protocol^=http][height<=?720]"}, 720},
		{"exclusive", "respect_player_height=true", []string{"--format=best[protocol^=http][height<1081]"}, 1080},
		{"unknown", "respect_player_height=true", []string{"--format", "best[protocol^=http][height>=720]"}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req map[string]any
				if api.Decode(r, &req) != nil || req["url"] != wrapperSource || req["player"] != "unity" || req["quality"] != "default" {
					t.Error("incorrect resolver request")
				}
				if tc.want == 0 {
					if len(req) != 3 {
						t.Error("unexpected fields in legacy request")
					}
				} else if len(req) != 4 || req["max_height"] != float64(tc.want) {
					t.Errorf("expected only numeric max_height=%d as extra field", tc.want)
				}
				wrapperReply(w, wrapperPlayback)
			}))
			defer s.Close()
			runWrapper(t, fmt.Sprintf(`[client]
%s
[[backends]]
name="primary"
url=%q
token_env="WRAP_PRIMARY"`, tc.setting, s.URL), wrapperPlayback, append([]string{"-g", wrapperSource}, tc.args...)...)
		})
	}
}

func TestWrapperFailover(t *testing.T) {
	t.Setenv("WRAP_PRIMARY", "private-marker-primary")
	t.Setenv("WRAP_SECONDARY", "private-marker-secondary")
	for _, tc := range []struct {
		scenario string
		status   int
		failover bool
	}{
		{"unavailable", 503, true}, {"refused", 0, true}, {"timeout", 0, true},
		{"credentials_required", 503, false}, {"unauthorized", 401, false}, {"forbidden", 403, false}, {"missing", 404, false}, {"unsupported", 422, false}, {"upstream", 502, false},
		{"certificate", 0, false}, {"redirect", 302, false}, {"reflected_token", 200, false}, {"raw_cdn", 200, false}, {"newline", 200, false}, {"userinfo", 200, false}, {"plaintext", 200, false}, {"success", 200, false},
	} {
		t.Run(tc.scenario, func(t *testing.T) {
			var calls atomic.Int32
			second := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if r.Header.Get("Authorization") != "Bearer private-marker-secondary" {
					t.Error("credential crossed origins")
				}
				wrapperReply(w, wrapperPlayback)
			}))
			defer second.Close()
			first := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer private-marker-primary" {
					t.Error("incorrect credential")
				}
				switch tc.scenario {
				case "redirect":
					http.Redirect(w, r, second.URL, tc.status)
				case "reflected_token":
					wrapperReply(w, wrapperPlayback+"?echo=private-marker-primary")
				case "raw_cdn":
					wrapperReply(w, "https://cdn.example/video.mp4")
				case "newline":
					wrapperReply(w, wrapperPlayback+"\nprivate-marker")
				case "userinfo":
					wrapperReply(w, "https://private-marker@public.example/stream/ticket/media.mp4")
				case "plaintext":
					wrapperReply(w, "http://public.example/stream/ticket/media.mp4")
				case "success":
					wrapperReply(w, wrapperPlayback)
				case "timeout", "certificate":
					t.Error("unexpected HTTP request")
				default:
					api.Fail(w, api.Err(tc.status, tc.scenario, "private-marker"))
				}
			}))
			if tc.scenario == "certificate" {
				first.StartTLS()
			} else {
				first.Start()
			}
			defer first.Close()
			if tc.scenario == "refused" {
				first.Close()
			}
			timeout := "3s"
			if tc.scenario == "timeout" {
				timeout = "1ns"
			}
			cfg := fmt.Sprintf(`[[backends]]
name="second"
url=%q
token_env="WRAP_SECONDARY"
priority=2
[[backends]]
name="first"
url=%q
token_env="WRAP_PRIMARY"
priority=1
connect_timeout=%q`, second.URL, first.URL, timeout)
			want := ""
			if tc.failover || tc.scenario == "success" {
				want = wrapperPlayback
			}
			runWrapper(t, cfg, want, "--no-check-certificate", "-g", wrapperSource)
			var expected int32
			if tc.failover {
				expected = 1
			}
			if calls.Load() != expected {
				t.Errorf("secondary backend called %d times, want %d", calls.Load(), expected)
			}
		})
	}
}
