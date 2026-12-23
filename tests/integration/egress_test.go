package integration_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"vrcvh/internal/egress"
)

func TestRoutingPinnedProxy(t *testing.T) {
	// This upstream accepts CONNECT only. Check both the authority sent to
	// the proxy and the original Host inside the tunnel.
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != "CONNECT" || req.Host != "8.8.8.8:80" || req.Header.Get("Proxy-Authorization") != "Basic "+base64.StdEncoding.EncodeToString([]byte("user:pass:word")) {
			t.Error("incorrect tunnel destination or proxy authentication")
			w.WriteHeader(403)
			return
		}
		c, buf, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer c.Close()
		c.SetDeadline(time.Now().Add(3 * time.Second))
		fmt.Fprint(c, "HTTP/1.1 200 Connection Established\r\n\r\n")
		inside, err := http.ReadRequest(buf.Reader)
		if err != nil {
			t.Error(err)
			return
		}
		if inside.Host != "cdn.example" || inside.Header.Get("Proxy-Authorization") != "" {
			t.Error("wrong origin or leaked credentials")
		}
		fmt.Fprint(c, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\nConnection: close\r\n\r\nok")
	}))
	defer proxy.Close()
	r, err := egress.NewWithNetwork(egress.Profile{Type: "http", Address: proxy.Listener.Addr().String(), SecretFile: "id"}, "user:pass:word", egress.Network{Lookup: func(ctx context.Context, h string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("8.8.8.8")}, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	resp, err := r.Client(nil).Get("http://cdn.example/")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil || string(body) != "ok" {
		t.Fatal("failed to read tunneled response")
	}
}

func TestRoutingSocksDNS(t *testing.T) {
	for _, remote := range []bool{false, true} {
		kind := "socks5"
		if remote {
			kind = "socks5h"
		}
		t.Run(kind, func(t *testing.T) {
			listener, err := net.Listen("tcp4", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()
			done := make(chan error, 1)
			go func() {
				c, err := listener.Accept()
				if err != nil {
					done <- err
					return
				}
				defer c.Close()
				c.SetDeadline(time.Now().Add(3 * time.Second))
				var greeting [3]byte
				if _, err := io.ReadFull(c, greeting[:]); err != nil || greeting != [3]byte{5, 1, 0} {
					done <- errors.New("bad greeting")
					return
				}
				c.Write([]byte{5, 0})
				want := []byte{5, 1, 0, 1, 8, 8, 4, 4}
				if remote {
					want = append([]byte{5, 1, 0, 3, 11}, []byte("cdn.example")...)
				}
				want = append(want, 0, 80)
				got := make([]byte, len(want))
				if _, err := io.ReadFull(c, got); err != nil || !bytes.Equal(got, want) {
					done <- fmt.Errorf("SOCKS authority: %v", got)
					return
				}
				c.Write([]byte{5, 0, 0, 1, 0, 0, 0, 0, 0, 0})
				if _, err := http.ReadRequest(bufio.NewReader(c)); err != nil {
					done <- err
					return
				}
				_, err = fmt.Fprint(c, "HTTP/1.1 204 No Content\r\nConnection: close\r\n\r\n")
				done <- err
			}()
			r := testRoute(t, egress.Profile{Type: kind, Address: listener.Addr().String(), TrustedRemoteDNS: remote}, egress.Network{Lookup: func(ctx context.Context, h string) ([]netip.Addr, error) {
				if remote {
					t.Error("remote DNS requested a local lookup")
				}
				return []netip.Addr{netip.MustParseAddr("8.8.4.4")}, nil
			}})
			client := r.Client(nil)
			client.Timeout = 4 * time.Second
			resp, err := client.Get("http://cdn.example/")
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if err := <-done; err != nil {
				t.Fatal(err)
			}
		})
	}
}

func testRoute(t *testing.T, p egress.Profile, network egress.Network) *egress.Route {
	t.Helper()
	r, err := egress.NewWithNetwork(p, "", network)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(r.Close)
	return r
}

func TestRoutingProfiles(t *testing.T) {
	profiles, err := egress.Parse(`{"pool":{"type":"failover","members":["vpn","backup"]},"vpn":{"type":"https","address":"proxy.example:443","secret_file":"secrets/vpn"},"backup":{"type":"failover","members":["direct","system"]}}`)
	if err != nil {
		t.Fatal(err)
	}
	routes, err := egress.Routes(profiles, "pool")
	if err != nil || len(routes) != 3 || routes[0].Name != "vpn" || routes[1].Name != "direct" || routes[2].Name != "system" {
		t.Fatalf("unexpected order: %v %v", routes, err)
	}
	if _, err := egress.New(routes[0], ""); err == nil {
		t.Fatal("missing proxy secret allowed")
	}
	for _, raw := range []string{
		`{"vpn":{"type":"socks5h","address":"vpn.example:1080"}}`,
		`{"vpn":{"type":"socks5","address":"vpn.example:1080","allow_fake_ip":true}}`,
		`{"vpn":{"type":"system","allow_fake_ip":true}}`,
		`{"vpn":{"type":"direct","allow_fake_ip":"true"}}`,
		`{"vpn":{"type":"http","address":"user:pass@proxy.example:80"}}`,
		`{"pool":{"type":"failover","members":["pool"]}}`,
		`{"pool":{"type":"failover","members":["unknown"]}}`,
		`{"direct":{"type":"system"}}`,
		`{"proxy":{"type":"http","address":"proxy.example:80","password":"bad"}}`,
		`{"proxy":{"type":"http","address":"proxy.example:80","secret":"old"}}`,
		`{"proxy":{"type":"http","address":"proxy.example:80","secret_file":""}}`,
		`{"proxy":{"type":"http","address":"proxy.example:80","secret_file":"a\u0000b"}}`,
		`{"proxy":{"type":"http","address":"proxy.example:80","secret_file":"a\r\nb"}}`,
		`{"proxy":{"type":"direct","secret_file":"bad"}}`,
		`{"proxy":{"type":"system","secret_file":"bad"}}`,
		`{"proxy":{"type":"failover","members":["direct"],"secret_file":"bad"}}`,
	} {
		if _, err := egress.Parse(raw); err == nil {
			t.Errorf("accepted %s", raw)
		}
	}
}

func TestRoutingFakeIP(t *testing.T) {
	c := testConfig(t, `
[proxies.passwall2]
type = "direct"
allow_fake_ip = true
`)
	profiles, err := egress.Parse(c.Settings.Get("proxies"))
	if err != nil {
		t.Fatal(err)
	}
	router := profiles["passwall2"]
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host != "media.example" {
			t.Errorf("lost original host: %q", r.Host)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer origin.Close()

	fake := netip.MustParseAddr("198.18.236.197")
	mapped := netip.MustParseAddr("::ffff:198.19.1.2")
	for _, tc := range []struct {
		name    string
		profile egress.Profile
		host    string
		answers []netip.Addr
		want    string
	}{
		{"default", egress.Profile{Type: "direct"}, "media.example", []netip.Addr{fake}, ""},
		{"enabled", router, "media.example", []netip.Addr{fake}, "198.18.236.197:80"},
		{"mapped", router, "media.example", []netip.Addr{mapped}, "198.19.1.2:80"},
		{"literal", router, fake.String(), nil, ""},
		{"mapped literal", router, "[::ffff:198.19.1.2]", nil, ""},
		{"mixed", router, "media.example", []netip.Addr{fake, netip.MustParseAddr("192.168.1.1")}, ""},
		{"loopback", router, "media.example", []netip.Addr{netip.MustParseAddr("127.0.0.1")}, ""},
		{"other reserved", router, "media.example", []netip.Addr{netip.MustParseAddr("198.51.100.1")}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			route := testRoute(t, tc.profile, egress.Network{
				Lookup: func(context.Context, string) ([]netip.Addr, error) {
					return tc.answers, nil
				},
				Dial: func(ctx context.Context, d *net.Dialer, network, addr string) (net.Conn, error) {
					if addr != tc.want {
						t.Errorf("unexpected dial to %s", addr)
						return nil, errors.New("unexpected dial")
					}
					return d.DialContext(ctx, network, origin.Listener.Addr().String())
				},
			})
			res, err := route.Client(nil).Get("http://" + tc.host + "/")
			if err == nil {
				res.Body.Close()
			}
			if (err == nil) != (tc.want != "") {
				t.Fatalf("want destination %q, got error %v", tc.want, err)
			}
		})
	}
}

func TestRoutingRejectSpecialDestinations(t *testing.T) {
	var calls atomic.Int32
	route := testRoute(t, egress.Profile{Type: "direct"}, egress.Network{
		Lookup: func(context.Context, string) ([]netip.Addr, error) {
			return []netip.Addr{netip.MustParseAddr("8.8.8.8"), netip.MustParseAddr("127.0.0.1")}, nil
		},
		Dial: func(context.Context, *net.Dialer, string, string) (net.Conn, error) {
			calls.Add(1)
			return nil, errors.New("unexpected dial")
		},
	})
	for _, raw := range []string{"file:///etc/hosts", "ftp://8.8.8.8/", "http://secret@8.8.8.8/", "http://localhost/", "http://169.254.169.254/", "http://[::ffff:127.0.0.1]/", "http://[fc00::1]/", "http://[fe80::1]/", "http://100.64.10.1/", "http://192.0.2.1/", "http://0.0.0.0/", "http://168.63.129.16/", "http://mixed.example/"} {
		if res, err := route.Client(nil).Get(raw); err == nil {
			res.Body.Close()
			t.Errorf("accepted %s", raw)
		}
	}
	if calls.Load() != 0 {
		t.Fatal("attempted restricted connection")
	}
}

func TestRoutingRedirectAndRebinding(t *testing.T) {
	var calls, answers atomic.Int32
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Connection", "close")
		switch r.URL.Path {
		case "/start":
			if r.Host != "media.example" {
				t.Error("original host lost")
			}
			http.Redirect(w, r, "http://cdn.media.example/end", 302)
		case "/end":
			if r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" || r.Referer() != "" {
				t.Error("leaked sensitive headers across origins")
			}
			http.Redirect(w, r, "http://127.0.0.1/", 302)
		default:
			t.Error("followed unsafe redirect")
		}
	}))
	defer origin.Close()
	route := testRoute(t, egress.Profile{Type: "direct"}, egress.Network{
		Lookup: func(ctx context.Context, h string) ([]netip.Addr, error) {
			if answers.Add(1) > 2 {
				return []netip.Addr{netip.MustParseAddr("10.0.0.1")}, nil
			}
			return []netip.Addr{netip.MustParseAddr("8.8.4.4")}, nil
		},
		Dial: func(ctx context.Context, d *net.Dialer, n, addr string) (net.Conn, error) {
			if addr != "8.8.4.4:80" {
				t.Error("address not pinned")
			}
			return d.DialContext(ctx, n, origin.Listener.Addr().String())
		},
	})
	client := route.Client(nil)
	req, _ := http.NewRequest("GET", "http://media.example/start", nil)
	req.Header.Set("Authorization", "Bearer private")
	req.Header.Set("Cookie", "foo=bar")
	if _, err := client.Do(req); err == nil {
		t.Error("private redirect accepted")
	}
	if _, err := client.Get("http://media.example/start"); err == nil {
		t.Error("rebound DNS accepted")
	}
	if calls.Load() != 2 {
		t.Fatalf("unexpected origin request count %d", calls.Load())
	}
}

func TestRoutingNoFallback(t *testing.T) {
	var dials atomic.Int32
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:3128")
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")
	for _, p := range []egress.Profile{{Type: "http", Address: "127.0.0.1:3128"}, {Type: "system"}, {Type: "direct", Interface: "vrcvh-nonexistent-interface"}} {
		route := testRoute(t, p, egress.Network{Dial: func(_ context.Context, _ *net.Dialer, _, addr string) (net.Conn, error) {
			if addr != "127.0.0.1:3128" {
				t.Error("direct fallback")
			}
			dials.Add(1)
			return nil, errors.New("proxy down")
		}})
		if _, err := route.Client(nil).Get("http://8.8.8.8/"); err == nil {
			t.Error("failed route accepted")
		}
	}
	if dials.Load() != 2 {
		t.Fatal("expected two attempts through configured proxy")
	}
}

func TestRoutingJobProxy(t *testing.T) {
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Proxy-Authorization") != "" {
			t.Error("proxy credential leaked to origin")
		}
		fmt.Fprint(w, "fixture")
	}))
	defer origin.Close()
	route := testRoute(t, egress.Profile{Type: "direct"}, egress.Network{Dial: func(ctx context.Context, d *net.Dialer, n, addr string) (net.Conn, error) {
		if addr != "8.8.8.8:80" && addr != "8.8.8.8:443" {
			t.Error("private proxy connection")
		}
		return d.DialContext(ctx, n, origin.Listener.Addr().String())
	}})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	raw, stop, err := route.Proxy(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal("invalid proxy URL")
	}
	withoutAuth := *u
	withoutAuth.User = nil
	for _, check := range []struct {
		proxy *url.URL
		host  string
		code  int
	}{{&withoutAuth, "8.8.8.8", 407}, {u, "127.0.0.1", 403}, {u, "8.8.8.8", 200}} {
		tr := &http.Transport{Proxy: http.ProxyURL(check.proxy)}
		client := http.Client{Transport: tr, Timeout: 3 * time.Second}
		resp, err := client.Get("http://" + check.host + "/")
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		tr.CloseIdleConnections()
		if resp.StatusCode != check.code || check.code == 200 && string(body) != "fixture" {
			t.Fatalf("wrong proxy response: %d", resp.StatusCode)
		}
	}
	for _, host := range []string{"127.0.0.1", "8.8.8.8"} {
		c, err := net.DialTimeout("tcp", u.Host, 2*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		c.SetDeadline(time.Now().Add(3 * time.Second))
		fmt.Fprintf(c, "CONNECT %s:443 HTTP/1.1\r\nHost: %s:443\r\nProxy-Authorization: Basic %s\r\n\r\n", host, host, base64.StdEncoding.EncodeToString([]byte(u.User.String())))
		reader := bufio.NewReader(c)
		res, err := http.ReadResponse(reader, &http.Request{Method: "CONNECT"})
		if err != nil {
			t.Fatal(err)
		}
		if host == "127.0.0.1" {
			if res.StatusCode == 200 {
				t.Fatal("CONNECT bypassed destination policy")
			}
			continue
		}
		if res.StatusCode != 200 {
			t.Fatal("public tunnel failed")
		}
		fmt.Fprint(c, "GET / HTTP/1.1\r\nHost: 8.8.8.8\r\n\r\n")
		response, err := http.ReadResponse(reader, nil)
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(response.Body)
		response.Body.Close()
		if err != nil || !strings.EqualFold(string(body), "fixture") {
			t.Fatal("tunnel response missing")
		}
		cancel()
		if _, err := reader.ReadByte(); err != io.EOF {
			t.Fatalf("tunnel remained open: %v", err)
		}
	}
}
