package library

import (
	"time"
)

// Reserve is a preflight check for a new job. ReserveFor additionally charges
// the reservation until the synced interval or final file is indexed.
func (l *Library) Reserve(n int64) error { return l.ReserveFor("", n) }
func (l *Library) ReserveFor(id string, n int64) error {
	if n < 0 || n > l.settings.Int("cache.max_size") {
		return full
	}
	_, err := l.makeSpace(id, n, false, false)
	return err
}
func (l *Library) Release(id string) { l.mu.Lock(); delete(l.pending, id); l.mu.Unlock() }

// ReleaseBytes returns a discarded segment's charge, never committed media.
func (l *Library) ReleaseBytes(id string, n int64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if n >= l.pending[id] {
		delete(l.pending, id)
	} else if n > 0 {
		l.pending[id] -= n
	}
}

func (l *Library) Prune(dry bool) ([]string, error) { return l.makeSpace("", 0, true, dry) }

type victim struct {
	id          string
	bytes, last int64
	expired     bool
}

func (l *Library) candidates() ([]victim, error) {
	now := time.Now()
	primary := now.Add(-l.settings.Duration("cache.primary_ttl")).Unix()
	secondary := now.Add(-l.settings.Duration("cache.secondary_ttl")).Unix()
	partial := now.Add(-l.settings.Duration("cache.partial_ttl")).Unix()
	rows, err := l.db.Query(`SELECT id,bytes,last_access,last_access<=CASE WHEN state='partial' THEN ? WHEN is_primary THEN ? ELSE ? END FROM variants JOIN videos USING(id) WHERE NOT pinned AND NOT external AND state!='deleting' ORDER BY last_access,id`, partial, primary, secondary)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []victim
	for rows.Next() {
		var v victim
		if err := rows.Scan(&v.id, &v.bytes, &v.last, &v.expired); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

func (l *Library) capacity() (used, free int64, err error) {
	err = l.db.QueryRow(`SELECT coalesce(sum(bytes),0) FROM variants JOIN videos USING(id) WHERE NOT external`).Scan(&used)
	if err != nil {
		return
	}
	free, err = freeSpace(l.root)
	if err != nil {
		return
	}
	free -= l.settings.Int("cache.min_free_space")
	for _, n := range l.pending {
		used += n
		free -= n
	}
	return
}

func (l *Library) makeSpace(id string, n int64, prune, dry bool) ([]string, error) {
	limit := l.settings.Int("cache.max_size")
	if !prune {
		l.mu.Lock()
		used, free, err := l.capacity()
		if err != nil {
			l.mu.Unlock()
			return nil, err
		}
		if n <= limit-used && n <= free {
			if id != "" {
				l.pending[id] += n
			}
			l.mu.Unlock()
			return nil, nil
		}
		l.mu.Unlock()
	}
	list, err := l.candidates()
	if err != nil {
		return nil, err
	}
	// The server may be resolving a session and reading this database under
	// its own lock. Never invert that order during an admission or dry run.
	available := list[:0]
	for _, v := range list {
		if v.id != id && (l.Active == nil || !l.Active(v.id)) {
			available = append(available, v)
		}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	used, free, err := l.capacity()
	if err != nil {
		return nil, err
	}
	target := limit
	if n > limit-used || prune && used >= limit {
		percent := l.settings.Int("cache.lru_target_percent")
		target = limit/100*percent + limit%100*percent/100
	}
	ids := []string{}
	// Expired entries first; avoid evicting fresh data only to find that a
	// later expired entry would have been sufficient.
	for _, expired := range []bool{true, false} {
		for _, v := range available {
			if v.expired != expired || l.pending[v.id] > 0 {
				continue
			}
			if (!prune || !expired) && n <= target-used && n <= free {
				break
			}
			if !dry {
				result, err := l.db.Exec(`UPDATE variants SET state='deleting' WHERE id=? AND NOT pinned AND last_access=? AND bytes=? AND state!='deleting'`, v.id, v.last, v.bytes)
				if err != nil {
					return ids, err
				}
				if count, _ := result.RowsAffected(); count == 0 {
					continue
				}
				if err = l.erase(v.id); err != nil {
					return ids, err
				}
			}
			used -= v.bytes
			free += v.bytes
			ids = append(ids, v.id)
		}
	}
	if !prune {
		if len(ids) > 0 {
			used, free, err = l.capacity()
			if err != nil {
				return ids, err
			}
		}
		if n > limit-used || n > free {
			return ids, full
		}
		if id != "" {
			l.pending[id] += n
		}
	}
	return ids, nil
}
