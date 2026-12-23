package server

import (
	"errors"
	"net/http"
	"strings"
	"vrcvh/internal/api"
	"vrcvh/internal/jobs"
	"vrcvh/internal/rules"
)

func (s *Server) jobRoutes() {
	s.handle("POST /jobs", s.add)
	s.handle("GET /jobs", func(w http.ResponseWriter, r *http.Request) error {
		all, err := s.queue.List()
		if err != nil {
			return err
		}
		n, cursor := api.PageParams(r)
		start := 0
		if cursor != "" {
			for start < len(all) && all[start].ID != cursor {
				start++
			}
			start = min(start+1, len(all))
		}
		all = all[start:]
		page := api.Page[jobs.Job]{Items: all}
		if len(all) > n {
			page.Items = all[:n]
			page.NextCursor = all[n-1].ID
		}
		api.JSON(w, 200, page)
		return nil
	})
	s.handle("GET /jobs/{id}", func(w http.ResponseWriter, r *http.Request) error {
		v, err := s.queue.Get(r.PathValue("id"))
		if err != nil {
			return err
		}
		api.JSON(w, 200, v)
		return nil
	})
	s.handle("POST /jobs/{id}/cancel", func(w http.ResponseWriter, r *http.Request) error {
		if err := s.queue.Cancel(r.PathValue("id")); err != nil {
			return err
		}
		api.JSON(w, 200, map[string]string{"state": "cancelled"})
		return nil
	})
	for _, action := range []string{"pause", "resume"} {
		s.handle("POST /jobs/"+action, func(w http.ResponseWriter, r *http.Request) error {
			paused := action == "pause"
			if err := s.queue.Pause(paused); err != nil {
				return err
			}
			s.bandwidth.Pause(paused)
			api.JSON(w, 200, map[string]bool{"paused": paused})
			return nil
		})
	}
}

type addRequest struct {
	URL      string `json:"url"`
	Quality  string `json:"quality"`
	Pin      bool   `json:"pin"`
	Playlist bool   `json:"playlist"`
	Items    string `json:"items"`
	DryRun   bool   `json:"dry_run"`
}
type addResult struct {
	Index int    `json:"index"`
	State string `json:"state"`
	ID    string `json:"id,omitempty"`
	Error string `json:"error,omitempty"`
}

func (s *Server) add(w http.ResponseWriter, r *http.Request) error {
	var in addRequest
	if err := api.Decode(r, &in); err != nil {
		return err
	}
	if s.C.Settings.Get("cache.mode") == "temporary" {
		return persistenceDisabled()
	}
	urls := []string{in.URL}
	if in.Playlist {
		p, err := s.plan(rules.Input{URL: in.URL, Client: "cli", Player: "unity"})
		if err != nil {
			return err
		}
		if !s.persistent(p, true) {
			return persistenceDisabled()
		}
		if in.Items == "" {
			in.Items = "1-50"
		}
		_, urls, err = s.extract(r.Context(), p, in.Items)
		if err != nil {
			return err
		}
	}
	results := make([]addResult, 0, len(urls))
	seen := map[string]bool{}
	for i, raw := range urls {
		if err := r.Context().Err(); err != nil {
			return err
		}
		item, err := s.enqueue(raw, in, seen)
		item.Index = i + 1
		if err != nil {
			if !in.Playlist {
				return err
			}
			item.State = "failed"
			item.Error = "unavailable"
			var problem *api.Error
			if errors.As(err, &problem) {
				item.Error = problem.Code
			}
		}
		results = append(results, item)
	}
	api.JSON(w, 200, api.Page[addResult]{Items: results})
	return nil
}
func (s *Server) enqueue(raw string, in addRequest, seen map[string]bool) (addResult, error) {
	var out addResult
	p, err := s.plan(rules.Input{URL: raw, Player: "unity", Client: "cli"})
	if err != nil {
		return out, err
	}
	if !s.persistent(p, true) {
		return out, persistenceDisabled()
	}
	key := p.Decision.URL
	if known := videoIdentity(rules.Known(key)); known != "" {
		key = known
	}
	key = p.Selection.Scope + ":" + key
	if seen[key] {
		out.State = "duplicate"
		return out, nil
	}
	seen[key] = true
	q := in.Quality
	if p.Decision.Quality != "" {
		q = p.Decision.Quality
	}
	if q == "" {
		q = s.C.Settings.Get("quality.default")
	}
	if !s.policy.hasQuality(q) {
		return out, api.Err(400, "invalid_quality", "unknown quality profile")
	}
	cached, err := s.cached(p)
	if err != nil {
		return out, err
	}
	for _, v := range cached {
		if v.State == "ready" && (v.Quality == q || v.Imported) {
			if in.Pin && !in.DryRun {
				if err = s.library.Pin(v.ID, true); err != nil {
					return out, err
				}
			}
			out.ID = v.ID
			out.State = "ready"
			return out, nil
		}
	}
	if p.Decision.Action == "serve_local" || p.Decision.Action == "cache_only" {
		return out, missing()
	}
	if in.DryRun {
		out.State = "eligible"
		return out, nil
	}
	if err = s.library.Reserve(1); err != nil {
		return out, err
	}
	j, err := s.queue.Add(p.Selection.Scope, strings.TrimSpace(raw), q, in.Pin, false)
	if err != nil {
		return out, err
	}
	out.State = j.State
	out.ID = j.ID
	return out, nil
}
