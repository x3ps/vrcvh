package integration_test

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"vrcvh/internal/api"
	"vrcvh/internal/config"
	"vrcvh/internal/credentials"
	"vrcvh/internal/egress"
	"vrcvh/internal/resolver"
)

func testResolver(t *testing.T) *resolver.Resolver {
	t.Helper()
	yt, err := exec.LookPath("yt-dlp")
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	t.Cleanup(func() {
		files, err := os.ReadDir(root)
		if err != nil || len(files) != 0 {
			t.Error("private extractor workspace not cleaned")
		}
	})
	return resolver.New(config.Tools{YtDlp: yt}, root)
}

func TestResolverBrowser(t *testing.T) {
	r := testResolver(t)
	profile := t.TempDir()
	db, err := sql.Open("sqlite", filepath.Join(profile, "cookies.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`CREATE TABLE moz_cookies(host TEXT,name TEXT,value TEXT,path TEXT,expiry INTEGER,isSecure INTEGER,originAttributes TEXT);
 INSERT INTO moz_cookies VALUES('.example.com','session','keep','/',?,1,''),('.other.com','session','discard','/',?,1,'')`, time.Now().Unix()+3600, time.Now().Unix()+3600)
	if err != nil {
		t.Fatal(err)
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	sel := credentials.Selection{Service: "example.com", Scope: "test", Browser: "firefox:" + profile}
	got, err := r.Browser(t.Context(), sel)
	if err != nil {
		t.Fatal(err)
	}
	if got.Browser != "" || got.Scope != sel.Scope || !bytes.Contains(got.Cookies, []byte("keep")) || bytes.Contains(got.Cookies, []byte("discard")) {
		t.Fatal("browser export was not narrowed to service")
	}
	sel.Service = "missing.com"
	_, err = r.Browser(t.Context(), sel)
	var e *api.Error
	if !errors.As(err, &e) || e.Code != "credentials_required" || e.Status != 403 {
		t.Fatalf("missing profile: %v", err)
	}
}

func TestResolverHostedTrackProbe(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Referer") != "https://example.org/watch" || r.Header.Get("Range") == "" {
			t.Error("missing extractor headers or range")
		}
		switch r.URL.Path {
		case "/audio":
			w.Header().Set("ETag", `"audio"`)
			w.Header().Set("Content-Range", "bytes 0-3/42")
			w.WriteHeader(206)
		case "/video":
			w.Header().Set("Accept-Ranges", "bytes")
		case "/short":
			w.Header().Set("Content-Range", "bytes 0-5/42")
			w.WriteHeader(206)
			w.(http.Flusher).Flush()
		case "/large":
			w.Header().Set("Content-Range", "bytes 0-4096/4097")
			w.WriteHeader(206)
			w.(http.Flusher).Flush()
		case "/encoded":
			w.Header().Set("Content-Encoding", "gzip")
			w.Header().Set("Content-Range", "bytes 0-3/42")
			w.WriteHeader(206)
		case "/invalid":
			w.Header().Set("Content-Range", "bytes 9-12/42")
			w.WriteHeader(206)
		default:
			w.WriteHeader(403)
		}
		io.WriteString(w, "data")
	}))
	defer s.Close()
	for _, tc := range []struct {
		path   string
		seek   bool
		size   int64
		tag    string
		status int
	}{
		{"/audio", true, 42, `"audio"`, 0}, {"/video", false, 4, "", 0},
		{"/invalid", false, 0, "", 502}, {"/denied", false, 0, "", 403},
		{"/short", false, 0, "", 502}, {"/large", false, 0, "", 502}, {"/encoded", false, 0, "", 502},
	} {
		f := resolver.Format{URL: s.URL + tc.path, Headers: http.Header{"Referer": {"https://example.org/watch"}}}
		err := resolver.ProbeTrack(t.Context(), s.Client(), &f, true)
		if tc.status != 0 {
			var problem *api.Error
			if !errors.As(err, &problem) || problem.Status != tc.status {
				t.Fatalf("%s: %v", tc.path, err)
			}
		} else if err != nil || f.Seekable != tc.seek || f.Size != tc.size || f.ETag != tc.tag {
			t.Fatalf("%s: seek=%v size=%d tag=%q err=%v", tc.path, f.Seekable, f.Size, f.ETag, err)
		}
	}
}

func TestResolverDirect(t *testing.T) {
	r := testResolver(t)
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		switch q.URL.Path {
		case "/video":
			if q.Header.Get("Range") == "" {
				t.Error("unbounded probe")
			}
			w.Header().Set("ETag", `"validator"`)
			w.Header().Set("Content-Type", "video/mp4")
			w.Header().Set("Content-Range", "bytes 0-4095/1000000")
			w.WriteHeader(206)
			w.Write(make([]byte, 4096))
		case "/vod.m3u8":
			fmt.Fprint(w, "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:3\n#EXT-X-MEDIA-SEQUENCE:0\n#EXTINF:2.5,\n0.ts\n#EXT-X-ENDLIST\n")
		case "/live.mpd":
			fmt.Fprint(w, `<MPD type="dynamic"><Period/></MPD>`)
		default:
			w.WriteHeader(403)
		}
	}))
	defer s.Close()
	for _, tc := range []struct {
		path, protocol string
		live           bool
		duration       float64
	}{{"/video", "http", false, 0}, {"/vod.m3u8", "m3u8", false, 2.5}, {"/live.mpd", "dash", true, 0}} {
		src, err := r.Resolve(t.Context(), s.URL+tc.path, s.Client(), nil, credentials.Selection{})
		if err != nil {
			t.Fatal(err)
		}
		if len(src.Formats) != 1 || src.Formats[0].Protocol != tc.protocol || src.Live != tc.live || src.Duration != tc.duration {
			t.Fatalf("wrong metadata for %s", tc.path)
		}
		if f := src.Formats[0]; tc.protocol == "http" && (!f.Seekable || f.Size != 1000000 || f.ETag != `"validator"`) {
			t.Fatal("wrong range metadata")
		}
	}
	_, err := r.Resolve(t.Context(), s.URL+"/blocked", s.Client(), nil, credentials.Selection{Cookies: []byte("test")})
	var e *api.Error
	if !errors.As(err, &e) || e.Status != 403 || e.Code != "credentials_required" {
		t.Fatal("credential rejection lost")
	}
}

func TestResolverHostedAndPlaylist(t *testing.T) {
	r := testResolver(t)
	var visits atomic.Int32
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		if q.Host != "video.example.com" {
			t.Errorf("unexpected host %s", q.Host)
			w.WriteHeader(404)
			return
		}
		if q.Header.Get("Cookie") != "test=selected" {
			t.Error("profile not applied")
			w.WriteHeader(403)
			return
		}
		visits.Add(1)
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, `<!doctype html><html><head><title>Local fixture</title></head><body><video controls><source src="/first.mp4" type="video/mp4"></video>`)
		if q.URL.Path == "/playlist" {
			fmt.Fprint(w, `<video controls><source src="/second.mp4" type="video/mp4"></video>`)
		}
		fmt.Fprint(w, `</body></html>`)
	}))
	defer site.Close()
	route, err := egress.NewWithNetwork(egress.Profile{Name: "direct", Type: "direct"}, "", egress.Network{
		Lookup: func(context.Context, string) ([]netip.Addr, error) {
			return []netip.Addr{netip.MustParseAddr("93.184.216.34")}, nil
		},
		Dial: func(ctx context.Context, d *net.Dialer, network, addr string) (net.Conn, error) {
			return d.DialContext(ctx, network, site.Listener.Addr().String())
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer route.Close()
	sel := credentials.Selection{Service: "example.com", Cookies: []byte("# Netscape HTTP Cookie File\n.example.com\tTRUE\t/\tFALSE\t0\ttest\tselected\n")}
	jar, err := sel.Jar()
	if err != nil {
		t.Fatal(err)
	}
	src, err := r.Resolve(t.Context(), "http://video.example.com/watch", route.Client(jar), route, sel)
	if err != nil {
		t.Fatal(err)
	}
	if visits.Load() < 2 || len(src.Formats) == 0 || !strings.HasSuffix(src.Formats[0].URL, "/first.mp4") {
		t.Fatal("missing hosted media")
	}
	urls, err := r.Playlist(t.Context(), "http://video.example.com/playlist", "1-2", route, sel)
	if err != nil {
		t.Fatal(err)
	}
	if len(urls) != 2 || !strings.HasSuffix(urls[0], "/first.mp4") || !strings.HasSuffix(urls[1], "/second.mp4") {
		t.Fatalf("playlist lost separate videos: %q", urls)
	}
}
