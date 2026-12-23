package integration_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"vrcvh/internal/api"
	"vrcvh/internal/config"
	"vrcvh/internal/jobs"
	"vrcvh/internal/server"
)

const testToken = "integration-only-bearer-0123456789abcdef"

func testConfig(t *testing.T, optionalTOML ...string) config.Config {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte(strings.Join(optionalTOML, "\n")), 0600); err != nil {
		t.Fatal(err)
	}
	c, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func testServer(t *testing.T, optionalTOML ...string) (*server.Server, string) {
	t.Helper()
	s, err := server.New(testConfig(t, optionalTOML...), testToken)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s, testToken
}

func callAPI(t *testing.T, s *server.Server, token, method, path string, body any, expected ...int) *httptest.ResponseRecorder {
	t.Helper()
	data, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(method, "http://"+s.C.Server.Listen+"/api/v1"+path, bytes.NewReader(data))
	r.RemoteAddr = "127.0.0.1:3210"
	r.Header.Set("Content-Type", "application/json")
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	for _, status := range expected {
		if w.Code == status {
			return w
		}
	}
	t.Fatalf("%s %s: unexpected HTTP %d", method, path, w.Code)
	return nil
}

func TestBearerBoundary(t *testing.T) {
	s, token := testServer(t)
	origin := "http://" + s.C.Server.Listen
	h := s.Handler()
	callAPI(t, s, token, "POST", "/jobs/pause", nil, 200)
	const body = `{"url":"https://video.example.org/item.mp4"}`
	bearer := "Bearer " + token
	for _, tc := range []struct {
		name string
		auth []string
	}{
		{"missing", nil}, {"empty", []string{""}}, {"no token", []string{"Bearer "}},
		{"wrong", []string{bearer + "x"}}, {"duplicate", []string{bearer, bearer}},
		{"conflicting", []string{bearer, "Basic other"}}, {"basic", []string{"Basic " + token}},
		{"extra", []string{bearer + " extra"}}, {"tab", []string{"Bearer\t" + token}},
		{"cookie", nil}, {"query", nil}, {"body", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for method, path := range map[string]string{"GET": "/status", "POST": "/jobs"} {
				payload := body
				if tc.name == "body" {
					payload = `{"token":"` + token + `"}`
				}
				r := httptest.NewRequest(method, origin+"/api/v1"+path, strings.NewReader(payload))
				r.RemoteAddr = "127.0.0.1:3210"
				r.Header.Set("Content-Type", "application/json")
				for _, auth := range tc.auth {
					r.Header.Add("Authorization", auth)
				}
				switch tc.name {
				case "cookie":
					r.AddCookie(&http.Cookie{Name: "token", Value: token})
				case "query":
					r.URL.RawQuery = "access_token=" + token + "&token=" + token
				}
				w := httptest.NewRecorder()
				h.ServeHTTP(w, r)
				var result struct{ Error api.Error }
				if w.Code != 401 || w.Header().Get("WWW-Authenticate") != "Bearer" || json.Unmarshal(w.Body.Bytes(), &result) != nil || result.Error.Code != "unauthorized" || result.Error.Message != "authentication required" || strings.Contains(w.Body.String(), token) {
					t.Errorf("%s: expected safe Bearer challenge, got HTTP %d", method, w.Code)
				}
			}
		})
	}
	list := func() []jobs.Job {
		w := callAPI(t, s, token, "GET", "/jobs", nil, 200)
		var page api.Page[jobs.Job]
		if err := json.Unmarshal(w.Body.Bytes(), &page); err != nil {
			t.Fatal(err)
		}
		return page.Items
	}
	if len(list()) != 0 {
		t.Fatal("unauthorized request changed queue")
	}
	callAPI(t, s, token, "GET", "/status", nil, 200)
	r := httptest.NewRequest("POST", origin+"/api/v1/jobs", strings.NewReader(body))
	r.RemoteAddr = "127.0.0.1:3210"
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Authorization", "bEaReR "+token)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 200 || len(list()) != 1 {
		t.Fatal("valid Bearer did not enqueue job", w.Code)
	}
}

func TestRetiredRoutes(t *testing.T) {
	s, token := testServer(t)
	for _, path := range []string{"GET /api/v1/users", "POST /api/v1/session/login", "GET /api/v1/settings", "GET /api/v1/me/cookies", "PUT /api/v1/proxy-secrets/office", "GET /api/v1/system", "GET /api/v1/diagnostics", "GET /events", "GET /", "GET /healthz"} {
		method, target, _ := strings.Cut(path, " ")
		r := httptest.NewRequest(method, "http://"+s.C.Server.Listen+target, nil)
		r.RemoteAddr = "127.0.0.1:3210"
		if target != "/healthz" {
			r.Header.Set("Authorization", "Bearer "+token)
		}
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, r)
		if target == "/healthz" {
			if w.Code != 200 || strings.TrimSpace(w.Body.String()) != "ready" {
				t.Error("health check not ready", w.Code)
			}
		} else if w.Code != 404 {
			t.Errorf("%s: expected 404, got %d", path, w.Code)
		}
	}
}

func TestTokenRotation(t *testing.T) {
	cfg := testConfig(t, fixturePolicy)
	const rotated = "rotated-integration-only-abcdef0123456789"
	log, err := os.CreateTemp(t.TempDir(), "server-log")
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	open := func(token string) *server.Server {
		t.Helper()
		// setupLogging captures stderr when the server is constructed.
		old := os.Stderr
		os.Stderr = log
		defer func() { os.Stderr = old }()
		s, err := server.New(cfg, token)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	checkSecrets := func() {
		t.Helper()
		for _, path := range []string{log.Name(), filepath.Join(cfg.Storage.Data, "media.db"), filepath.Join(cfg.Storage.Data, "media.db-wal")} {
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if path == log.Name() && !bytes.Contains(data, []byte("/resolve")) {
				t.Fatal("request logging not captured")
			}
			if bytes.Contains(data, []byte(testToken)) || bytes.Contains(data, []byte(rotated)) {
				t.Fatal("Bearer leaked to", filepath.Base(path))
			}
		}
	}
	s := open(testToken)
	defer func() {
		if s != nil {
			s.Close()
		}
	}()
	id, data := importFixture(t, s, testToken)
	w := callAPI(t, s, testToken, "POST", "/resolve", api.ResolveRequest{URL: fixtureURL, Player: "unity"}, 200)
	var ticket api.Resolution
	if json.Unmarshal(w.Body.Bytes(), &ticket) != nil || !strings.HasPrefix(ticket.PlaybackURL, cfg.Server.PublicURL+"/stream/") || strings.Contains(w.Body.String(), testToken) {
		t.Fatal("missing or unsafe playback URL")
	}
	stream := func(want int) {
		t.Helper()
		r := httptest.NewRequest("GET", ticket.PlaybackURL, nil)
		r.RemoteAddr = "127.0.0.1:3210"
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, r)
		if w.Code != want || want == 200 && !bytes.Equal(w.Body.Bytes(), data) {
			t.Fatalf("stream: got HTTP %d, want %d with expected content", w.Code, want)
		}
	}
	stream(200)
	callAPI(t, s, testToken, "POST", "/jobs/pause", nil, 200)
	callAPI(t, s, testToken, "POST", "/jobs", map[string]string{"url": "https://video.example.org/item.mp4"}, 200)
	checkSecrets()
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = nil
	s = open(rotated)
	callAPI(t, s, testToken, "GET", "/status", nil, 401)
	callAPI(t, s, rotated, "GET", "/status", nil, 200)
	stream(404)
	if !bytes.Equal(callAPI(t, s, rotated, "GET", "/videos/"+id+"/export", nil, 200).Body.Bytes(), data) {
		t.Fatal("rotation changed stored media")
	}
	var page api.Page[jobs.Job]
	w = callAPI(t, s, rotated, "GET", "/jobs", nil, 200)
	if json.Unmarshal(w.Body.Bytes(), &page) != nil || len(page.Items) != 1 || page.Items[0].State != "paused" {
		t.Fatal("rotation lost paused job")
	}
	checkSecrets()
}
