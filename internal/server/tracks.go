package server

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"

	"vrcvh/internal/api"
	"vrcvh/internal/cache"
	"vrcvh/internal/resolver"
)

// Track storage has no output layout or ticket. It may outlive the transfer
// that opened it, so neither its directory nor route belongs to that output.
type sourcePool struct {
	mu     sync.Mutex
	tracks map[string]*sourceTrack
}

type sourceTrack struct {
	close    func() error
	file     *cache.File
	owners   map[*transfer]struct{}
	reserved atomic.Int64
}

func shareable(up *upstream, f resolver.Format) bool {
	return up.Source.Extractor != "" && up.Source.VideoID != "" && f.ID != "" && f.Size > 0 && f.Seekable && cache.StrongETag(f.ETag) != ""
}

func sourceKey(up *upstream, f resolver.Format, persistent bool) string {
	if !shareable(up, f) {
		return api.ID()
	}
	// Be conservative even with a strong validator: it is only meaningful for
	// a particular resource. Different signed URLs or request headers miss.
	fields := []string{up.Source.Extractor, up.Source.VideoID, up.Decision.URL, up.Decision.Proxy, up.Exit, up.Selection.Profile, up.Selection.Scope, up.Decision.Mode, up.Decision.Policy, f.ID, f.URL, f.VideoCodec, f.AudioCodec, f.ETag}
	return api.Digest(fmt.Sprintf("%q:%d:%t:%d:%q", fields, up.Selection.Generation, persistent, f.Size, f.Headers))
}

func (s *Server) acquireSource(t *transfer, f resolver.Format) (*cache.File, func() error, error) {
	pool := &s.pool.sources
	key := sourceKey(t.up, f, t.persistent)
	pool.mu.Lock()
	defer pool.mu.Unlock()
	if pool.tracks == nil {
		pool.tracks = make(map[string]*sourceTrack)
	}
	src := pool.tracks[key]
	if src == nil || src.file.Failed() {
		// No network access during admission. Use a distinct transport on the
		// selected exit with the original authenticated probe's cookie state.
		up, err := s.nextAttempt(t.up)
		if err != nil {
			return nil, nil, err
		}
		id := api.ID()
		dir := filepath.Join(s.workDir(), "work-"+id)
		src = &sourceTrack{owners: make(map[*transfer]struct{})}
		background := func() bool {
			pool.mu.Lock()
			defer pool.mu.Unlock()
			for owner := range src.owners {
				if owner.foreground.Load() > 0 {
					return false
				}
			}
			return true
		}
		persistent := t.persistent
		reserve := func(n int64) error {
			if persistent {
				return s.library.ReserveFor(id, n)
			}
			return s.reserveTemporary(&src.reserved, n)
		}
		ctx, cancel := context.WithCancel(s.pool.ctx)
		src.file, err = cache.Open(s.cacheOptions(ctx, up, f, dir, background, reserve))
		if err != nil {
			cancel()
			up.Route.Close()
			os.RemoveAll(dir)
			return nil, nil, err
		}
		src.close = func() error {
			cancel()
			err := src.file.Close()
			up.Route.Close()
			os.RemoveAll(dir)
			if persistent {
				s.library.Release(id)
			} else {
				s.pool.temporary.Add(-src.reserved.Load())
			}
			return err
		}
		pool.tracks[key] = src
	}
	src.owners[t] = struct{}{}
	return src.file, func() error {
		pool.mu.Lock()
		delete(src.owners, t)
		last := len(src.owners) == 0
		if last && pool.tracks[key] == src {
			delete(pool.tracks, key)
		}
		pool.mu.Unlock()
		if last {
			return src.close()
		}
		return nil
	}, nil
}
