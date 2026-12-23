package server

import (
	"bytes"
	"net/http"
	"net/url"
	"os/exec"
	"strings"
	"testing"
)

func TestMediaLocalPlaylist(t *testing.T) {
	segment, err := exec.CommandContext(t.Context(), "ffmpeg", "-v", "error", "-f", "lavfi", "-i", "testsrc2=size=128x72:rate=5", "-t", "2", "-c:v", "libx264", "-f", "mpegts", "pipe:1").Output()
	if err != nil {
		t.Fatal(err)
	}
	s, token := fixtureServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/vod.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			w.Write([]byte("#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:2\n#EXTINF:2,\npart.ts?token=origin-secret\n#EXT-X-ENDLIST\n"))
		case "/part.ts":
			w.Write(segment)
		default:
			http.NotFound(w, r)
		}
	}))
	res := resolveFixture(t, s, token, "http://media.example.org/vod.m3u8")
	address := res.PlaybackURL
	for range 4 {
		w := getStream(s, address)
		if w.Code != 200 {
			t.Fatalf("resource returned %d: %s", w.Code, w.Body.String())
		}
		if bytes.Equal(w.Body.Bytes(), segment) {
			return
		}
		if strings.Contains(w.Body.String(), "origin-secret") || strings.Contains(w.Body.String(), "example.org") || strings.Contains(w.Body.String(), token) {
			t.Fatal("playlist leaks upstream URL")
		}
		base, _ := url.Parse(address)
		found := false
		for line := range strings.SplitSeq(w.Body.String(), "\n") {
			if line != "" && !strings.HasPrefix(line, "#") {
				next, err := base.Parse(line)
				if err != nil || next.Host != base.Host {
					t.Fatal("foreign resource")
				}
				address = next.String()
				found = true
				break
			}
		}
		if !found {
			t.Fatal("missing playlist URI")
		}
	}
	t.Fatal("playlist recursion")
}
