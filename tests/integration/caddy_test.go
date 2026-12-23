package integration_test

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"vrcvh/internal/api"
	"vrcvh/internal/server"
)

const fixtureURL = "https://media.example.org/fixture.mp4"
const fixturePolicy = `
[cache]
min_free_space = "1MiB"
[[rules]]
name = "offline"
match.host = "media.example.org"
action = "cache_only"
`

func writeMP4(t *testing.T, ffmpeg, path, size string) []byte {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), ffmpeg, "-nostdin", "-v", "error", "-f", "lavfi", "-i", "testsrc2=size="+size+":rate=10", "-f", "lavfi", "-i", "sine", "-t", "1", "-c:v", "libx264", "-preset", "ultrafast", "-c:a", "aac", "-movflags", "+faststart", path)
	cmd.Env = []string{"PATH=" + os.Getenv("PATH")}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("fixture: %v: %s", err, out)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func importFixture(t *testing.T, s *server.Server, token string) (string, []byte) {
	t.Helper()
	data := writeMP4(t, s.C.Tools.FFmpeg, filepath.Join(t.TempDir(), "fixture.mp4"), "1280x720")
	r := httptest.NewRequest("POST", "http://"+s.C.Server.Listen+"/api/v1/videos/import?mode=copy", bytes.NewReader(data))
	r.RemoteAddr = "127.0.0.1:3210"
	r.Header.Set("Authorization", "Bearer "+token)
	r.Header.Set("Content-Type", "application/octet-stream")
	r.Header.Set("X-Source-URL", fixtureURL)
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	var result struct{ Video struct{ ID string } }
	if w.Code != 201 || json.Unmarshal(w.Body.Bytes(), &result) != nil || result.Video.ID == "" {
		t.Fatalf("fixture import: HTTP %d", w.Code)
	}
	return result.Video.ID, data
}

func caddyClient(t *testing.T, caddy, origin, upstream string) *http.Client {
	t.Helper()
	dir := t.TempDir()
	src, err := os.ReadFile(filepath.Join("..", "..", "packaging", "Caddyfile"))
	if err != nil {
		t.Fatal(err)
	}
	config := strings.Replace(string(src), "{", "{\n\tadmin off\n\tskip_install_trust\n\tauto_https disable_redirects", 1)
	config = strings.Replace(config, "video.example.org {", origin+" {\n\tbind 127.0.0.1\n\ttls internal", 1)
	config = strings.ReplaceAll(config, "127.0.0.1:17654", upstream)
	if !strings.Contains(config, origin+" {") || !strings.Contains(config, upstream) {
		t.Fatal("cannot isolate packaged Caddy site and upstream")
	}
	path := filepath.Join(dir, "Caddyfile")
	if err := os.WriteFile(path, []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cmd := exec.CommandContext(ctx, caddy, "run", "--config", path, "--adapter", "caddyfile")
	cmd.Dir = dir
	cmd.Env = []string{"HOME=" + dir, "XDG_DATA_HOME=" + dir, "XDG_CONFIG_HOME=" + dir}
	var logs bytes.Buffer
	cmd.Stdout, cmd.Stderr = &logs, &logs
	if err := cmd.Start(); err != nil {
		cancel()
		t.Fatal(err)
	}
	done := make(chan struct{})
	var waitErr error
	go func() {
		waitErr = cmd.Wait()
		close(done)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
		if t.Failed() {
			t.Log(logs.String())
		}
	})
	roots := x509.NewCertPool()
	client := &http.Client{
		Timeout:       3 * time.Second,
		Transport:     &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots}},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	t.Cleanup(client.CloseIdleConnections)
	ready, stop := context.WithTimeout(ctx, 10*time.Second)
	defer stop()
	tick := time.NewTicker(40 * time.Millisecond)
	defer tick.Stop()
	trusted := false
	for {
		select {
		case <-done:
			t.Fatal("Caddy exited during startup:", waitErr)
		case <-ready.Done():
			t.Fatal("Caddy HTTPS readiness timeout:", err)
		case <-tick.C:
			if !trusted {
				var pem []byte
				pem, err = os.ReadFile(filepath.Join(dir, "caddy", "pki", "authorities", "local", "root.crt"))
				trusted = err == nil && roots.AppendCertsFromPEM(pem)
				if !trusted {
					continue
				}
			}
			r, e := http.NewRequestWithContext(ready, "GET", origin+"/", nil)
			if e != nil {
				t.Fatal(e)
			}
			var resp *http.Response
			resp, err = client.Do(r)
			if err == nil {
				resp.Body.Close()
				if resp.StatusCode != 404 {
					t.Fatal("unexpected public root status", resp.StatusCode)
				}
				return client
			}
		}
	}
}

func TestCaddyPlaybackBoundary(t *testing.T) {
	caddy, err := exec.LookPath("caddy")
	if err != nil {
		if runtime.GOOS != "linux" && errors.Is(err, exec.ErrNotFound) {
			t.Skip("Caddy unavailable")
		}
		t.Fatal(err)
	}
	upstream := httptest.NewUnstartedServer(nil)
	t.Cleanup(upstream.Close)
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	origin := fmt.Sprintf("https://localhost:%d", listener.Addr().(*net.TCPAddr).Port)
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	addr := upstream.Listener.Addr().String()
	s, token := testServer(t, fmt.Sprintf(`[server]
listen = %q
public_url = %q
trusted_proxies = ["127.0.0.1/32"]
`, addr, origin), fixturePolicy)
	h := s.Handler()
	upstream.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/stream/") && len(r.Header.Values("Authorization")) != 0 {
			t.Error("Caddy forwarded Authorization on a stream")
		}
		h.ServeHTTP(w, r)
	})
	upstream.Start()
	id, data := importFixture(t, s, token)
	client := caddyClient(t, caddy, origin, addr)
	request := func(method, target, auth, span string, want int) []byte {
		t.Helper()
		var body io.Reader
		if method == "POST" {
			body = strings.NewReader(`{"url":"` + fixtureURL + `","player":"unity"}`)
		}
		r, err := http.NewRequestWithContext(t.Context(), method, target, body)
		if err != nil {
			t.Fatal(err)
		}
		if auth != "" {
			r.Header.Set("Authorization", "Bearer "+auth)
		}
		if span != "" {
			r.Header.Set("Range", span)
		}
		if body != nil {
			r.Header.Set("Content-Type", "application/json")
		}
		resp, err := client.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		if err != nil || resp.StatusCode != want {
			t.Fatalf("%s %s: got HTTP %d, want %d: %v", method, r.URL.Path, resp.StatusCode, want, err)
		}
		return b
	}
	resolve := origin + "/api/v1/resolve"
	request("POST", resolve, "", "", 401)
	b := request("POST", resolve, token, "", 200)
	var result api.Resolution
	if json.Unmarshal(b, &result) != nil || !strings.HasPrefix(result.PlaybackURL, origin+"/stream/") || bytes.Contains(b, []byte(token)) {
		t.Fatal("resolve failed to return a safe public HTTPS ticket")
	}
	stream := result.PlaybackURL
	if !bytes.Equal(request("GET", stream, "", "", 200), data) || len(request("HEAD", stream, "", "", 200)) != 0 || !bytes.Equal(request("GET", stream, "", "bytes=0-3", 206), data[:4]) {
		t.Fatal("incorrect proxied media response")
	}
	request("HEAD", stream, token, "", 200)
	for _, auth := range []string{"", token} {
		for _, path := range []string{"/api/v1/status", "/api/v1/history", "/healthz", "/api/v1/resolve"} {
			request("GET", origin+path, auth, "", 404)
		}
		request("POST", origin+"/api/v1/jobs", auth, "", 404)
		request("DELETE", origin+"/api/v1/videos/"+id, auth, "", 404)
		request("POST", stream, auth, "", 404)
	}
	callAPI(t, s, token, "GET", "/videos/"+id, nil, 200)
	var page api.Page[struct {
		VideoID string `json:"video_id"`
	}]
	w := callAPI(t, s, token, "GET", "/history", nil, 200)
	if json.Unmarshal(w.Body.Bytes(), &page) != nil || len(page.Items) != 1 || page.Items[0].VideoID != id {
		t.Fatal("local operator did not see exactly one resolved play")
	}
}
