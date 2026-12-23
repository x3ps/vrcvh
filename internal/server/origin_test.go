package server

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestOriginBoundary(t *testing.T) {
	s := new(Server)
	s.C.Server.PublicURL = "https://videos.example"
	s.C.Server.TrustedProxies = []string{"10.0.0.1/32"}
	h := s.guard("127.0.0.1:17654", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.RemoteAddr == "127.0.0.1:1" && r.Header.Get("X-Forwarded-Proto") != "" {
			t.Error("spoofed forwarding header")
		}
		w.WriteHeader(204)
	}))
	for _, tc := range []struct {
		host, addr, proto string
		code              int
	}{
		{"127.0.0.1:17654", "127.0.0.1:1", "https", 204},
		{"attacker.example:17654", "127.0.0.1:1", "", 403},
		{"videos.example", "10.0.0.2:1", "https", 403},
		{"videos.example", "10.0.0.1:1", "http", 403},
		{"videos.example", "10.0.0.1:1", "https", 204},
		{"localhost:17654", "192.0.2.1:1", "", 403},
	} {
		r := httptest.NewRequest("GET", "http://"+tc.host+"/healthz", nil)
		r.RemoteAddr = tc.addr
		r.Header.Set("X-Forwarded-Proto", tc.proto)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != tc.code {
			t.Errorf("%+v: %d", tc, w.Code)
		}
	}
}
