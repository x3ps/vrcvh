package config

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

func gameTool(path string) bool {
	return strings.HasSuffix(strings.TrimSuffix(strings.ToLower(filepath.ToSlash(path)), ".exe"), "/vrchat/vrchat/tools/yt-dlp")
}

func executable(path string) (string, bool) {
	if gameTool(path) {
		return "", false
	}
	p, err := exec.LookPath(path)
	if err != nil {
		return "", false
	}
	actual, err := filepath.EvalSymlinks(p)
	return p, err == nil && !gameTool(actual)
}

func (t *Tools) resolve(base string) error {
	self, err := os.Executable()
	if err != nil {
		return errors.New("cannot locate executable")
	}
	adjacent := filepath.Join(filepath.Dir(self), "tools")
	cwd, _ := os.Getwd()
	current, _ := os.Stat(cwd)
	dirs := []string{adjacent}
	for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
		if !filepath.IsAbs(dir) {
			continue
		}
		if info, err := os.Stat(dir); err == nil && current != nil && !os.SameFile(info, current) {
			dirs = append(dirs, dir)
		}
	}
	for name, dst := range map[string]*string{"yt-dlp": &t.YtDlp, "ffmpeg": &t.FFmpeg, "ffprobe": &t.FFprobe, "deno": &t.Deno} {
		if *dst != "" {
			path := absolute(base, *dst)
			actual, _ := filepath.EvalSymlinks(path)
			if gameTool(path) || gameTool(actual) {
				return errors.New("VRChat Tools cannot supply server yt-dlp")
			}
			*dst = path
			continue
		}
		if runtime.GOOS == "windows" {
			name += ".exe"
		}
		// Clients need no local executables. Leave a missing tool at its trusted
		// absolute location so later exec calls can never fall back to cwd.
		*dst = filepath.Join(adjacent, name)
		for _, dir := range dirs {
			if path, ok := executable(filepath.Join(dir, name)); ok {
				*dst = path
				break
			}
		}
	}
	return nil
}
