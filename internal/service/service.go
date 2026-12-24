// Package service manages a local systemd unit or Windows service. The service
// runs the same foreground server with its own cancellation context.
package service

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"unicode"
	"unicode/utf8"

	"vrcvh/internal/config"
)

const name = "vrcvh"

func Manage(ctx context.Context, action string, user bool, configPath string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	switch action {
	case "install":
		exe, err := installation(configPath)
		if err != nil {
			return "", err
		}
		return manage(ctx, action, user, exe, configPath)
	case "start", "stop", "restart", "status", "uninstall":
		return manage(ctx, action, user, "", "")
	default:
		return "", errors.New("unknown service action")
	}
}

func installation(configPath string) (string, error) {
	if !filepath.IsAbs(configPath) {
		return "", errors.New("service install requires --config with an absolute path")
	}
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	if runtime.GOOS == "linux" && os.Getenv("APPIMAGE") != "" && insideAppDir(exe, os.Getenv("APPDIR")) {
		return "", errors.New("service install cannot use a temporary AppImage path; run --appimage-extract in a permanent directory, then use squashfs-root/AppRun service install")
	}
	for _, path := range []string{exe, configPath} {
		if !filepath.IsAbs(path) || filepath.Clean(path) != path || !utf8.ValidString(path) || strings.IndexFunc(path, unicode.IsControl) >= 0 {
			return "", errors.New("invalid service path: use a clean absolute path without control characters")
		}
		// SCM expands environment references and can open network paths as
		// the service identity. Accept only literal local drive paths.
		if runtime.GOOS == "windows" && (len(filepath.VolumeName(path)) != 2 || strings.ContainsAny(path[2:], `:%"`)) {
			return "", errors.New("use a local drive path without environment references or alternate streams")
		}
		fi, err := os.Stat(path)
		if err != nil {
			return "", err
		}
		if !fi.Mode().IsRegular() {
			return "", errors.New("service executable and configuration must be regular files")
		}
	}
	_, err = config.Load(configPath)
	return exe, err
}

func insideAppDir(exe, dir string) bool {
	if !filepath.IsAbs(dir) {
		return false
	}
	root, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return false
	}
	rel, err := filepath.Rel(root, exe)
	return err == nil && rel != "." && filepath.IsLocal(rel)
}
