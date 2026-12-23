package server

import (
	"encoding/json"
	"io"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"sync"

	"vrcvh/internal/api"
	"vrcvh/internal/library"
	"vrcvh/internal/rules"
)

func emptyAction(r *http.Request) error {
	if r.ContentLength == 0 {
		return nil
	}
	// Clients can send no payload, JSON null or an empty object.
	d := json.NewDecoder(http.MaxBytesReader(nil, r.Body, 1024))
	d.DisallowUnknownFields()
	if err := d.Decode(&struct{}{}); err != nil {
		return api.Err(400, "invalid_json", "Expected an empty action")
	}
	if _, err := d.Token(); err != io.EOF {
		return api.Err(400, "invalid_json", "Unexpected action payload")
	}
	return nil
}

func (s *Server) catalogRoutes() {
	s.handle("GET /videos", s.listVideos)
	s.handle("GET /videos/{id}", func(w http.ResponseWriter, r *http.Request) error {
		v, err := s.video(r.PathValue("id"))
		if err != nil {
			return err
		}
		api.JSON(w, 200, v)
		return nil
	})
	for action, pin := range map[string]bool{"pin": true, "unpin": false} {
		s.handle("POST /videos/{id}/"+action, func(w http.ResponseWriter, r *http.Request) error {
			if err := emptyAction(r); err != nil {
				return err
			}
			v, err := s.video(r.PathValue("id"))
			if err != nil {
				return err
			}
			if err = s.library.Pin(v.ID, pin); err != nil {
				return err
			}
			v.Pinned = pin
			api.JSON(w, 200, v)
			return nil
		})
	}
	s.handle("POST /videos/remove", s.removeVideo)
	s.handle("DELETE /videos/{id}", s.removeVideo)
	s.handle("POST /videos/prune", func(w http.ResponseWriter, r *http.Request) error {
		var in struct {
			DryRun bool `json:"dry_run"`
		}
		if r.ContentLength != 0 {
			if err := api.Decode(r, &in); err != nil {
				return err
			}
		}
		ids, err := s.library.Prune(in.DryRun)
		if err != nil {
			return err
		}
		api.JSON(w, 200, map[string]any{"dry_run": in.DryRun, "count": len(ids)})
		return nil
	})
	s.handle("GET /videos/{id}/export", func(w http.ResponseWriter, r *http.Request) error {
		v, err := s.video(r.PathValue("id"))
		if err != nil {
			return err
		}
		if v.State != "ready" {
			return api.Err(409, "not_ready", "A ready video is required")
		}
		w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": v.ID + "." + v.Ext}))
		return s.sendFile(w, r, v)
	})
	s.handle("GET /videos/import", s.importPaths)
	s.handle("POST /videos/import", s.importVideo)
	// Serialize on-demand work without retaining a map of old video IDs.
	var locks [32]sync.Mutex
	s.handle("GET /videos/{id}/thumbnail", func(w http.ResponseWriter, r *http.Request) error {
		v, err := s.video(r.PathValue("id"))
		if err != nil {
			return err
		}
		return s.thumbnail(w, r, v, &locks[int(v.ID[0])%len(locks)])
	})
}

func (s *Server) listVideos(w http.ResponseWriter, r *http.Request) error {
	q := r.URL.Query()
	flag := func(name string) bool { return q.Has(name) && q.Get(name) != "false" && q.Get(name) != "0" }
	variants, pinned, partial, imported := flag("variants"), flag("pinned"), flag("partial"), flag("imported")
	source, search := q.Get("source"), strings.ToLower(strings.TrimSpace(q.Get("q")))
	limit, cursor := api.PageParams(r)
	vs, err := s.library.List()
	if err != nil {
		return err
	}
	page := api.Page[library.Video]{Items: []library.Video{}}
	seen := map[[2]string]bool{}
	for _, v := range vs {
		if pinned && !v.Pinned || partial && v.State != "partial" || imported && !v.Imported || source != "" && !strings.EqualFold(source, v.Source) {
			continue
		}
		if search != "" && !strings.Contains(strings.ToLower(v.Title+" "+v.Source+" "+v.ID+" "+v.VideoID), search) {
			continue
		}
		if !s.visible(v) {
			continue
		}
		if !variants {
			key := v.Identity
			if key == "" {
				key = v.Alias
			}
			if key != "" {
				group := [2]string{v.Scope, key}
				if seen[group] {
					continue
				}
				seen[group] = true
			}
		}
		if cursor != "" {
			if v.ID == cursor {
				cursor = ""
			}
			continue
		}
		if len(page.Items) == limit {
			page.NextCursor = page.Items[limit-1].ID
			break
		}
		page.Items = append(page.Items, v)
	}
	api.JSON(w, 200, page)
	return nil
}

func (s *Server) removeVideo(w http.ResponseWriter, r *http.Request) error {
	var in struct {
		URL     string `json:"url"`
		Quality int    `json:"quality"`
	}
	var vs []library.Video
	var err error
	invalid := api.Err(400, "invalid_quality", "Expected a positive height")
	if r.Method == http.MethodPost {
		if err = api.Decode(r, &in); err != nil {
			return err
		}
		if in.Quality < 0 {
			return invalid
		}
		p, err := s.plan(rules.Input{URL: in.URL, Client: "cli"})
		if err != nil {
			return err
		}
		scopes := []string{p.Selection.Scope}
		vs, err = s.library.Lookup(api.Digest(p.Decision.URL), scopes)
		if err != nil {
			return err
		}
		if len(vs) == 0 {
			vs, err = s.library.Lookup(videoIdentity(rules.Known(p.Decision.URL)), scopes)
			if err != nil {
				return err
			}
		}
	} else {
		if err = emptyAction(r); err != nil {
			return err
		}
		if q := r.URL.Query(); q.Has("quality") {
			in.Quality, err = strconv.Atoi(q.Get("quality"))
			if err != nil || in.Quality <= 0 {
				return invalid
			}
		}
		v, err := s.video(r.PathValue("id"))
		if err != nil {
			return err
		}
		vs = []library.Video{v}
		if in.Quality != 0 && v.Height != in.Quality {
			key := v.Identity
			if key == "" {
				key = v.Alias
			}
			vs, err = s.library.Lookup(key, []string{v.Scope})
			if err != nil {
				return err
			}
		}
	}
	// Check every target before deleting any variant of the requested URL.
	targets := vs[:0]
	for _, v := range vs {
		if in.Quality != 0 && v.Height != in.Quality || !s.visible(v) {
			continue
		}
		if v.Pinned || s.active(v.ID) {
			return api.Err(409, "video_conflict", "Video is pinned or in use")
		}
		targets = append(targets, v)
	}
	if len(targets) == 0 {
		return missing()
	}
	for _, v := range targets {
		if err = s.library.Remove(v.ID, false); err != nil {
			return err
		}
	}
	api.JSON(w, 200, map[string]int{"removed": len(targets)})
	return nil
}
