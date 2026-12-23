package config

import (
	"bytes"
	"context"
	"errors"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

type Check struct {
	Name   string `json:"name"`
	OK     bool   `json:"ok"`
	Detail string `json:"detail"`
}

// Probe output (in particular yt-dlp's proxy map) must never be reported verbatim.
type diagnosticBuffer struct{ buf bytes.Buffer }

func (b *diagnosticBuffer) Write(p []byte) (int, error) {
	if b.buf.Len()+len(p) > 256<<10 {
		return 0, errors.New("diagnostic output too large")
	}
	return b.buf.Write(p)
}

// ChildEnv preserves the service environment without passing its bearer token
// to diagnostics or service management commands.
func ChildEnv() []string {
	return slices.DeleteFunc(os.Environ(), func(entry string) bool {
		name, _, _ := strings.Cut(entry, "=")
		return strings.EqualFold(name, "VRCVH_TOKEN")
	})
}

func probe(ctx context.Context, path string, args ...string) (string, int) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Env = ChildEnv()
	cmd.WaitDelay = time.Second
	var out diagnosticBuffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	err := cmd.Run()
	if err == nil {
		return out.buf.String(), 0
	}
	if exit, ok := err.(*exec.ExitError); ok {
		return out.buf.String(), exit.ExitCode()
	}
	return "", -1
}

var versionPattern = regexp.MustCompile(`(?m)^(?:(?:ffmpeg|ffprobe) version |deno )?([nN]?[0-9][0-9.]{0,30})(?:\s|[-+])`)

// Diagnose is local only. It never requests a source, opens a browser database,
// downloads components, or alters the running server's state.
func Diagnose(ctx context.Context, c Config) []Check {
	var checks []Check
	add := func(name string, ok bool, detail, problem string) {
		if !ok {
			detail = problem
		}
		checks = append(checks, Check{name, ok, detail})
	}
	t := c.Tools
	for _, tool := range []struct {
		name, path string
		args       []string
	}{
		{"ffmpeg", t.FFmpeg, []string{"-version"}},
		{"ffprobe", t.FFprobe, []string{"-version"}},
		{"deno", t.Deno, []string{"--version"}},
		{"yt-dlp", t.YtDlp, []string{"--ignore-config", "--version"}},
	} {
		out, status := probe(ctx, tool.path, tool.args...)
		version := ""
		if m := versionPattern.FindStringSubmatch(out); m != nil {
			version = m[1]
		}
		add(tool.name, status == 0 && version != "", version, "cannot read version; check tools configuration and service PATH")
	}
	encoders, status := probe(ctx, t.FFmpeg, "-hide_banner", "-encoders")
	for _, codec := range []string{"libx264", "libwebp", "aac"} {
		add(codec, status == 0 && strings.Contains(encoders, " "+codec+" "), "encoder available", "missing FFmpeg encoder")
	}
	// No URL deliberately: runtime inventory is emitted before yt-dlp's usage exit.
	out, status := probe(ctx, t.YtDlp, "--ignore-config", "--no-cache-dir", "--verbose", "--simulate", "--js-runtimes", "deno:"+t.Deno)
	add("yt-dlp EJS", status == 2 && strings.Contains(out, "yt_dlp_ejs-") && strings.Contains(out, "JS runtimes: deno-"), "local EJS and Deno detected", "check yt-dlp EJS package and Deno runtime")
	for _, dir := range []struct{ name, path string }{{"data", c.Storage.Data}, {"cache", c.Storage.Cache}, {"temp", c.Storage.Temp}} {
		add(dir.name, writable(dir.path), "writable directory or parent", "cannot create and remove a private work file")
	}
	if c.Storage.ImportRoot != "" {
		add("import root", directory(c.Storage.ImportRoot), "available", "directory unavailable")
	}
	_, err := os.Stat(c.Storage.KeyFile)
	if errors.Is(err, os.ErrNotExist) {
		add("master key", writable(filepath.Dir(c.Storage.KeyFile)), "absent; created on first server startup", "key directory not writable")
	} else {
		add("master key", err == nil, "present", "unavailable")
	}
	home, err := os.UserHomeDir()
	add("OS profile", err == nil && directory(home), "home directory available", "check service account home directory")
	for name, p := range c.Profiles {
		switch p.Kind {
		case "file":
			ok := false
			if info, e := os.Stat(p.Source); e == nil && info.Mode().IsRegular() {
				if f, e := os.Open(p.Source); e == nil {
					ok = f.Close() == nil
				}
			}
			add("profile "+name, ok, "file readable", "file unavailable to service account")
		case "browser":
			_, profile, _ := strings.Cut(p.Source, ":")
			ok := directory(home)
			if filepath.IsAbs(profile) {
				ok = directory(profile)
			}
			add("profile "+name, ok, "directory accessible; browser access depends on OS account", "browser profile directory unavailable")
		}
	}
	configured, valid := false, true
	for _, key := range []string{"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "http_proxy", "https_proxy", "all_proxy"} {
		if raw := os.Getenv(key); raw != "" {
			configured = true
			if !strings.Contains(raw, "://") {
				raw = "http://" + raw
			}
			u, err := url.Parse(raw)
			if err != nil || u.Hostname() == "" || (u.Scheme != "https" && u.Scheme != "http" && u.Scheme != "socks5" && u.Scheme != "socks5h") {
				valid = false
			}
		}
	}
	detail := "no environment proxy"
	if configured {
		detail = "environment proxy configured (system route only)"
	}
	add("proxy", valid, detail, "invalid proxy environment")
	listen := func(name, addr string) {
		var lc net.ListenConfig
		ln, e := lc.Listen(ctx, "tcp", addr)
		if e == nil {
			ln.Close()
		}
		add(name, e == nil, "can bind", "cannot bind; check port conflicts or an existing server")
	}
	listen("API", c.Server.Listen)
	return checks
}

func directory(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

func writable(dir string) bool {
	for {
		_, err := os.Stat(dir)
		if !errors.Is(err, os.ErrNotExist) || filepath.Dir(dir) == dir {
			break
		}
		dir = filepath.Dir(dir)
	}
	f, err := os.CreateTemp(dir, ".vrcvh-check-*")
	if err != nil {
		return false
	}
	err = f.Close()
	return os.Remove(f.Name()) == nil && err == nil
}
