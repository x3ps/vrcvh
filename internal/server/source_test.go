package server

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"vrcvh/internal/config"
	"vrcvh/internal/egress"
	"vrcvh/internal/rules"
)

const fixtureToken = "fixture-test-token-0123456789abcdef"
const temporaryCache = "[cache]\nmode='temporary'"

func fixtureConfig(t *testing.T, dir, document string) config.Config {
	t.Helper()
	path := filepath.Join(dir, "config.toml")
	if err := os.WriteFile(path, []byte(document), 0600); err != nil {
		t.Fatal(err)
	}
	c, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func fixtureServer(t *testing.T, origin http.Handler, sections ...string) (*Server, string) {
	t.Helper()
	ts := httptest.NewServer(origin)
	t.Cleanup(ts.Close)
	c := fixtureConfig(t, t.TempDir(), strings.Join(sections, "\n"))
	s, err := New(c, fixtureToken)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	s.newRoute = func(p egress.Profile, secret string) (*egress.Route, error) {
		return egress.NewWithNetwork(p, secret, egress.Network{
			Lookup: func(ctx context.Context, host string) ([]netip.Addr, error) {
				return []netip.Addr{netip.MustParseAddr("93.184.216.34")}, nil
			},
			Dial: func(ctx context.Context, d *net.Dialer, network, addr string) (net.Conn, error) {
				return d.DialContext(ctx, "tcp", ts.Listener.Addr().String())
			},
		})
	}
	return s, fixtureToken
}
func TestRoutingCredentialIsolation(t *testing.T) {
	s, _ := fixtureServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host == "cdn.example.net" {
			if r.Header.Get("Cookie") != "" {
				t.Error("foreign cookie on CDN")
			}
			w.Header().Set("Content-Type", "video/mp4")
			w.Header().Set("Content-Length", "6")
			w.Write([]byte("sample"))
			return
		}
		if c, err := r.Cookie("SID"); err != nil || c.Value != "synthetic" {
			t.Error("selected cookie missing")
		}
		http.Redirect(w, r, "http://cdn.example.net/media.mp4", 302)
	}), defaultProfile(t, "synthetic"))
	p, err := s.plan(rules.Input{URL: "http://media.example.org/start.mp4", Player: "avpro"})
	if err != nil {
		t.Fatal(err)
	}
	remote, _, err := s.extract(t.Context(), p, "")
	if err != nil {
		t.Fatal(err)
	}
	defer remote.Route.Close()
	if len(remote.Source.Formats) == 0 {
		t.Fatal("no media format")
	}
}
