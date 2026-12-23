package service

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strings"

	"vrcvh/internal/config"
	"vrcvh/packaging/systemd"
)

const unitName = name + ".service"

func manage(ctx context.Context, action string, perUser bool, exe, configPath string) (string, error) {
	scope, dir := "--system", "/etc/systemd/system"
	if perUser {
		if os.Geteuid() == 0 {
			return "", errors.New("use --user from an unprivileged account")
		}
		base, err := os.UserConfigDir()
		if err != nil {
			return "", err
		}
		scope, dir = "--user", filepath.Join(base, "systemd", "user")
	} else if action != "status" {
		if os.Geteuid() != 0 {
			return "", errors.New("system service management requires administrator rights; use --user for your account")
		}
		if action == "install" {
			account, err := user.Lookup(name)
			if err != nil || account.Uid == "0" || account.Gid == "0" {
				return "", errors.New("create a dedicated unprivileged vrcvh account first")
			}
		}
	}
	ctl := func(args ...string) (string, error) {
		cmd := exec.CommandContext(ctx, "systemctl", append([]string{scope, "--no-pager", "--no-ask-password"}, args...)...)
		cmd.Env = config.ChildEnv()
		out, err := cmd.Output()
		if err != nil {
			var exit *exec.ExitError
			if errors.As(err, &exit) && len(exit.Stderr) > 0 {
				return "", fmt.Errorf("systemctl %s: %s", args[0], strings.TrimSpace(string(exit.Stderr)))
			}
			return "", fmt.Errorf("systemctl %s: %w", args[0], err)
		}
		return strings.TrimSpace(string(out)), nil
	}
	return systemdAction(action, filepath.Join(dir, unitName), perUser, exe, configPath, ctl)
}

func renderUnit(perUser bool, exe, configPath string) (string, error) {
	unit := systemd.System
	if perUser {
		unit = systemd.User
	}
	// systemd expands specifiers even in quoted arguments. Its ':' command
	// prefix disables environment substitution; no shell is involved.
	if strings.ContainsAny(exe, `"'\\`) {
		return "", errors.New("systemd executable path cannot contain quotes or backslashes")
	}
	escape := strings.NewReplacer("%", "%%", `\`, `\\`, `"`, `\"`)
	prefix, rest, ok := strings.Cut(unit, "\nExecStart=")
	if !ok {
		return "", errors.New("invalid service template")
	}
	_, suffix, _ := strings.Cut(rest, "\n")
	return fmt.Sprintf("%s\nExecStart=\":%s\" serve --config \"%s\"\n%s", prefix, escape.Replace(exe), escape.Replace(configPath), suffix), nil
}

func systemdAction(action, path string, perUser bool, exe, configPath string, ctl func(...string) (string, error)) (string, error) {
	switch action {
	case "install":
		text, err := renderUnit(perUser, exe, configPath)
		if err != nil {
			return "", err
		}
		if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
			return "", err
		}
		f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0644)
		if err != nil {
			return "", err
		}
		_, err = f.WriteString(text)
		err = errors.Join(err, f.Close())
		if err == nil {
			_, err = ctl("enable", unitName) // also reloads the manager
		}
		if err != nil {
			return "", errors.Join(err, os.Remove(path))
		}
		return "installed", nil
	case "uninstall":
		fi, err := os.Lstat(path)
		if err != nil {
			return "", err
		}
		if !fi.Mode().IsRegular() || fi.Size() > 64<<10 {
			return "", errors.New("not a managed vrcvh service unit")
		}
		text, err := os.ReadFile(path)
		if err != nil {
			return "", err
		}
		if !strings.HasPrefix(string(text), "# Managed by vrcvh service\n") {
			return "", errors.New("not a managed vrcvh service unit")
		}
		if _, err = ctl("stop", unitName); err != nil {
			return "", err
		}
		if _, err = ctl("disable", unitName); err != nil {
			return "", err
		}
		if err = os.Remove(path); err != nil {
			return "", err
		}
		_, err = ctl("daemon-reload")
		return "uninstalled", err
	case "status":
		out, err := ctl("show", "--property=LoadState,ActiveState", unitName)
		if err != nil {
			return "", err
		}
		var state string
		for line := range strings.SplitSeq(out, "\n") {
			if line == "LoadState=not-found" {
				return "not installed", nil
			}
			if s, ok := strings.CutPrefix(line, "ActiveState="); ok {
				state = s
			}
		}
		if state == "" {
			return "", errors.New("missing systemd service state")
		}
		return state, nil
	default:
		if _, err := ctl(action, unitName); err != nil {
			return "", err
		}
		if action == "stop" {
			return "stopped", nil
		}
		return "started", nil
	}
}
