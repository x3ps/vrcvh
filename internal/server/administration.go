package server

import (
	"context"
	"net/http"
	"strings"
	"time"

	"vrcvh/internal/api"
	"vrcvh/internal/bandwidth"
	"vrcvh/internal/library"
	"vrcvh/internal/rules"
)

func (s *Server) administration() {
	s.catalogRoutes()
	s.historyRoutes()
	s.jobRoutes()
	s.handle("POST /videos/{id}/play", s.play)
	s.handle("GET /status", func(w http.ResponseWriter, r *http.Request) error {
		api.JSON(w, 200, s.status())
		return nil
	})
	s.handle("GET /stats", func(w http.ResponseWriter, r *http.Request) error {
		data, err := s.statistics()
		if err != nil {
			return err
		}
		api.JSON(w, 200, map[string]any{"activity": data, "status": s.status()})
		return nil
	})
}

func (s *Server) status() map[string]any {
	p := &s.pool
	p.mu.Lock()
	active := len(p.sessions)
	p.mu.Unlock()
	state := map[string]any{
		"ready": true, "sessions": active, "paused": s.queue.Paused(),
		"mode": s.C.Settings.Get("cache.mode"), "qualities": s.policy.qualities,
		"bandwidth": s.bandwidth.Stats(), "temporary_bytes": p.temporary.Load(),
		"cache_limit": s.C.Settings.Int("cache.max_size"),
	}
	var used int64
	if s.DB.QueryRow(`SELECT coalesce(sum(bytes),0) FROM variants`).Scan(&used) == nil {
		state["cache_bytes"] = used
	}
	return state
}

func (s *Server) play(w http.ResponseWriter, r *http.Request) error {
	v, err := s.video(r.PathValue("id"))
	if err != nil || v.State != "ready" {
		return missing()
	}
	var in struct {
		Quality string `json:"quality"`
	}
	if r.ContentLength != 0 {
		if err = api.Decode(r, &in); err != nil {
			return err
		}
	}
	raw, err := s.original(v)
	if err != nil {
		return missing()
	}
	input := rules.Input{URL: raw, Player: "web", Client: "web", Meta: metadata(v)}
	var d rules.Decision
	if raw != "" {
		d, err = s.decide(input)
		if err != nil {
			return err
		}
	}
	var t *transfer
	if v.Imported && in.Quality == "" {
		t, err = s.hit(r.Context(), v)
	} else {
		candidates := []library.Video{v}
		if v.Alias != "" && in.Quality != "" {
			all, err := s.library.Lookup(v.Alias, []string{v.Scope})
			if err != nil {
				return err
			}
			for _, other := range all {
				if other.ID != v.ID && s.visible(other) {
					candidates = append(candidates, other)
				}
			}
		}
		t, input, err = s.selectCached(r.Context(), sourcePlan{Input: input, Decision: d}, api.ResolveRequest{Player: "web", Quality: in.Quality}, candidates, false, false)
	}
	if err != nil {
		return err
	}
	if t == nil {
		return api.Err(422, "no_compatible_format", "no compatible cached variant")
	}
	res, err := s.issue(r.Context(), t, playback{input: input})
	if err != nil {
		s.release(t)
		return err
	}
	s.record(v, r)
	api.JSON(w, 200, res)
	return nil
}

func (s *Server) sendFile(w http.ResponseWriter, r *http.Request, v library.Video) error {
	if !s.visible(v) || v.State != "ready" {
		return missing()
	}
	t, err := s.hit(r.Context(), v)
	if err != nil {
		return err
	}
	defer s.release(t)
	f, err := s.openVideo(v)
	if err != nil {
		return missing()
	}
	defer f.Close()
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	stop := context.AfterFunc(t.ctx, cancel)
	defer stop()
	out := &limitedWriter{ResponseWriter: w, ctx: ctx, manager: s.bandwidth, flow: bandwidth.Flow{Upload: true, Stream: v.ID}}
	http.ServeContent(out, r, "media."+v.Ext, time.Time{}, f)
	return nil
}
func (s *Server) thumbnailURL(v library.Video) (string, *http.Client, func(), error) {
	raw, err := s.Credentials.Open(v.Metadata, "variant:"+v.Key)
	if err != nil {
		return "", nil, nil, missing()
	}
	source, thumb, ok := strings.Cut(string(raw), "\x00")
	if !ok || thumb == "" {
		return "", nil, nil, missing()
	}
	d, err := s.decide(rules.Input{URL: source, Meta: metadata(v)})
	if err != nil || d.Action == "cache_only" {
		return "", nil, nil, missing()
	}
	p := s.policy.routes[d.Proxy][0]
	route, err := s.newRoute(p, s.policy.secrets[p.Name])
	if err != nil {
		return "", nil, nil, err
	}
	var jar http.CookieJar
	if v.Profile != "" {
		sel, e := s.Credentials.Select(v.Source, d.Cookies)
		if e != nil || sel.Scope != v.Scope {
			route.Close()
			return "", nil, nil, missing()
		}
		jar, e = sel.Jar()
		if e != nil {
			route.Close()
			return "", nil, nil, e
		}
	}
	return thumb, route.Client(jar), func() { route.Close() }, nil
}
