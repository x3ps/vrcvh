// Package library owns the persistent video index and its managed files.
package library

import (
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"

	"vrcvh/internal/api"
	"vrcvh/internal/config"
	"vrcvh/internal/settings"
)

type Video struct {
	ID           string  `json:"id"`
	Key          string  `json:"-"`
	Scope        string  `json:"-"`
	Profile      string  `json:"-"`
	Generation   int64   `json:"-"`
	Alias        string  `json:"-"`
	Identity     string  `json:"-"`
	Source       string  `json:"source"`
	Title        string  `json:"title"`
	Extractor    string  `json:"extractor"`
	VideoID      string  `json:"video_id"`
	ChannelID    string  `json:"channel_id"`
	Uploader     string  `json:"uploader"`
	Ext          string  `json:"ext"`
	VideoCodec   string  `json:"video_codec"`
	AudioCodec   string  `json:"audio_codec"`
	ETag         string  `json:"-"`
	Policy       string  `json:"policy"`
	State        string  `json:"state"`
	Quality      string  `json:"quality"`
	ExternalPath string  `json:"-"`
	Metadata     []byte  `json:"-"`
	Size         int64   `json:"size"`
	Bytes        int64   `json:"bytes"`
	Bitrate      int64   `json:"bitrate"`
	Duration     float64 `json:"duration"`
	FPS          float64 `json:"fps"`
	Height       int     `json:"height"`
	Pinned       bool    `json:"pinned"`
	Imported     bool    `json:"imported"`
	External     bool    `json:"external"`
	Primary      bool    `json:"primary"`
}

type Library struct {
	db            *sql.DB
	root, imports string
	settings      *settings.Values
	// Mutations serialize accounting and filesystem transitions. Active may call
	// back into the catalog, so never call it under mu or with SQLite rows open.
	mu      sync.Mutex
	pending map[string]int64
	Active  func(id string) bool
}

var (
	validID  = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)
	missing  = api.Err(404, "not_found", "Video not found")
	conflict = api.Err(409, "video_conflict", "Video is already bound, protected or in use")
	full     = api.Err(507, "storage_full", "Insufficient cache space")
	disabled = api.Err(409, "persistence_disabled", "Persistent storage is disabled")
)

func New(db *sql.DB, c config.Config) (*Library, error) {
	l := &Library{db: db, root: filepath.Join(c.Storage.Cache, "vrcvh-media"), imports: c.Storage.ImportRoot, settings: c.Settings, pending: make(map[string]int64)}
	if err := os.MkdirAll(l.root, 0700); err != nil {
		return nil, err
	}
	if st, err := os.Lstat(l.root); err != nil || !st.IsDir() {
		return nil, errors.New("unsafe library directory")
	}
	if err := l.reconcile(); err != nil {
		return nil, err
	}
	return l, nil
}

const projection = `SELECT id,cache_key,scope,profile,generation,alias,identity,source,title,extractor,video_id,channel_id,uploader,ext,video_codec,audio_codec,etag,policy,state,quality,external_path,metadata,size,bytes,bitrate,duration,fps,height,pinned,imported,external,is_primary FROM videos JOIN variants USING(id) WHERE state!='deleting' `

func (l *Library) query(where string, args ...any) ([]Video, error) {
	rows, err := l.db.Query(projection+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Video{}
	for rows.Next() {
		var v Video
		if err := rows.Scan(&v.ID, &v.Key, &v.Scope, &v.Profile, &v.Generation, &v.Alias, &v.Identity, &v.Source, &v.Title, &v.Extractor, &v.VideoID, &v.ChannelID, &v.Uploader, &v.Ext, &v.VideoCodec, &v.AudioCodec, &v.ETag, &v.Policy, &v.State, &v.Quality, &v.ExternalPath, &v.Metadata, &v.Size, &v.Bytes, &v.Bitrate, &v.Duration, &v.FPS, &v.Height, &v.Pinned, &v.Imported, &v.External, &v.Primary); err != nil {
			return nil, err
		}
		if v.External && v.State == "ready" {
			f, err := l.openExternal(v)
			if err != nil {
				v.State = "unavailable"
			} else {
				f.Close()
			}
		}
		out = append(out, v)
	}
	return out, rows.Err()
}
func (l *Library) List() ([]Video, error) { return l.query(`ORDER BY last_access DESC,id`) }
func (l *Library) Lookup(alias string, scopes []string) ([]Video, error) {
	if alias == "" || len(scopes) == 0 {
		return []Video{}, nil
	}
	args := make([]any, 1, len(scopes)+1)
	args[0] = alias
	for _, s := range scopes {
		args = append(args, s)
	}
	return l.query(`AND id IN (SELECT video FROM aliases WHERE digest=?) AND scope IN (?`+strings.Repeat(",?", len(scopes)-1)+`) ORDER BY state DESC,is_primary DESC,last_access DESC,id`, args...)
}
func (l *Library) Get(id string) (Video, error) {
	if !validID.MatchString(id) {
		return Video{}, missing
	}
	vs, err := l.query(`AND id GLOB ? ORDER BY id=? DESC LIMIT 2`, id+"*", id)
	if err != nil {
		return Video{}, err
	}
	if len(vs) == 0 {
		return Video{}, missing
	}
	if len(vs) > 1 && vs[0].ID != id {
		return Video{}, api.Err(409, "ambiguous_id", "Ambiguous video ID")
	}
	return vs[0], nil
}

const validScope = `((v.scope IN ('public','private') AND v.profile='' AND v.generation=0) OR
 (v.profile!='' AND v.scope='server:'||v.profile||':'||v.generation AND
 EXISTS(SELECT 1 FROM server_cookie_profiles WHERE id=v.profile AND generation=v.generation)))`

// Check in the write transaction so a profile change cannot race publication.
func authorized(tx *sql.Tx, v Video) error {
	var ok bool
	err := tx.QueryRow(`SELECT `+validScope+` FROM (SELECT ? AS scope, ? AS profile, ? AS generation) v`, v.Scope, v.Profile, v.Generation).Scan(&ok)
	if err != nil {
		return err
	}
	if !ok {
		return missing
	}
	return nil
}
func bind(tx *sql.Tx, id, digest string) error {
	if digest == "" {
		return nil
	}
	_, err := tx.Exec(`INSERT OR IGNORE INTO aliases(video,digest) VALUES(?,?)`, id, digest)
	return err
}

func (l *Library) Begin(v Video) (Video, error) {
	if l.settings.Get("cache.mode") == "temporary" {
		return Video{}, disabled
	}
	if v.ID == "" {
		v.ID = api.ID()
	}
	if !validID.MatchString(v.ID) || v.Scope == "" || v.Key == "" {
		return Video{}, api.Err(400, "invalid_video", "Missing or invalid video identity")
	}
	if v.External {
		if !v.Imported {
			return Video{}, conflict
		}
		f, err := l.openExternal(v)
		if err != nil {
			return Video{}, err
		}
		f.Close()
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	existing, err := l.query(`AND scope=? AND cache_key=?`, v.Scope, v.Key)
	if err != nil {
		return Video{}, err
	}
	if v.Imported && len(existing) > 0 {
		return Video{}, conflict
	}
	limit := l.settings.Int("cache.max_variants")
	tx, err := l.db.Begin()
	if err != nil {
		return Video{}, err
	}
	defer tx.Rollback()
	if err = authorized(tx, v); err != nil {
		return Video{}, err
	}
	if v.Alias != "" {
		var bound bool
		if err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM aliases JOIN videos ON id=video WHERE digest=? AND scope=? AND (imported OR ?))`, v.Alias, v.Scope, v.Imported).Scan(&bound); err != nil {
			return Video{}, err
		}
		if bound {
			return Video{}, conflict
		}
	}
	if len(existing) > 0 {
		old := existing[0]
		if err = bind(tx, old.ID, v.Alias); err != nil {
			return Video{}, err
		}
		return old, tx.Commit()
	}
	var count int64
	if err = tx.QueryRow(`SELECT count(*) FROM videos WHERE scope=? AND coalesce(nullif(identity,''),nullif(alias,''))=coalesce(nullif(?,''),nullif(?,''))`, v.Scope, v.Identity, v.Alias).Scan(&count); err != nil {
		return Video{}, err
	}
	if count >= limit {
		return Video{}, full
	}
	v.State = "partial"
	v.Bytes = 0
	_, err = tx.Exec(`INSERT INTO videos(id,scope,profile,generation,identity,alias,source,title,extractor,video_id,channel_id,uploader,metadata,imported,external,external_path) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, v.ID, v.Scope, v.Profile, v.Generation, v.Identity, v.Alias, v.Source, v.Title, v.Extractor, v.VideoID, v.ChannelID, v.Uploader, v.Metadata, v.Imported, v.External, v.ExternalPath)
	if err != nil {
		return Video{}, err
	}
	_, err = tx.Exec(`INSERT INTO variants(id,cache_key,ext,video_codec,audio_codec,etag,policy,state,quality,size,bitrate,duration,fps,height,pinned,is_primary,last_access) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,unixepoch())`, v.ID, v.Key, v.Ext, v.VideoCodec, v.AudioCodec, v.ETag, v.Policy, v.State, v.Quality, v.Size, v.Bitrate, v.Duration, v.FPS, v.Height, v.Pinned, v.Primary)
	if err != nil {
		return Video{}, err
	}
	for _, digest := range []string{v.Alias, v.Identity} {
		if err = bind(tx, v.ID, digest); err != nil {
			return Video{}, err
		}
	}
	if err = os.Mkdir(l.Dir(v.ID), 0700); err != nil {
		return Video{}, err
	}
	if err = tx.Commit(); err != nil {
		os.Remove(l.Dir(v.ID))
		return Video{}, err
	}
	return v, nil
}

func (l *Library) Touch(id string) {
	l.db.Exec(`UPDATE variants SET last_access=unixepoch() WHERE id=? AND last_access<unixepoch()`, id)
}
func (l *Library) Pin(id string, pin bool) error {
	if pin && l.settings.Get("cache.mode") == "temporary" {
		return disabled
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	res, err := l.db.Exec(`UPDATE variants SET pinned=? WHERE id=? AND state!='deleting'`, pin, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return missing
	}
	return nil
}

func (l *Library) Remove(id string, force bool) error {
	v, err := l.Get(id)
	if err != nil {
		return err
	}
	if !force && l.Active != nil && l.Active(v.ID) {
		return conflict
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	res, err := l.db.Exec(`UPDATE variants SET state='deleting' WHERE id=? AND (? OR NOT pinned)`, v.ID, force)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return conflict
	}
	return l.erase(v.ID)
}

// Tombstones remain invisible until file removal succeeds, even on restart.
func (l *Library) sweep() error {
	rows, err := l.db.Query(`SELECT id FROM variants WHERE state='deleting'`)
	if err != nil {
		return err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			return err
		}
		ids = append(ids, id)
	}
	if err = rows.Err(); err != nil {
		return err
	}
	for _, id := range ids {
		err = errors.Join(err, l.erase(id))
	}
	return err
}
func (l *Library) erase(id string) error {
	if !validID.MatchString(id) {
		return missing
	}
	delete(l.pending, id)
	if err := os.RemoveAll(l.Dir(id)); err != nil {
		return err
	}
	_, err := l.db.Exec(`DELETE FROM videos WHERE id=?`, id)
	return err
}
