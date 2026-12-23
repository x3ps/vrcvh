package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"

	"golang.org/x/net/idna"
)

var (
	errBase     = errors.New("expected an HTTPS server origin or loopback HTTP origin")
	errResponse = errors.New("invalid API response")
	errConnect  = errors.New("API connection refused or timed out")
)

func ValidateBase(base string) error {
	u, err := endpoint(base)
	if err != nil || (u.Path != "" && u.EscapedPath() != "/") || u.RawQuery != "" || u.ForceQuery {
		return errBase
	}
	return nil
}

func endpoint(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User != nil || strings.ContainsAny(raw, "#\\\r\n\t ") || strings.HasSuffix(u.Host, ":") {
		return nil, errBase
	}
	if port := u.Port(); port != "" {
		if n, err := strconv.ParseUint(port, 10, 16); err != nil || n == 0 {
			return nil, errBase
		}
	}
	host := u.Hostname()
	ip, err := netip.ParseAddr(host)
	if err != nil {
		if _, err := idna.Lookup.ToASCII(host); err != nil || strings.ContainsAny(u.Host, "[]") {
			return nil, errBase
		}
	} else if ip.Zone() != "" || ip.Is6() != strings.HasPrefix(u.Host, "[") {
		return nil, errBase
	}
	if u.Scheme != "https" && !(u.Scheme == "http" && (ip.IsLoopback() || strings.EqualFold(host, "localhost"))) {
		return nil, errBase
	}
	return u, nil
}

type Client struct {
	base      string
	token     string
	transport *http.Transport
}

// New binds credentials to one origin. Timeout applies to establishing a
// connection; request and streaming deadlines belong to the caller's context.
func New(base, token string, timeout time.Duration) (*Client, error) {
	if err := ValidateBase(base); err != nil {
		return nil, err
	}
	for _, c := range token {
		if c <= ' ' || c >= 127 {
			return nil, errors.New("invalid API token")
		}
	}
	if timeout < 0 {
		return nil, errors.New("invalid connection timeout")
	}
	if timeout == 0 {
		timeout = 3 * time.Second
	}
	dialer := net.Dialer{Timeout: timeout}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	// Never forward a plaintext local bearer token to an environment proxy.
	tr.Proxy = nil
	tr.TLSHandshakeTimeout = timeout
	tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, _ := net.SplitHostPort(addr)
		if strings.EqualFold(host, "localhost") {
			// Do not depend on the resolver mapping localhost to loopback.
			addr = net.JoinHostPort("127.0.0.1", port)
		}
		conn, err := dialer.DialContext(ctx, network, addr)
		var ne net.Error
		if errors.Is(err, refused) || (errors.As(err, &ne) && ne.Timeout()) {
			return nil, errConnect
		}
		return conn, err
	}
	return &Client{base: strings.TrimSuffix(base, "/") + "/api/v1", token: token, transport: tr}, nil
}

// CanFailover only applies before returning a playback URL. In particular,
// credential failures, invalid certificates and response timeouts are final.
func CanFailover(err error) bool {
	var e *Error
	return errors.Is(err, errConnect) || (errors.As(err, &e) && e.Status == 503 && e.Code != "credentials_required")
}

// Open streams an API operation. The caller must close a successful response.
func (c *Client) Open(ctx context.Context, method, route string, body io.Reader, contentType string) (*http.Response, error) {
	return c.open(ctx, method, route, body, contentType, nil)
}

func (c *Client) open(ctx context.Context, method, route string, body io.Reader, contentType string, upload *ImportRequest) (*http.Response, error) {
	u, err := url.ParseRequestURI(route)
	if err != nil || !strings.HasPrefix(route, "/") || strings.ContainsAny(route, "#\\\r\n") || strings.Contains(u.Path, "\\") || path.Clean(u.Path) != u.Path {
		return nil, errors.New("invalid API path")
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+route, body)
	if err != nil {
		return nil, errors.New("invalid API request")
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if upload != nil {
		if upload.URL != "" {
			req.Header.Set("X-Source-URL", upload.URL)
		}
		if upload.SHA256 != "" {
			req.Header.Set("X-Content-SHA256", upload.SHA256)
		}
		if body != nil {
			req.ContentLength = upload.Size
		}
	}
	// A single round trip never follows Location, including same-origin redirects.
	resp, err := c.transport.RoundTrip(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if errors.Is(err, errConnect) {
			return nil, errConnect
		}
		return nil, errors.New("API transport failure; check connectivity and TLS")
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return resp, nil
	}
	defer resp.Body.Close()
	if resp.StatusCode < 400 {
		return nil, errors.New("unexpected API redirect")
	}
	var failure envelope
	err = decode(resp.Body, 64<<10, &failure, false)
	e := failure.Error
	if err != nil || e == nil || e.Code == "" || e.Message == "" || (c.token != "" && (strings.Contains(e.Code, c.token) || strings.Contains(e.Message, c.token))) {
		return nil, Err(resp.StatusCode, "http_error", http.StatusText(resp.StatusCode))
	}
	e.Status = resp.StatusCode
	return nil, e
}

func (c *Client) Do(ctx context.Context, method, route string, body, out any) error {
	var reader io.Reader
	var contentType string
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return errors.New("cannot encode API request")
		}
		reader, contentType = bytes.NewReader(data), "application/json"
	}
	resp, err := c.Open(ctx, method, route, reader, contentType)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if out == nil || resp.StatusCode == http.StatusNoContent {
		return nil
	}
	if err := decode(resp.Body, 32<<20, out, false); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errResponse
	}
	return nil
}

func (c *Client) Resolve(ctx context.Context, in ResolveRequest) (Resolution, error) {
	var result Resolution
	if err := c.Do(ctx, http.MethodPost, "/resolve", in, &result); err != nil {
		return Resolution{}, err
	}
	// The public playback origin can differ from this server's API origin.
	u, err := endpoint(result.PlaybackURL)
	if err != nil || !strings.HasPrefix(u.Path, "/stream/") || path.Clean(u.Path) != u.Path || result.SessionID == "" || result.ExpiresAt.IsZero() {
		return Resolution{}, errResponse
	}
	return result, nil
}
