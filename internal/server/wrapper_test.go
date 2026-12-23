package server

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"vrcvh/internal/wrapper"
)

func TestWrapperPlayback(t *testing.T) {
	movie := sampleMovie(t)
	srv := httptest.NewUnstartedServer(nil)
	defer srv.Close()
	s, token := fixtureServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "video/mp4")
		w.Header().Set("ETag", `"vod"`)
		http.ServeContent(w, r, "clip.mp4", time.Time{}, bytes.NewReader(movie))
	}), fmt.Sprintf("[server]\nlisten = %q", srv.Listener.Addr().String()))
	srv.Config.Handler = s.Handler()
	srv.Start()
	file := filepath.Join(t.TempDir(), "vrcvh.toml")
	t.Setenv("VRCVH_WRAPPER_TEST_TOKEN", token)
	if err := os.WriteFile(file, fmt.Appendf(nil, "[[backends]]\nname='test'\nurl='%s'\ntoken_env='VRCVH_WRAPPER_TEST_TOKEN'\n", srv.URL), 0600); err != nil {
		t.Fatal(err)
	}
	const raw = "http://media.example.org/clip.mp4"
	var previous string
	for _, args := range [][]string{{"--no-check-certificate", "--no-cache-dir", "--rm-cache-dir", "-f", "(mp4/best)[height<=?2160][height>=?64][width>=?64]", "--get-url", raw, "--exp-allow", "example.org"}, {"-f", "best[protocol^=http]", "-g", raw}} {
		var stdout, stderr bytes.Buffer
		code := wrapper.Run(t.Context(), args, file, &stdout, &stderr)
		if code != 0 || stderr.Len() != 0 || strings.Count(stdout.String(), "\n") != 1 || !strings.HasPrefix(stdout.String(), srv.URL+"/stream/") {
			t.Fatalf("wrapper status %d: %s", code, stderr.String())
		}
		ticket := strings.TrimSpace(stdout.String())
		if ticket == previous || strings.Contains(ticket, token) || strings.Contains(ticket, "example.org") {
			t.Fatal("wrapper returned reused or sensitive ticket")
		}
		previous = ticket
		resp, err := srv.Client().Head(ticket)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != 200 || resp.ContentLength != int64(len(movie)) {
			t.Fatalf("HEAD: HTTP %d, length %d", resp.StatusCode, resp.ContentLength)
		}
		req, err := http.NewRequestWithContext(t.Context(), "GET", ticket, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Range", "bytes=0-3")
		resp, err = srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		prefix, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil || resp.StatusCode != 206 || !bytes.Equal(prefix, movie[:4]) {
			t.Fatal("wrong playback range", resp.StatusCode, err)
		}
		resp, err = srv.Client().Get(ticket)
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil || resp.StatusCode != 200 || !bytes.Equal(data, movie) {
			t.Fatal("wrong playback representation", resp.StatusCode, err)
		}
	}
}
