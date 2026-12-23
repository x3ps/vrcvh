package server

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	"vrcvh/internal/config"
)

const (
	launchNonceHeader = "X-VRCVH-Launch-Nonce"
	launchProofHeader = "X-VRCVH-Launch-Proof"
)

var errReadiness = errors.New("local VRCVH readiness check failed")

// StartLocal binds before touching storage. A nil stop on success means an
// existing server proved knowledge of the token. Otherwise call stop once.
func StartLocal(ctx context.Context, c config.Config, token string) (stop func() error, err error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := ValidateToken(token); err != nil {
		return nil, err
	}
	if _, err := c.Server.LocalURL(); err != nil {
		return nil, err
	}
	host, port, _ := net.SplitHostPort(c.Server.Listen)
	if strings.EqualFold(host, "localhost") {
		host = "127.0.0.1"
	}
	addr := net.JoinHostPort(host, port)
	var lc net.ListenConfig
	l, err := lc.Listen(ctx, "tcp", addr)
	if err != nil {
		return nil, checkLocal(ctx, addr, token)
	}
	if err := ctx.Err(); err != nil {
		return nil, errors.Join(err, l.Close())
	}
	s, err := New(c, token)
	if err != nil {
		return nil, errors.Join(err, l.Close())
	}
	if err = ctx.Err(); err == nil {
		err = s.startWorkers()
	}
	if err == nil {
		err = ctx.Err()
	}
	if err != nil {
		return nil, errors.Join(err, l.Close(), s.Close())
	}

	serveCtx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() {
		done <- errors.Join(s.serveListener(serveCtx, l), s.Close())
	}()
	stop = func() error {
		cancel()
		return <-done
	}
	if err := checkLocal(ctx, addr, token); err != nil {
		return nil, errors.Join(err, stop())
	}
	return stop, nil
}

func launchProof(key [sha256.Size]byte, nonce []byte) []byte {
	mac := hmac.New(sha256.New, key[:])
	mac.Write([]byte("vrcvh:launch:ready:v1\x00"))
	mac.Write(nonce)
	return mac.Sum(nil)
}

func launchHeader(h http.Header, name string) []byte {
	values := h.Values(name)
	if len(values) != 1 || len(values[0]) != 2*sha256.Size {
		return nil
	}
	data, err := hex.DecodeString(values[0])
	if err != nil {
		return nil
	}
	return data
}

func (s *Server) health(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		if nonce := launchHeader(r.Header, launchNonceHeader); nonce != nil {
			w.Header().Set(launchProofHeader, hex.EncodeToString(launchProof(s.tokenHash, nonce)))
		}
	}
	io.WriteString(w, "ready\n")
}

// Never send the bearer to an unknown listener or follow its redirects.
func checkLocal(ctx context.Context, addr, token string) error {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	var nonce [sha256.Size]byte
	rand.Read(nonce[:])
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+addr+"/healthz", nil)
	if err != nil {
		return errReadiness
	}
	req.Header.Set(launchNonceHeader, hex.EncodeToString(nonce[:]))
	tr := &http.Transport{Proxy: nil, DisableKeepAlives: true, MaxResponseHeaderBytes: 8192, DisableCompression: true}
	resp, err := tr.RoundTrip(req)
	if err != nil {
		return errReadiness
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return errReadiness
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 7))
	if err != nil || string(body) != "ready\n" {
		return errReadiness
	}
	proof := launchHeader(resp.Header, launchProofHeader)
	if !hmac.Equal(proof, launchProof(sha256.Sum256([]byte(token)), nonce[:])) {
		return errReadiness
	}
	return nil
}
