package egress

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/base64"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"

	"golang.org/x/net/http/httpproxy"
	"golang.org/x/net/proxy"
)

type Route struct {
	network       Network
	profile       Profile
	secret        string
	system        func(*url.URL) (*url.URL, error)
	plain, secure *http.Transport
}

func New(p Profile, secret string) (*Route, error) { return NewWithNetwork(p, secret, Network{}) }

func NewWithNetwork(p Profile, secret string, n Network) (*Route, error) {
	if p.validate() != nil || p.Type == "failover" || (p.SecretFile == "") != (secret == "") || secret != "" && !strings.Contains(secret, ":") {
		return nil, errProfile
	}
	if n.Lookup == nil {
		n.Lookup = func(ctx context.Context, h string) ([]netip.Addr, error) {
			return net.DefaultResolver.LookupNetIP(ctx, "ip", h)
		}
	}
	if n.Dial == nil {
		n.Dial = func(ctx context.Context, d *net.Dialer, network, addr string) (net.Conn, error) {
			return d.DialContext(ctx, network, addr)
		}
	}
	r := &Route{network: n, profile: p, secret: secret}
	if p.Type == "system" {
		env := httpproxy.FromEnvironment()
		// ProxyFunc silently ignores malformed environment URLs. Never turn
		// a configured but invalid proxy into an unproxied request.
		for _, value := range []string{env.HTTPProxy, env.HTTPSProxy} {
			if value == "" {
				continue
			}
			if !strings.Contains(value, "://") {
				value = "http://" + value
			}
			u, err := url.Parse(value)
			if err != nil || u.Hostname() == "" || u.Path != "" && u.Path != "/" || u.RawQuery != "" || u.Fragment != "" {
				return nil, errProfile
			}
		}
		r.system = env.ProxyFunc()
	}
	r.plain = r.transport("http")
	r.secure = r.transport("https")
	return r, nil
}

func (r *Route) transport(scheme string) *http.Transport {
	return &http.Transport{
		DialContext:         func(ctx context.Context, _, addr string) (net.Conn, error) { return r.connect(ctx, scheme, addr) },
		TLSHandshakeTimeout: 10 * time.Second, ResponseHeaderTimeout: 30 * time.Second,
		IdleConnTimeout: 60 * time.Second, MaxIdleConns: 32, MaxIdleConnsPerHost: 8,
		MaxResponseHeaderBytes: 1 << 20, ForceAttemptHTTP2: true,
	}
}

func (r *Route) Close() { r.plain.CloseIdleConnections(); r.secure.CloseIdleConnections() }

func (r *Route) RoundTrip(req *http.Request) (*http.Response, error) {
	if checkURL(req.URL) != nil || req.Host != "" && !strings.EqualFold(req.Host, req.URL.Host) || req.Method == http.MethodConnect || req.Header.Get("Proxy-Authorization") != "" {
		if req.Body != nil {
			req.Body.Close()
		}
		return nil, errDenied
	}
	if req.URL.Scheme == "https" {
		return r.secure.RoundTrip(req)
	}
	return r.plain.RoundTrip(req)
}

func (r *Route) Client(jar http.CookieJar) *http.Client {
	return &http.Client{Transport: r, Jar: jar, CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) >= 10 || checkURL(req.URL) != nil {
			return errDenied
		}
		req.Header.Del("Referer")
		prev := via[len(via)-1].URL
		if req.URL.Scheme != prev.Scheme || !strings.EqualFold(req.URL.Host, prev.Host) {
			req.Header.Del("Authorization")
			req.Header.Del("Cookie")
			req.Header.Del("Cookie2")
		}
		return nil
	}}
}

// The only endpoints exempt from public-address checks are administrator-
// supplied proxy endpoints. They are never selected by the origin.
func (r *Route) endpoint(ctx context.Context, ip netip.Addr, port string) (net.Conn, error) {
	ip = ip.Unmap()
	d := net.Dialer{Timeout: 8 * time.Second}
	if name := r.profile.Interface; name != "" {
		iface, err := net.InterfaceByName(name)
		if err != nil || iface.Flags&net.FlagUp == 0 {
			return nil, errUnavailable
		}
		list, err := iface.Addrs()
		if err != nil {
			return nil, errUnavailable
		}
		for _, a := range list {
			local, _, err := net.ParseCIDR(a.String())
			if err != nil || (local.To4() != nil) != ip.Is4() || local.IsUnspecified() || local.IsLinkLocalUnicast() {
				continue
			}
			d.LocalAddr = &net.TCPAddr{IP: local}
			break
		}
		if d.LocalAddr == nil {
			return nil, errUnavailable
		}
	}
	return r.network.Dial(ctx, &d, "tcp", net.JoinHostPort(ip.String(), port))
}

func (r *Route) outbound(scheme, addr string) (Profile, string, error) {
	p := r.profile
	if r.system == nil {
		return p, r.secret, nil
	}
	u, err := r.system(&url.URL{Scheme: scheme, Host: addr})
	if err != nil {
		return Profile{}, "", errUnavailable
	}
	if u == nil {
		return Profile{Type: "direct"}, "", nil
	}
	port := u.Port()
	if port == "" {
		switch u.Scheme {
		case "http":
			port = "80"
		case "https":
			port = "443"
		case "socks5", "socks5h":
			port = "1080"
		}
	}
	exit := Profile{Type: u.Scheme, Address: net.JoinHostPort(u.Hostname(), port), TrustedRemoteDNS: u.Scheme == "socks5h" && p.TrustedRemoteDNS}
	if exit.validate() != nil || u.Scheme == "system" || u.Scheme == "direct" {
		return Profile{}, "", errUnavailable
	}
	var secret string
	if u.User != nil {
		password, _ := u.User.Password()
		secret = u.User.Username() + ":" + password
	}
	return exit, secret, nil
}

func (r *Route) connect(ctx context.Context, scheme, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil || !validPort(port) {
		return nil, errDenied
	}
	host, err = destination(host)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	p, secret, err := r.outbound(scheme, net.JoinHostPort(host, port))
	if err != nil {
		return nil, err
	}
	if p.Type == "socks5h" {
		return r.tunnel(ctx, p, secret, net.JoinHostPort(host, port))
	}
	ips, err := r.addresses(ctx, host, true)
	if err != nil {
		return nil, err
	}
	for _, ip := range ips {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		var conn net.Conn
		if p.Type == "direct" {
			conn, err = r.endpoint(ctx, ip, port)
		} else {
			conn, err = r.tunnel(ctx, p, secret, net.JoinHostPort(ip.Unmap().String(), port))
		}
		if err == nil {
			return conn, nil
		}
	}
	return nil, errUnavailable
}

func (r *Route) proxyConn(ctx context.Context, addr string) (net.Conn, error) {
	host, port, _ := net.SplitHostPort(addr)
	host, err := hostname(host)
	if err != nil {
		return nil, errUnavailable
	}
	ips, err := r.addresses(ctx, host, false)
	if err != nil {
		return nil, err
	}
	for _, ip := range ips {
		if conn, err := r.endpoint(ctx, ip, port); err == nil {
			return conn, nil
		}
	}
	return nil, errUnavailable
}

type proxyDialer struct{ route *Route }

func (d proxyDialer) Dial(_, addr string) (net.Conn, error) {
	return d.route.proxyConn(context.Background(), addr)
}
func (d proxyDialer) DialContext(ctx context.Context, _, addr string) (net.Conn, error) {
	return d.route.proxyConn(ctx, addr)
}

func (r *Route) tunnel(ctx context.Context, p Profile, secret, target string) (net.Conn, error) {
	if p.Type == "socks5" || p.Type == "socks5h" {
		var auth *proxy.Auth
		if secret != "" {
			user, pass, _ := strings.Cut(secret, ":")
			auth = &proxy.Auth{User: user, Password: pass}
		}
		d, err := proxy.SOCKS5("tcp", p.Address, auth, proxyDialer{r})
		if err != nil {
			return nil, errUnavailable
		}
		c, err := d.(proxy.ContextDialer).DialContext(ctx, "tcp", target)
		if err != nil {
			return nil, errUnavailable
		}
		return c, nil
	}
	// CONNECT a validated literal even for plain HTTP. Passing the hostname
	// to a forwarding proxy would let it resolve a second, private address.
	raw, err := r.proxyConn(ctx, p.Address)
	if err != nil {
		return nil, err
	}
	stop := context.AfterFunc(ctx, func() { raw.Close() })
	defer stop()
	conn := raw
	if p.Type == "https" {
		host, _, _ := net.SplitHostPort(p.Address)
		host, _ = hostname(host)
		conn = tls.Client(raw, &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12})
	}
	req := &http.Request{Method: http.MethodConnect, URL: &url.URL{Opaque: target}, Host: target, Header: make(http.Header)}
	if secret != "" {
		req.Header.Set("Proxy-Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(secret)))
	}
	if req.Write(conn) != nil {
		raw.Close()
		return nil, errUnavailable
	}
	reader := bufio.NewReader(io.LimitReader(conn, 64<<10))
	resp, err := http.ReadResponse(reader, req)
	if err != nil || resp.StatusCode != http.StatusOK || reader.Buffered() != 0 {
		raw.Close()
		return nil, errUnavailable
	}
	return conn, nil
}
