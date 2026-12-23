package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"vrcvh/internal/api"
	"vrcvh/internal/library"
	"vrcvh/internal/rules"
)

var invalidImport = api.Err(400, "invalid_import", "Invalid media import request")

// Only names relative to the configured library are accepted. Root confines
// the open even if a directory is renamed during the component checks.
func (s *Server) importRoot(name string) (*os.Root, fs.FileInfo, error) {
	rootPath := s.C.Storage.ImportRoot
	if rootPath == "" {
		return nil, nil, api.Err(403, "import_disabled", "Local imports are not configured")
	}
	if !filepath.IsLocal(name) || filepath.Clean(name) != name || strings.ContainsAny(name, ":\x00") {
		return nil, nil, invalidImport
	}
	info, err := os.Lstat(rootPath)
	if err != nil || !info.IsDir() {
		return nil, nil, invalidImport
	}
	root, err := os.OpenRoot(rootPath)
	if err != nil {
		return nil, nil, invalidImport
	}
	for part := name; ; part = filepath.Dir(part) {
		st, err := root.Lstat(part)
		if err != nil || st.Mode()&os.ModeSymlink != 0 {
			root.Close()
			return nil, nil, invalidImport
		}
		if part == name {
			info = st
		}
		if part == "." {
			break
		}
	}
	return root, info, nil
}

func (s *Server) importPaths(w http.ResponseWriter, r *http.Request) error {
	name := filepath.FromSlash(r.URL.Query().Get("path"))
	root, info, err := s.importRoot(name)
	if err != nil {
		return err
	}
	defer root.Close()
	if !info.IsDir() {
		return invalidImport
	}
	limit, cursor := api.PageParams(r)
	page := api.Page[string]{Items: []string{}}
	err = fs.WalkDir(root.FS(), filepath.ToSlash(name), func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return invalidImport
		}
		if err = r.Context().Err(); err != nil {
			return err
		}
		if !d.Type().IsRegular() {
			return nil
		}
		switch strings.ToLower(filepath.Ext(path)) {
		case ".mp4", ".m4v", ".mov", ".webm", ".mkv", ".avi", ".ts", ".mpeg", ".mpg", ".flv", ".ogv", ".wmv":
		default:
			return nil
		}
		if cursor != "" {
			if path == cursor {
				cursor = ""
			}
			return nil
		}
		if len(page.Items) == limit {
			page.NextCursor = page.Items[limit-1]
			return fs.SkipAll
		}
		page.Items = append(page.Items, path)
		return nil
	})
	if err != nil {
		return err
	}
	api.JSON(w, 200, page)
	return nil
}

// Charge bytes before writing, including chunked uploads without a declared
// length. Reservations live through publication, not just through ffprobe.
func (s *Server) stageMedia(ctx context.Context, id, path string, src io.Reader, expected int64) (size int64, err error) {
	if expected > 0 {
		if err = s.library.ReserveFor(id, expected); err != nil {
			return 0, err
		}
	}
	out, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return 0, err
	}
	defer func() {
		if closeErr := out.Close(); err == nil {
			err = closeErr
		}
	}()
	buf := make([]byte, 1<<20)
	for {
		if err = ctx.Err(); err != nil {
			return 0, err
		}
		n, readErr := io.ReadFull(src, buf)
		if readErr != nil && readErr != io.ErrUnexpectedEOF && readErr != io.EOF {
			return 0, invalidImport
		}
		if n > 0 {
			if expected > 0 {
				if int64(n) > expected-size {
					return 0, invalidImport
				}
			} else if err = s.library.ReserveFor(id, int64(n)); err != nil {
				return 0, err
			}
			if _, err = out.Write(buf[:n]); err != nil {
				return 0, err
			}
			size += int64(n)
		}
		if readErr != nil {
			break
		}
	}
	if size == 0 || expected >= 0 && size != expected {
		return 0, invalidImport
	}
	return size, nil
}

// Never hand an external pathname to a subprocess: os.Root's confinement
// does not carry over to FFmpeg. Use the already verified file descriptor
// on Linux and a private, bounded snapshot on other systems.
func (s *Server) probePath(ctx context.Context, f *os.File, dir, id string) (string, error) {
	if runtime.GOOS == "linux" {
		path := "/proc/" + strconv.Itoa(os.Getpid()) + "/fd/" + strconv.FormatUint(uint64(f.Fd()), 10)
		if _, err := os.Stat(path); err == nil {
			return path, nil
		}
	}
	path := filepath.Join(dir, "probe-"+id)
	st, err := f.Stat()
	if err != nil {
		return "", err
	}
	_, err = s.stageMedia(ctx, id, path, io.NewSectionReader(f, 0, st.Size()), st.Size())
	return path, err
}

func importExtension(head []byte) string {
	switch {
	case bytes.HasPrefix(head, []byte{0x1a, 0x45, 0xdf, 0xa3}):
		if bytes.Contains(head, []byte("webm")) {
			return "webm"
		}
		return "mkv"
	case len(head) >= 12 && string(head[8:12]) == "AVI ":
		return "avi"
	case bytes.HasPrefix(head, []byte("OggS")):
		return "ogv"
	case bytes.HasPrefix(head, []byte("FLV")):
		return "flv"
	case bytes.HasPrefix(head, []byte{0x47}) && len(head) > 188 && head[188] == 0x47:
		return "ts"
	case bytes.HasPrefix(head, []byte{0, 0, 1, 0xba}):
		return "mpeg"
	case bytes.HasPrefix(head, []byte{0x30, 0x26, 0xb2, 0x75}):
		return "wmv"
	default:
		return "mp4"
	}
}

func (s *Server) checkImportBinding(v library.Video) error {
	conflict := api.Err(409, "video_conflict", "URL is already bound")
	for _, key := range []string{v.Alias, v.Identity} {
		found, err := s.library.Lookup(key, []string{v.Scope})
		if err != nil {
			return err
		}
		if len(found) > 0 {
			return conflict
		}
	}
	s.pool.mu.Lock()
	defer s.pool.mu.Unlock()
	for _, t := range s.pool.tasks {
		if t.v.Scope == v.Scope && (t.v.Alias == v.Alias || v.Identity != "" && t.v.Identity == v.Identity) {
			return conflict
		}
	}
	return nil
}

func (s *Server) importVideo(w http.ResponseWriter, r *http.Request) error {
	if s.C.Settings.Get("cache.mode") == "temporary" {
		return persistenceDisabled()
	}
	q := r.URL.Query()
	mode := q.Get("mode")
	name := filepath.FromSlash(q.Get("path"))
	title := strings.TrimSpace(q.Get("title"))
	want := r.Header.Get("X-Content-SHA256")
	if len(title) > 1024 || !utf8.ValidString(title) || strings.IndexFunc(title, unicode.IsControl) >= 0 {
		return invalidImport
	}
	if want != "" {
		if b, err := hex.DecodeString(want); err != nil || len(b) != sha256.Size {
			return invalidImport
		}
	}
	switch mode {
	case "", "copy", "move":
		if name != "" || mode == "move" && want == "" {
			return invalidImport
		}
	case "reference", "link":
		if name == "" || r.ContentLength != 0 {
			return invalidImport
		}
	default:
		return invalidImport
	}
	source := r.Header.Get("X-Source-URL")
	v := library.Video{ID: api.ID(), Scope: "public", Imported: true, Pinned: true, Primary: true, Source: "local", Policy: "manual", Title: title, Quality: s.C.Settings.Get("quality.default")}
	if source != "" {
		p, err := s.plan(rules.Input{URL: source, Client: "cli"})
		if err != nil {
			return err
		}
		if !s.persistent(p, true) {
			return persistenceDisabled()
		}
		if p.Decision.Action == "serve_local" {
			return api.Err(409, "video_conflict", "URL is already bound")
		}
		v.Scope, v.Profile, v.Generation = p.Selection.Scope, p.Selection.Profile, p.Selection.Generation
		v.Alias, v.Source = api.Digest(p.Decision.URL), p.Host
		v.Extractor, v.VideoID = rules.Known(p.Decision.URL)
		v.Identity = videoIdentity(v.Extractor, v.VideoID)
		if err = s.checkImportBinding(v); err != nil {
			return err
		}
	}
	// Same volume as the final variant, in a directory recognized as an
	// orphan by library reconciliation after a crash before Begin.
	stage := s.library.Dir(api.ID())
	if err := os.Mkdir(stage, 0700); err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	defer s.library.Release(v.ID)
	path := filepath.Join(stage, "media.part")
	var file *os.File
	var err error
	hash := sha256.New()
	if name != "" {
		root, st, err := s.importRoot(name)
		if err != nil {
			return err
		}
		defer root.Close()
		if !st.Mode().IsRegular() || st.Size() <= 0 {
			return invalidImport
		}
		file, err = root.Open(name)
		if err != nil {
			return invalidImport
		}
		defer file.Close()
		opened, err := file.Stat()
		if err != nil || !os.SameFile(st, opened) {
			return invalidImport
		}
		v.Size = st.Size()
		if mode == "link" {
			if err = os.Link(file.Name(), path); err != nil {
				return api.Err(409, "link_failed", "Cannot create a hard link on this volume")
			}
			linked, err := os.Lstat(path)
			if err != nil || !os.SameFile(opened, linked) {
				return invalidImport
			}
			if err = s.library.ReserveFor(v.ID, v.Size); err != nil {
				return err
			}
		} else {
			v.External, v.ExternalPath = true, name
			path, err = s.probePath(r.Context(), file, stage, v.ID)
			if err != nil {
				return err
			}
		}
		if _, err = io.CopyN(hash, file, v.Size); err != nil {
			return invalidImport
		}
	} else {
		v.Size, err = s.stageMedia(r.Context(), v.ID, path, io.TeeReader(r.Body, hash), r.ContentLength)
		if err != nil {
			return err
		}
		file, err = os.Open(path)
		if err != nil {
			return err
		}
		defer file.Close()
	}
	digest := hex.EncodeToString(hash.Sum(nil))
	if want != "" && !strings.EqualFold(want, digest) {
		return api.Err(400, "digest_mismatch", "File digest does not match")
	}
	var head [512]byte
	n, err := file.ReadAt(head[:], 0)
	if err != nil && err != io.EOF {
		return err
	}
	v.Ext = importExtension(head[:n])
	v.Key = api.Digest("import:" + v.Scope + ":" + digest + ":" + v.Alias + ":" + v.ExternalPath)
	if v.Title == "" {
		v.Title = "Imported video " + digest[:12]
	}
	info, err := s.media.Probe(r.Context(), path)
	if err != nil {
		return err
	}
	v.Height, v.Duration, v.Bitrate, v.FPS = info.Height, info.Duration, info.Bitrate, info.FPS
	v.VideoCodec, v.AudioCodec = info.VideoCodec, info.AudioCodec
	if source != "" {
		p, err := s.plan(rules.Input{URL: source, Client: "cli", Meta: metadata(v)})
		if err != nil {
			return err
		}
		if !s.persistent(p, true) {
			return persistenceDisabled()
		}
		if api.Digest(p.Decision.URL) != v.Alias || p.Selection.Scope != v.Scope || p.Decision.Action == "serve_local" {
			return api.Err(409, "video_conflict", "Source policy changed")
		}
		if err = s.checkImportBinding(v); err != nil {
			return err
		}
		v.Metadata, err = s.sealURL(source, v.Key)
		if err != nil {
			return err
		}
	}
	if v.External {
		current, err := os.Lstat(file.Name())
		opened, statErr := file.Stat()
		if err != nil || statErr != nil || !os.SameFile(opened, current) || current.Size() != v.Size {
			return invalidImport
		}
	}
	file.Close()
	v, err = s.library.Begin(v)
	if err != nil {
		return err
	}
	if !v.External {
		working := filepath.Join(s.library.Dir(v.ID), "media.part")
		err = os.Rename(path, working)
		path = working
	}
	if err == nil {
		err = s.library.Publish(v.ID, path, v.Size)
	}
	if err != nil {
		s.library.Remove(v.ID, true)
		return err
	}
	v.State, v.Bytes = "ready", v.Size
	api.JSON(w, 201, map[string]any{"video": v, "sha256": digest})
	return nil
}
