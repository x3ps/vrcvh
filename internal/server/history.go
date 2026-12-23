package server

import (
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"time"

	"vrcvh/internal/api"
	"vrcvh/internal/library"
)

func (s *Server) historyRoutes() {
	s.handle("GET /history", s.history)
	s.handle("DELETE /history", s.clearHistory)
}

func (s *Server) historyCutoff() int64 {
	return time.Now().Add(-s.C.Settings.Duration("history.retention")).Unix()
}

func (s *Server) pruneHistory() error {
	_, err := s.DB.Exec(`DELETE FROM history WHERE watched_at < ?`, s.historyCutoff())
	return err
}

// Recording is best effort: a history failure must not invalidate an issued ticket.
func (s *Server) record(v library.Video, r *http.Request) {
	s.DB.Exec(`UPDATE stats SET resolves=resolves+1 WHERE id=1`)
	if !s.C.Settings.Bool("history.enabled") {
		return
	}
	var ip *string
	if s.C.Settings.Bool("history.record_ip") {
		if peer, err := netip.ParseAddrPort(r.RemoteAddr); err == nil {
			addr := peer.Addr().Unmap().String()
			ip = &addr
		}
	}
	// Source is a hostname or local source label, never a URL, query or title.
	source := v.Source
	if strings.ContainsAny(source, "/\\?@#") {
		source = ""
	}
	// Temporary playback has no videos row. Eviction likewise leaves a
	// source-only history event, never a dangling playable reference.
	s.DB.Exec(`INSERT INTO history(id,video_id,source,watched_at,ip)
		VALUES(?,(SELECT id FROM videos WHERE id=?),?,unixepoch(),?)`, api.ID(), v.ID, source, ip)
}

type historyItem struct {
	ID        string    `json:"id"`
	VideoID   string    `json:"video_id,omitempty"`
	Source    string    `json:"source"`
	WatchedAt time.Time `json:"watched_at"`
	IP        string    `json:"ip,omitempty"`
}

func (s *Server) history(w http.ResponseWriter, r *http.Request) error {
	q := r.URL.Query()
	limit, cursor := api.PageParams(r)
	query := `SELECT id,coalesce(video_id,''),source,watched_at,coalesce(ip,'') FROM history WHERE watched_at>=?`
	args := []any{s.historyCutoff()}
	if source := q.Get("source"); source != "" {
		query += ` AND source=?`
		args = append(args, source)
	}
	if cursor != "" {
		query += ` AND seq < (SELECT seq FROM history WHERE id=?)`
		args = append(args, cursor)
	}
	rows, err := s.DB.QueryContext(r.Context(), query+` ORDER BY seq DESC LIMIT ?`, append(args, limit+1)...)
	if err != nil {
		return err
	}
	defer rows.Close()
	page := api.Page[historyItem]{Items: []historyItem{}}
	for rows.Next() {
		if len(page.Items) == limit {
			page.NextCursor = page.Items[limit-1].ID
			break
		}
		var item historyItem
		var at int64
		if err := rows.Scan(&item.ID, &item.VideoID, &item.Source, &at, &item.IP); err != nil {
			return err
		}
		item.WatchedAt = time.Unix(at, 0).UTC()
		page.Items = append(page.Items, item)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	// Video availability checks need the same database connection.
	if err := rows.Close(); err != nil {
		return err
	}
	for i := range page.Items {
		item := &page.Items[i]
		if item.VideoID != "" {
			if v, err := s.video(item.VideoID); err != nil || v.State == "unavailable" {
				item.VideoID = ""
			}
		}
	}
	api.JSON(w, 200, page)
	return nil
}

func (s *Server) clearHistory(w http.ResponseWriter, r *http.Request) error {
	q := r.URL.Query()
	query := `DELETE FROM history`
	var args []any
	if q.Has("before") {
		value := q.Get("before")
		age, err := time.ParseDuration(value)
		if days, ok := strings.CutSuffix(value, "d"); ok {
			var n uint64
			n, err = strconv.ParseUint(days, 10, 32)
			if err == nil && n <= uint64((1<<63-1)/(24*time.Hour)) {
				age = time.Duration(n) * 24 * time.Hour
			}
		}
		if err != nil || age <= 0 {
			return api.Err(400, "invalid_duration", "Expected a positive age such as 30d")
		}
		query += ` WHERE watched_at < ?`
		args = append(args, time.Now().Add(-age).Unix())
	}
	result, err := s.DB.ExecContext(r.Context(), query, args...)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	api.JSON(w, 200, map[string]int64{"deleted": n})
	return nil
}

func (s *Server) statistics() (map[string]int64, error) {
	var count int64
	if err := s.DB.QueryRow(`SELECT resolves FROM stats WHERE id=1`).Scan(&count); err != nil {
		return nil, err
	}
	return map[string]int64{"resolves": count}, nil
}
