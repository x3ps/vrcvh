package library

import (
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"

	"vrcvh/internal/cache"
)

func (l *Library) Dir(id string) string       { return filepath.Join(l.root, "video-"+id) }
func (l *Library) Thumbnail(id string) string { return filepath.Join(l.Dir(id), "thumbnail.webp") }
func (l *Library) Path(v Video) string {
	if v.External {
		return filepath.Join(l.imports, v.ExternalPath)
	}
	return filepath.Join(l.Dir(v.ID), "media")
}

// External names are always relative. Reject symlinks even when their target
// is inside the import root, and confine the actual open with os.Root.
func (l *Library) openExternal(v Video) (*os.File, error) {
	name := v.ExternalPath
	if l.imports == "" || !filepath.IsLocal(name) || filepath.Clean(name) != name {
		return nil, missing
	}
	st, err := os.Lstat(l.imports)
	if err != nil || !st.IsDir() {
		return nil, missing
	}
	root, err := os.OpenRoot(l.imports)
	if err != nil {
		return nil, missing
	}
	defer root.Close()
	for part := name; part != "."; part = filepath.Dir(part) {
		st, err := root.Lstat(part)
		if err != nil || st.Mode()&os.ModeSymlink != 0 {
			return nil, missing
		}
		if part == name && (!st.Mode().IsRegular() || st.Size() != v.Size) {
			return nil, missing
		}
	}
	f, err := root.Open(name)
	if err != nil {
		return nil, missing
	}
	st, err = f.Stat()
	if err != nil || !st.Mode().IsRegular() || st.Size() != v.Size {
		f.Close()
		return nil, missing
	}
	return f, nil
}

func (l *Library) Open(v Video) (*os.File, error) {
	if v.State != "ready" || !validID.MatchString(v.ID) {
		return nil, missing
	}
	if v.External {
		return l.openExternal(v)
	}
	if !regular(l.Path(v), v.Size) {
		return nil, missing
	}
	return os.Open(l.Path(v))
}

func regular(name string, size int64) bool {
	st, err := os.Lstat(name)
	return err == nil && st.Mode().IsRegular() && st.Size() == size
}

func (l *Library) Ranges(id string) ([]cache.Range, error) {
	rows, err := l.db.Query(`SELECT start,end FROM ranges WHERE variant=? ORDER BY start`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []cache.Range
	for rows.Next() {
		var r cache.Range
		if err = rows.Scan(&r.Start, &r.End); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// Commit records only already-synced bytes. An empty interval invalidates
// the old representation when the server ignores If-Range.
func (l *Library) Commit(id string, r cache.Range) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	tx, err := l.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var size int64
	if err = tx.QueryRow(`SELECT size FROM variants WHERE id=? AND state='partial'`, id).Scan(&size); errors.Is(err, sql.ErrNoRows) {
		return missing
	} else if err != nil {
		return err
	}
	if r == (cache.Range{}) {
		if _, err = tx.Exec(`DELETE FROM ranges WHERE variant=?`, id); err != nil {
			return err
		}
		_, err = tx.Exec(`UPDATE variants SET bytes=0 WHERE id=?`, id)
	} else {
		if r.Start < 0 || r.End <= r.Start || size > 0 && r.End > size {
			return conflict
		}
		var start, end int64
		err = tx.QueryRow(`SELECT start,end FROM ranges WHERE variant=? AND start<? AND end>? LIMIT 1`, id, r.End, r.Start).Scan(&start, &end)
		if err == nil {
			if start == r.Start && end == r.End {
				return nil
			}
			return conflict
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if _, err = tx.Exec(`INSERT INTO ranges(variant,start,end) VALUES(?,?,?)`, id, r.Start, r.End); err != nil {
			return err
		}
		_, err = tx.Exec(`UPDATE variants SET bytes=bytes+?, last_access=unixepoch() WHERE id=?`, r.End-r.Start, id)
	}
	if err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	if r == (cache.Range{}) || l.pending[id] <= r.End-r.Start {
		delete(l.pending, id)
	} else {
		l.pending[id] -= r.End - r.Start
	}
	return nil
}

func (l *Library) Publish(id, workingPath string, size int64) error {
	if size <= 0 {
		return conflict
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	v, err := l.Get(id)
	if err != nil {
		return err
	}
	if v.ID != id || v.State != "partial" {
		return conflict
	}
	if v.External {
		if v.Size != size {
			return conflict
		}
		f, err := l.openExternal(v)
		if err != nil {
			return err
		}
		f.Close()
	} else {
		if filepath.Dir(workingPath) != l.Dir(id) || !regular(workingPath, size) || workingPath == l.Path(v) {
			return conflict
		}
		if !v.Imported && v.Bytes != 0 && v.Bytes != size {
			return conflict
		}
		flags := os.O_RDONLY
		if runtime.GOOS == "windows" {
			flags = os.O_RDWR
		}
		f, err := os.OpenFile(workingPath, flags, 0)
		if err != nil {
			return err
		}
		err = f.Sync()
		f.Close()
		if err != nil {
			return err
		}
		if err = os.Rename(workingPath, l.Path(v)); err != nil {
			return err
		}
		if runtime.GOOS != "windows" {
			dir, err := os.Open(l.Dir(id))
			if err != nil {
				return err
			}
			err = dir.Sync()
			dir.Close()
			if err != nil {
				return err
			}
		}
	}
	tx, err := l.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = authorized(tx, v); err != nil {
		return err
	}
	if _, err = tx.Exec(`DELETE FROM ranges WHERE variant=?`, id); err != nil {
		return err
	}
	if _, err = tx.Exec(`UPDATE variants SET size=?,bytes=?,state='ready',last_access=unixepoch() WHERE id=?`, size, size, id); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	delete(l.pending, id)
	return nil
}

// Discard orphaned generations even when pinned. A temporarily unreadable
// profile retains its database generation until a replacement is detected.
func (l *Library) reconcile() error {
	_, err := l.db.Exec(`UPDATE variants SET state='deleting' WHERE EXISTS (SELECT 1 FROM videos v
 WHERE v.id=variants.id AND (NOT ` + validScope + ` OR (v.imported AND variants.state='partial')))`)
	if err != nil {
		return err
	}
	if err = l.sweep(); err != nil {
		return err
	}
	vs, err := l.List()
	if err != nil {
		return err
	}
	known := make(map[string]bool, len(vs))
	for _, v := range vs {
		if !validID.MatchString(v.ID) {
			return errors.New("invalid library ID")
		}
		dir := l.Dir(v.ID)
		known[filepath.Base(dir)] = true
		info, err := os.Lstat(dir)
		if errors.Is(err, os.ErrNotExist) && v.External {
			if err = os.Mkdir(dir, 0700); err != nil {
				return err
			}
			continue
		}
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if info == nil || !info.IsDir() || v.State == "ready" && !v.External && !regular(l.Path(v), v.Size) {
			if err = l.erase(v.ID); err != nil {
				return err
			}
			continue
		}
		if v.State != "partial" {
			continue
		}
		// A rename without a committed index is not evidence of completeness.
		if err = os.Remove(l.Path(v)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		ranges, err := l.Ranges(v.ID)
		if err != nil {
			return err
		}
		st, err := os.Lstat(filepath.Join(dir, "media.part"))
		for _, r := range ranges {
			if err == nil && st.Mode().IsRegular() && st.Size() >= r.End || regular(filepath.Join(dir, "block-"+strconv.FormatInt(r.Start, 10)), r.End-r.Start) {
				continue
			}
			if err = l.Commit(v.ID, cache.Range{}); err != nil {
				return err
			}
			break
		}
	}
	entries, err := os.ReadDir(l.root)
	if err != nil {
		return err
	}
	for _, e := range entries {
		id, ok := strings.CutPrefix(e.Name(), "video-")
		if ok && len(id) == 32 && validID.MatchString(id) && e.IsDir() && !known[e.Name()] {
			if err = os.RemoveAll(l.Dir(id)); err != nil {
				return err
			}
		}
	}
	return nil
}
