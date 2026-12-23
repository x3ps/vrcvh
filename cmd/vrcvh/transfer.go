package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"
	"vrcvh/internal/api"
)

func exportCommand() *cobra.Command {
	var output string
	cmd := &cobra.Command{Use: "export ID --output FILE", Short: "Download a completed video without overwriting an existing file", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		if output == "" {
			return errors.New("--output is required")
		}
		if _, err := os.Lstat(output); err == nil {
			return fs.ErrExist
		} else if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		c, err := client(cmd)
		if err != nil {
			return err
		}
		resp, err := c.Open(cmd.Context(), "GET", "/videos/"+url.PathEscape(args[0])+"/export", nil, "")
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return errors.New("server did not return a complete video")
		}
		f, err := os.CreateTemp(filepath.Dir(output), ".vrcvh-export-*")
		if err != nil {
			return err
		}
		defer os.Remove(f.Name())
		n, err := io.Copy(f, resp.Body)
		if err == nil {
			err = f.Sync()
		}
		if closeErr := f.Close(); err == nil {
			err = closeErr
		}
		if err != nil {
			return err
		}
		if n == 0 || resp.ContentLength >= 0 && resp.ContentLength != n {
			return io.ErrUnexpectedEOF
		}
		// Unlike Rename, Link atomically fails if another writer won the race.
		if err = os.Link(f.Name(), output); err != nil {
			return err
		}
		return printResult(cmd, map[string]any{"output": output, "bytes": n})
	}}
	cmd.Flags().StringVar(&output, "output", "", "destination filename")
	return cmd
}

func importCommand() *cobra.Command {
	var in api.ImportRequest
	var recursive, checksum bool
	cmd := &cobra.Command{Use: "import PATH", Short: "Import a local file or a path relative to the server import root", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		path := args[0]
		remote := false
		switch in.Mode {
		case "copy", "move":
		case "link", "reference":
			remote = true
			if !filepath.IsLocal(path) {
				return errors.New("server import path must be relative to the import root")
			}
			path = filepath.ToSlash(filepath.Clean(path))
		default:
			return errors.New("mode must be copy, move, link or reference")
		}
		if recursive && (in.URL != "" || in.Title != "") {
			return errors.New("--url and --title require a single file")
		}
		c, err := client(cmd)
		if err != nil {
			return err
		}
		ctx := cmd.Context()
		one := func(name string) (api.ImportResult, error) {
			if !remote {
				return uploadFile(ctx, c, in, name, checksum)
			}
			req := in
			req.Path = name
			return c.Import(ctx, req, nil)
		}
		if !recursive {
			result, err := one(path)
			if err != nil {
				return err
			}
			return printResult(cmd, result)
		}
		var results batchResults
		visit := func(name string) error {
			result, err := one(name)
			results.append(result, err)
			return ctx.Err()
		}
		if remote {
			err = walkServer(ctx, c, path, visit)
		} else {
			err = walkLocal(path, visit)
		}
		return results.finish(cmd, err)
	}}
	f := cmd.Flags()
	f.StringVar(&in.Mode, "mode", "copy", "copy, move (delete after verified commit), link or reference (server paths)")
	f.BoolVar(&recursive, "recursive", false, "import video files in subdirectories")
	f.StringVar(&in.URL, "url", "", "bind a source URL")
	f.StringVar(&in.Title, "title", "", "set the video title")
	f.BoolVar(&checksum, "sha256", false, "verify upload SHA-256 (always enabled for move)")
	return cmd
}

func walkLocal(root string, visit func(string) error) error {
	return filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.Type().IsRegular() {
			return nil
		}
		switch strings.ToLower(filepath.Ext(path)) {
		case ".mp4", ".m4v", ".mov", ".webm", ".mkv", ".avi", ".ts", ".mpeg", ".mpg", ".flv", ".ogv", ".wmv":
			return visit(path)
		}
		return nil
	})
}

func walkServer(ctx context.Context, c *api.Client, path string, visit func(string) error) error {
	q := url.Values{"path": {path}, "limit": {"50"}}
	for {
		var page api.Page[string]
		if err := c.Do(ctx, "GET", "/videos/import?"+q.Encode(), nil, &page); err != nil {
			return err
		}
		for _, name := range page.Items {
			if err := visit(name); err != nil {
				return err
			}
		}
		if page.NextCursor == "" {
			return nil
		}
		if page.NextCursor == q.Get("cursor") {
			return errors.New("invalid import cursor")
		}
		q.Set("cursor", page.NextCursor)
	}
}

func uploadFile(ctx context.Context, c *api.Client, in api.ImportRequest, path string, checksum bool) (api.ImportResult, error) {
	var result api.ImportResult
	info, err := os.Lstat(path)
	if err != nil {
		return result, err
	}
	if !info.Mode().IsRegular() || info.Size() == 0 {
		return result, errors.New("import requires a nonempty regular file")
	}
	f, err := os.Open(path)
	if err != nil {
		return result, err
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil {
		return result, err
	}
	if !os.SameFile(info, opened) {
		return result, errors.New("import source changed before upload")
	}
	in.Size = opened.Size()
	if checksum || in.Mode == "move" {
		h := sha256.New()
		if _, err = io.CopyN(h, f, in.Size); err != nil {
			return result, err
		}
		in.SHA256 = hex.EncodeToString(h.Sum(nil))
	}
	result, err = c.Import(ctx, in, io.NewSectionReader(f, 0, in.Size))
	if err != nil || in.Mode != "move" {
		return result, err
	}
	// Never unlink a replacement at the original name or edits made while the
	// server was probing and committing the uploaded video.
	now, err := os.Lstat(path)
	if err != nil {
		return result, err
	}
	if !os.SameFile(opened, now) || opened.Size() != now.Size() || !opened.ModTime().Equal(now.ModTime()) {
		return result, errors.New("file changed during import; original not removed")
	}
	return result, os.Remove(path)
}
