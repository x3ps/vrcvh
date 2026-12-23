package egress

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"io"
	"log"
	"net"
	"net/http"
	"strings"
	"time"
)

// Proxy creates a separate authenticated endpoint for one extractor job.
// Closing it also tears down hijacked tunnels (not closed by Server.Close).
func (r *Route) Proxy(parent context.Context) (string, func(), error) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return "", nil, errUnavailable
	}
	ctx, cancel := context.WithCancel(parent)
	credentials := "job:" + rand.Text()
	want := []byte("Basic " + base64.StdEncoding.EncodeToString([]byte(credentials)))
	server := &http.Server{
		BaseContext: func(net.Listener) context.Context { return ctx },
		ErrorLog:    log.New(io.Discard, "", 0), ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 30 * time.Second, MaxHeaderBytes: 64 << 10,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if subtle.ConstantTimeCompare(want, []byte(req.Header.Get("Proxy-Authorization"))) != 1 {
				w.Header().Set("Proxy-Authenticate", `Basic realm="extractor"`)
				w.WriteHeader(http.StatusProxyAuthRequired)
				return
			}
			if req.Method == http.MethodConnect {
				r.relay(w, req)
				return
			}
			if req.URL.Scheme != "http" || checkURL(req.URL) != nil {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			req.RequestURI = ""
			stripHop(req.Header)
			res, err := r.RoundTrip(req)
			if err != nil {
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			defer res.Body.Close()
			stripHop(res.Header)
			for k, v := range res.Header {
				w.Header()[k] = v
			}
			w.WriteHeader(res.StatusCode)
			if _, err = io.Copy(w, res.Body); err != nil {
				panic(http.ErrAbortHandler)
			}
		}),
	}
	go func() { defer cancel(); _ = server.Serve(ln) }()
	stop := context.AfterFunc(ctx, func() { server.Close() })
	closeProxy := func() { stop(); cancel(); server.Close() }
	return "http://" + credentials + "@" + ln.Addr().String(), closeProxy, nil
}

func stripHop(h http.Header) {
	for _, v := range h.Values("Connection") {
		for token := range strings.SplitSeq(v, ",") {
			h.Del(strings.TrimSpace(token))
		}
	}
	for _, key := range []string{"Connection", "Proxy-Connection", "Keep-Alive", "Proxy-Authenticate", "Proxy-Authorization", "Te", "Trailer", "Transfer-Encoding", "Upgrade"} {
		h.Del(key)
	}
}

func (r *Route) relay(w http.ResponseWriter, req *http.Request) {
	if req.URL.User != nil || req.URL.Host != req.Host || req.ContentLength != 0 || len(req.TransferEncoding) > 0 {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	upstream, err := r.connect(req.Context(), "https", req.Host)
	if err != nil {
		w.WriteHeader(http.StatusBadGateway)
		return
	}
	defer upstream.Close()
	client, rw, err := http.NewResponseController(w).Hijack()
	if err != nil {
		return
	}
	defer client.Close()
	stop := context.AfterFunc(req.Context(), func() { client.Close(); upstream.Close() })
	defer stop()
	if _, err = rw.WriteString("HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil || rw.Flush() != nil {
		return
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = io.Copy(upstream, rw.Reader)
		if half, ok := upstream.(interface{ CloseWrite() error }); ok {
			half.CloseWrite()
		} else {
			upstream.Close()
		}
	}()
	_, _ = io.Copy(client, upstream)
	client.Close()
	upstream.Close()
	<-done
}
