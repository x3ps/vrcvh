package resolver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"vrcvh/internal/credentials"
	"vrcvh/internal/egress"
	"vrcvh/internal/process"
)

// Keep proxy overrides (especially NO_PROXY), service secrets, and arbitrary
// interpreter settings out of the extractor's environment. Preserve the OS
// profile and keyring environment for installed plugins and browser access.
func environment(dir string) []string {
	var env []string
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		switch strings.ToUpper(key) {
		case "PATH", "HOME", "USER", "LANG", "LC_ALL", "SYSTEMROOT", "WINDIR", "USERPROFILE", "APPDATA", "LOCALAPPDATA", "HOMEDRIVE", "HOMEPATH", "PROGRAMDATA", "XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_RUNTIME_DIR", "DBUS_SESSION_BUS_ADDRESS", "DISPLAY", "SSL_CERT_FILE", "SSL_CERT_DIR", "NIX_SSL_CERT_FILE":
			env = append(env, entry)
		}
	}
	return append(env, "TMP="+dir, "TEMP="+dir, "TMPDIR="+dir, "DENO_DIR="+filepath.Join(dir, "deno"), "DENO_NO_UPDATE_CHECK=1", "PYTHONUTF8=1")
}

func (r *Resolver) command(ctx context.Context, dir string, args ...string) *exec.Cmd {
	flags := []string{"--ignore-config", "--no-cache-dir", "--no-remote-components", "--no-js-runtimes", "--simulate", "--no-progress", "--no-check-formats", "--ffmpeg-location", dir}
	cmd := process.Command(ctx, r.tools.YtDlp, append(flags, args...)...)
	cmd.Dir = dir
	cmd.Env = environment(dir)
	return cmd
}

// Browser's invocation deliberately has no URL. yt-dlp saves the selected
// browser jar on shutdown, even on its no-URL usage exit. No extractor or
// network job ever sees this unfiltered file.
func (r *Resolver) Browser(ctx context.Context, sel credentials.Selection) (credentials.Selection, error) {
	if sel.Browser == "" {
		return sel, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	dir, err := os.MkdirTemp(r.temp, "extract-xxxxxxxxxxxx")
	if err != nil {
		return credentials.Selection{}, required
	}
	defer os.RemoveAll(dir)
	name := filepath.Join(dir, "browser.txt")
	cmd := r.command(ctx, dir, "--no-plugin-dirs", "--proxy", "http://127.0.0.1:0", "--cookies-from-browser", sel.Browser, "--cookies", name)
	var exit *exec.ExitError
	err = cmd.Run()
	if ctx.Err() != nil {
		return credentials.Selection{}, ctx.Err()
	}
	if err != nil && (!errors.As(err, &exit) || exit.ExitCode() != 2) {
		return credentials.Selection{}, required
	}
	file, err := os.Open(name)
	if err != nil {
		return credentials.Selection{}, required
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, credentials.MaxSize+1))
	defer clear(data)
	if err != nil || ctx.Err() != nil {
		return credentials.Selection{}, stageError(ctx, required)
	}
	sel.Cookies, _, err = credentials.Filter(sel.Service, data)
	if err != nil {
		return credentials.Selection{}, required
	}
	sel.Browser = ""
	return sel, nil
}

type output struct {
	buf      bytes.Buffer
	limit    int
	cancel   context.CancelFunc
	overflow bool
}

func (b *output) Write(p []byte) (int, error) {
	if len(p) > b.limit-b.buf.Len() {
		b.overflow = true
		if b.cancel != nil {
			b.cancel()
		}
		b.buf.Write(p[:b.limit-b.buf.Len()])
		return len(p), nil
	}
	return b.buf.Write(p)
}

func (r *Resolver) extract(ctx context.Context, raw, items string, route *egress.Route, sel credentials.Selection) (result, error) {
	if sel.Browser != "" || sel.Profile != "" && len(sel.Cookies) == 0 {
		return result{}, required
	}
	if err := ctx.Err(); err != nil {
		return result{}, err
	}
	cmdCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	proxy, closeProxy, err := route.Proxy(cmdCtx)
	if err != nil {
		return result{}, stageError(ctx, upstream)
	}
	defer closeProxy()
	dir, err := os.MkdirTemp(r.temp, "extract-xxxxxxxxxxxx")
	if err != nil {
		return result{}, upstream
	}
	defer os.RemoveAll(dir)
	args := []string{"--dump-single-json", "--proxy", proxy, "--socket-timeout", "12", "--extractor-retries", "0", "--retries", "0"}
	if items == "" {
		args = append(args, "--no-playlist")
	} else {
		args = append(args, "--flat-playlist", "--yes-playlist", "--playlist-items", items)
	}
	if r.tools.Deno != "" {
		args = append(args, "--js-runtimes", "deno:"+r.tools.Deno)
	}
	auth := len(sel.Cookies) > 0
	if auth {
		file := filepath.Join(dir, "cookies.txt")
		if err := os.WriteFile(file, sel.Cookies, 0600); err != nil {
			return result{}, required
		}
		args = append(args, "--cookies", file)
	}
	cmd := r.command(cmdCtx, dir, append(args, "--", raw)...)
	stdout, stderr := output{limit: 16 << 20, cancel: cancel}, output{limit: 64 << 10}
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err = cmd.Run()
	if ctx.Err() != nil {
		return result{}, ctx.Err()
	}
	if stdout.overflow {
		return result{}, unsupported
	}
	if err != nil {
		msg := strings.ToLower(stderr.buf.String())
		if strings.Contains(msg, "drm") || strings.Contains(msg, "sabr") || strings.Contains(msg, "no video formats") || strings.Contains(msg, "requested format is not available") || strings.Contains(msg, "unsupported url") {
			return result{}, unsupported
		}
		if auth {
			return result{}, required
		}
		return result{}, upstream
	}
	var out result
	if json.Unmarshal(stdout.buf.Bytes(), &out) != nil {
		return result{}, upstream
	}
	return out, nil
}
