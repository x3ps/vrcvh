package server

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"vrcvh/internal/config"
)

func launchAddress(t *testing.T, addr string) string {
	t.Helper()
	l, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().String()
}

func TestLaunchHealth(t *testing.T) {
	c := fixtureConfig(t, t.TempDir(), "[server]\npublic_url='https://videos.example'\ntrusted_proxies=['10.0.0.1']")
	s, err := New(c, fixtureToken)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	h := s.Handler()
	nonce := strings.Repeat("ab", 32)
	for _, tc := range []struct {
		method string
		values []string
		proxy  bool
		proof  bool
	}{
		{"GET", nil, false, false}, {"HEAD", []string{nonce}, false, false},
		{"GET", []string{nonce[:62]}, false, false}, {"GET", []string{nonce + "00"}, false, false},
		{"GET", []string{strings.Repeat("z", 64)}, false, false}, {"GET", []string{nonce, nonce}, false, false},
		{"GET", []string{nonce}, true, false}, {"GET", []string{nonce}, false, true},
		{"GET", []string{strings.Repeat("CE", 32)}, false, true},
	} {
		r := httptest.NewRequest(tc.method, "http://"+c.Server.Listen+"/healthz", nil)
		r.RemoteAddr = "127.0.0.1:1234"
		if tc.proxy {
			r.Host, r.RemoteAddr = "videos.example", "10.0.0.1:1234"
			r.Header.Set("X-Forwarded-Proto", "https")
		}
		for _, v := range tc.values {
			r.Header.Add("X-VRCVH-Launch-Nonce", v)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != 200 || tc.method == "GET" && w.Body.String() != "ready\n" {
			t.Fatalf("changed health response: %d", w.Code)
		}
		got := w.Header().Values("X-VRCVH-Launch-Proof")
		if !tc.proof {
			if len(got) != 0 {
				t.Fatalf("unexpected proof: %+v", tc)
			}
			continue
		}
		key := sha256.Sum256([]byte(fixtureToken))
		mac := hmac.New(sha256.New, key[:])
		raw, _ := hex.DecodeString(tc.values[0])
		mac.Write(append([]byte("vrcvh:launch:ready:v1\x00"), raw...))
		if len(got) != 1 || got[0] != hex.EncodeToString(mac.Sum(nil)) {
			t.Fatal("wrong launch proof")
		}
	}
}

func TestLaunchReuseService(t *testing.T) {
	addr := launchAddress(t, "127.0.0.1:0")
	c := fixtureConfig(t, t.TempDir(), "[server]\nlisten='"+addr+"'")
	s, err := New(c, fixtureToken)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- s.Serve(ctx) }()
	defer func() {
		cancel()
		if err := errors.Join(<-done, s.Close()); err != nil {
			t.Error(err)
		}
	}()
	ready, finish := context.WithTimeout(ctx, 3*time.Second)
	defer finish()
	for checkLocal(ready, addr, fixtureToken) != nil {
		select {
		case <-ready.Done():
			t.Fatal("service not ready")
		case <-time.After(5 * time.Millisecond):
		}
	}
	other := fixtureConfig(t, t.TempDir(), "[server]\nlisten='"+strings.Replace(addr, "127.0.0.1", "localhost", 1)+"'")
	if stop, err := StartLocal(ctx, other, fixtureToken); err != nil || stop != nil {
		t.Fatal("did not reuse service", err)
	}
	if stop, err := StartLocal(ctx, other, fixtureToken+"wrong"); err != errReadiness || stop != nil {
		t.Fatal("accepted different service token")
	}
	if err := checkLocal(ctx, addr, fixtureToken); err != nil {
		t.Fatal("service no longer available")
	}
	assertNoLaunchStorage(t, other)
}

func assertNoLaunchStorage(t *testing.T, c config.Config) {
	t.Helper()
	for _, path := range []string{c.Storage.Data, c.Storage.KeyFile} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatal("touched unrelated storage")
		}
	}
}

func TestLaunchUnknownListener(t *testing.T) {
	for _, mode := range []string{"plain", "replay", "duplicate", "redirect", "hang", "extra body", "oversized header"} {
		t.Run(mode, func(t *testing.T) {
			var calls atomic.Int32
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if r.Method != "GET" || r.RequestURI != "/healthz" || r.Header.Get("Authorization") != "" ||
					r.Header.Get("Cookie") != "" || strings.Contains(fmt.Sprint(r.Header), fixtureToken) {
					t.Error("unexpected request or leaked credentials")
				}
				nonce := launchHeader(r.Header, launchNonceHeader)
				if nonce == nil {
					t.Error("missing challenge")
					return
				}
				if mode == "replay" {
					nonce[0] ^= 1
				}
				proof := hex.EncodeToString(launchProof(sha256.Sum256([]byte(fixtureToken)), nonce))
				if mode != "plain" {
					w.Header().Set(launchProofHeader, proof)
				}
				switch mode {
				case "duplicate":
					w.Header().Add(launchProofHeader, proof)
				case "redirect":
					w.Header().Set("Location", "/redirected")
					w.WriteHeader(302)
				case "hang":
					w.(http.Flusher).Flush()
					<-r.Context().Done()
					return
				case "oversized header":
					w.Header().Set("X-Padding", strings.Repeat("a", 9000))
				}
				io.WriteString(w, "ready\n")
				if mode == "extra body" {
					io.WriteString(w, fixtureToken)
				}
			}))
			defer ts.Close()
			c := fixtureConfig(t, t.TempDir(), "[server]\nlisten='"+ts.Listener.Addr().String()+"'")
			ctx := t.Context()
			if mode == "hang" {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, 250*time.Millisecond)
				defer cancel()
			}
			stop, err := StartLocal(ctx, c, fixtureToken)
			if stop != nil || err == nil || err.Error() != "local VRCVH readiness check failed" || calls.Load() != 1 {
				t.Fatal("unexpected reuse, diagnostic or request count")
			}
			assertNoLaunchStorage(t, c)
		})
	}
}

func TestLaunchBindAndStorage(t *testing.T) {
	c := fixtureConfig(t, t.TempDir(), "")
	c.Server.Listen = "0.0.0.0:17654"
	if stop, err := StartLocal(t.Context(), c, fixtureToken); err == nil || stop != nil {
		t.Fatal("accepted external listener")
	}
	assertNoLaunchStorage(t, c)
	addr := launchAddress(t, "127.0.0.1:0")
	c.Server.Listen = strings.Replace(addr, "127.0.0.1", "localhost", 1)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if stop, err := StartLocal(ctx, c, fixtureToken); err != context.Canceled || stop != nil {
		t.Fatal("started after cancellation")
	}
	if stop, err := StartLocal(t.Context(), c, "short"); err == nil || stop != nil {
		t.Fatal("accepted invalid token")
	}
	assertNoLaunchStorage(t, c)
	stop, err := StartLocal(t.Context(), c, fixtureToken)
	if err != nil || stop == nil {
		t.Fatal("failed to bind localhost", err)
	}
	defer func() {
		if err := stop(); err != nil {
			t.Error(err)
		}
	}()
	c.Server.Listen = launchAddress(t, "127.0.0.1:0")
	if second, err := StartLocal(t.Context(), c, fixtureToken); err == nil || second != nil {
		t.Fatal("mistook locked data for a running server")
	}
	launchAddress(t, c.Server.Listen)
	if err := checkLocal(t.Context(), addr, fixtureToken); err != nil {
		t.Fatal(err)
	}
	legacy := fixtureConfig(t, t.TempDir(), "")
	legacy.Server.Listen = c.Server.Listen
	if err := os.MkdirAll(filepath.Join(legacy.Storage.Temp, "vrcvh-sessions"), 0700); err != nil {
		t.Fatal(err)
	}
	if second, err := StartLocal(t.Context(), legacy, fixtureToken); err == nil || second != nil {
		t.Fatal("accepted legacy storage")
	}
	launchAddress(t, legacy.Server.Listen)
}

func TestLaunchIPv6(t *testing.T) {
	l, err := net.Listen("tcp6", "[::1]:0")
	if err != nil {
		t.Skip("IPv6 loopback unavailable")
	}
	addr := l.Addr().String()
	l.Close()
	c := fixtureConfig(t, t.TempDir(), "[server]\nlisten='"+addr+"'")
	stop, err := StartLocal(t.Context(), c, fixtureToken)
	if err != nil || stop == nil {
		t.Fatal("failed to bind IPv6", err)
	}
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	launchAddress(t, addr)
}
