package server

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"io"
	"log"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"vrcvh/internal/api"
	"vrcvh/internal/bandwidth"
	"vrcvh/internal/config"
	"vrcvh/internal/credentials"
	"vrcvh/internal/egress"
	"vrcvh/internal/jobs"
	"vrcvh/internal/library"
	"vrcvh/internal/media"
	"vrcvh/internal/resolver"
	"vrcvh/internal/store"
)

type Server struct {
	budget      struct{ total, reserve, index time.Duration }
	logger      *slog.Logger
	media       *media.Engine
	pool        pool
	library     *library.Library
	queue       *jobs.Queue
	bandwidth   *bandwidth.Manager
	resolver    *resolver.Resolver
	newRoute    func(egress.Profile, string) (*egress.Route, error)
	tokenHash   [sha256.Size]byte
	policy      policy
	Credentials *credentials.Service
	C           config.Config
	DB          *store.Store
	Mux         *http.ServeMux
}

var bearerToken = regexp.MustCompile(`^[A-Za-z0-9._~+/-]+=*$`)

func ValidateToken(token string) error {
	if len(token) < 32 || len(token) > 512 || !bearerToken.MatchString(token) {
		return errors.New("missing or invalid VRCVH_TOKEN")
	}
	return nil
}

func New(c config.Config, token string) (*Server, error) {
	if err := ValidateToken(token); err != nil {
		return nil, err
	}
	p, err := preparePolicy(c)
	if err != nil {
		return nil, err
	}
	if err := store.CheckLegacy(filepath.Join(c.Storage.Cache, "vrcvh-videos"), filepath.Join(c.Storage.Temp, "vrcvh-sessions")); err != nil {
		return nil, err
	}
	db, err := store.Open(c.Storage.Data)
	if err != nil {
		return nil, err
	}
	creds, err := credentials.New(db.DB, c)
	if err != nil {
		db.Close()
		return nil, err
	}
	s := &Server{
		C: c, DB: db, Credentials: creds, Mux: http.NewServeMux(),
		tokenHash: sha256.Sum256([]byte(token)), policy: p, newRoute: egress.New,
	}
	s.budget.total, s.budget.reserve, s.budget.index = resolveTimeout, fallbackReserve, indexTimeout
	s.Mux.HandleFunc("GET /healthz", s.health)
	s.resolver = resolver.New(c.Tools, s.workDir())
	s.media = media.New(c.Tools, c.Settings)
	s.handle("POST /inspect", s.inspect)
	s.administration()
	s.setupLogging()
	if err := s.storage(); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}
func (s *Server) Close() error {
	err := s.stopWorkers()
	s.resolver.Close()
	return errors.Join(err, s.DB.Close())
}

type handler func(http.ResponseWriter, *http.Request) error

func (s *Server) authorized(r *http.Request) bool {
	headers := r.Header.Values("Authorization")
	if len(headers) != 1 {
		return false
	}
	scheme, token, ok := strings.Cut(headers[0], " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return false
	}
	hash := sha256.Sum256([]byte(token))
	return subtle.ConstantTimeCompare(hash[:], s.tokenHash[:]) == 1
}

func (s *Server) handle(pattern string, h handler) {
	method, path, _ := strings.Cut(pattern, " ")
	s.Mux.HandleFunc(method+" /api/v1"+path, func(w http.ResponseWriter, r *http.Request) {
		var err error
		if !s.authorized(r) {
			w.Header().Set("WWW-Authenticate", "Bearer")
			err = api.Err(401, "unauthorized", "authentication required")
		} else {
			err = h(w, r)
		}
		if err != nil && r.Context().Err() == context.Canceled {
			s.logger.Warn("client disconnected", "operation", pattern)
			return
		}
		if err != nil || r.Method != "GET" && r.Method != "HEAD" {
			s.logAction(pattern, err)
		}
		if err != nil {
			api.Fail(w, err)
		}
	})
}
func (s *Server) guard(listen string, h http.Handler) http.Handler {
	public, _ := url.Parse(s.C.Server.PublicURL)
	bind, port, _ := net.SplitHostPort(listen)
	bindIP, _ := netip.ParseAddr(bind)
	var proxies []netip.Prefix
	for _, entry := range s.C.Server.TrustedProxies {
		if p, err := netip.ParsePrefix(entry); err == nil {
			proxies = append(proxies, p)
		} else if ip, err := netip.ParseAddr(entry); err == nil {
			proxies = append(proxies, netip.PrefixFrom(ip, ip.BitLen()))
		}
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "private, no-store")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		addr, err := netip.ParseAddrPort(r.RemoteAddr)
		ip := addr.Addr().Unmap()
		trusted := false
		for _, p := range proxies {
			if p.Contains(ip) {
				trusted = true
				break
			}
		}
		localHost, localPort, _ := net.SplitHostPort(r.Host)
		local := ip.IsLoopback() && localPort == port && (strings.EqualFold(localHost, "localhost") || localHost == "127.0.0.1" || localHost == "::1" || bindIP.IsLoopback() && localHost == bind)
		secure := trusted && strings.EqualFold(r.Host, public.Host) && public.Scheme == "https" && r.Header.Get("X-Forwarded-Proto") == "https"
		if err != nil || (!local && !secure) {
			api.Fail(w, api.Err(403, "invalid_origin", "untrusted host or transport"))
			return
		}
		if !secure {
			r.Header.Del("X-Forwarded-Proto")
			r.Header.Del("X-Forwarded-For")
		}
		if !local || secure {
			r.Header.Del(launchNonceHeader)
		}
		h.ServeHTTP(w, r)
	})
}
func (s *Server) Handler() http.Handler { return s.guard(s.C.Server.Listen, s.Mux) }
func (s *Server) Serve(ctx context.Context) error {
	if err := s.startWorkers(); err != nil {
		return err
	}
	l, err := net.Listen("tcp", s.C.Server.Listen)
	if err != nil {
		return err
	}
	return s.serveListener(ctx, l)
}

func (s *Server) serveListener(ctx context.Context, l net.Listener) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	srv := &http.Server{
		Handler: s.Handler(), ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 90 * time.Second,
		MaxHeaderBytes: 32768, ErrorLog: log.New(io.Discard, "", 0),
		BaseContext: func(net.Listener) context.Context { return ctx },
	}
	done := make(chan error, 1)
	go func() { done <- srv.Serve(l) }()
	var err error
	select {
	case <-ctx.Done():
	case err = <-done:
		done = nil
	}
	cancel()
	stop, finish := context.WithTimeout(context.Background(), 10*time.Second)
	defer finish()
	shutdownErr := srv.Shutdown(stop)
	if shutdownErr != nil {
		shutdownErr = errors.Join(shutdownErr, srv.Close())
	}
	if done != nil {
		err = <-done
	}
	if errors.Is(err, http.ErrServerClosed) {
		err = nil
	}
	return errors.Join(err, shutdownErr)
}
func (s *Server) PrepareStorage() error {
	for _, dir := range []string{s.C.Storage.Cache, s.C.Storage.Temp} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			return err
		}
	}
	return nil
}
