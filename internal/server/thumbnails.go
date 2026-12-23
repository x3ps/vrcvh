package server

import (
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	"vrcvh/internal/api"
	"vrcvh/internal/bandwidth"
	"vrcvh/internal/library"
)

func (s *Server) thumbnail(w http.ResponseWriter, r *http.Request, v library.Video, lock *sync.Mutex) error {
	mode := s.C.Settings.Get("thumbnails.mode")
	if mode == "disabled" || v.State == "unavailable" {
		return missing()
	}
	path, err := s.prepareThumbnail(r.Context(), v, mode, lock)
	if err != nil {
		return err
	}
	// The file or cookie profile may have changed during FFmpeg.
	if current, err := s.video(v.ID); err != nil || current.State == "unavailable" {
		return missing()
	}
	f, err := os.Open(path)
	if err != nil {
		return missing()
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return err
	}
	w.Header().Set("Content-Type", "image/webp")
	out := &limitedWriter{ResponseWriter: w, ctx: r.Context(), manager: s.bandwidth, flow: bandwidth.Flow{Upload: true, Stream: v.ID}}
	http.ServeContent(out, r, "thumbnail.webp", st.ModTime(), f)
	return nil
}

func (s *Server) prepareThumbnail(ctx context.Context, v library.Video, mode string, lock *sync.Mutex) (string, error) {
	lock.Lock()
	defer lock.Unlock()
	generated := s.library.Thumbnail(v.ID)
	original := filepath.Join(s.library.Dir(v.ID), "original.webp")
	if mode != "generate" {
		if _, err := os.Stat(original); err == nil {
			return original, nil
		}
	}
	if mode != "original" {
		if _, err := os.Stat(generated); err == nil {
			return generated, nil
		}
	}
	if ctx.Err() != nil || s.C.Settings.Get("cache.mode") == "temporary" {
		return "", missing()
	}
	if mode != "generate" && !v.Imported {
		if err := s.originalThumbnail(ctx, v, original); err == nil {
			return original, nil
		}
	}
	if mode == "original" || v.State != "ready" {
		return "", missing()
	}
	path := s.library.Path(v)
	if v.External {
		f, err := s.openVideo(v)
		if err != nil {
			return "", missing()
		}
		defer f.Close()
		id := api.ID()
		defer s.library.Release(id)
		dir := s.library.Dir(v.ID)
		defer os.Remove(filepath.Join(dir, "probe-"+id))
		path, err = s.probePath(ctx, f, dir, id)
		if err != nil {
			return "", err
		}
	}
	return generated, s.media.Thumbnail(ctx, path, generated)
}

func (s *Server) originalThumbnail(ctx context.Context, v library.Video, out string) error {
	url, client, release, err := s.thumbnailURL(v)
	if err != nil {
		return err
	}
	defer release()
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	const limit = 8 << 20
	if resp.StatusCode != 200 || resp.ContentLength > limit {
		return missing()
	}
	tmp, err := os.CreateTemp(filepath.Dir(out), ".thumbnail-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	n, err := io.Copy(tmp, io.LimitReader(resp.Body, limit+1))
	closeErr := tmp.Close()
	if err != nil || closeErr != nil || n == 0 || n > limit {
		return missing()
	}
	// Never serve upstream bytes, MIME types or URLs to a browser.
	return s.media.Thumbnail(ctx, tmp.Name(), out)
}
