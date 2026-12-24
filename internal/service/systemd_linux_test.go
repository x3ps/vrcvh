package service

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"vrcvh/internal/config"
)

func TestAppImageServiceInstallation(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "config.toml")
	if err := os.WriteFile(path, []byte("# defaults\n"), 0600); err != nil {
		t.Fatal(err)
	}
	root := filepath.Dir(exe)
	link := filepath.Join(dir, "AppDir")
	if err := os.Symlink(root, link); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		image, appDir string
		reject        bool
	}{
		{"/release/vrcvh.AppImage", root, true},
		{"/release/vrcvh.AppImage", link, true},
		{"", "", false},
		{"", root, false},
		{"/other.AppImage", "", false},
		{"/other.AppImage", dir, false},
		{"/other.AppImage", ".", false},
		{"/other.AppImage", filepath.Join(dir, "missing"), false},
	} {
		t.Setenv("APPIMAGE", tc.image)
		t.Setenv("APPDIR", tc.appDir)
		got, err := installation(path)
		if tc.reject {
			if err == nil || !strings.Contains(err.Error(), "--appimage-extract") || !strings.Contains(err.Error(), "squashfs-root/AppRun service install") {
				t.Fatalf("APPDIR=%q: expected permanent extraction instructions, got %v", tc.appDir, err)
			}
		} else if err != nil || got != exe {
			t.Fatalf("APPIMAGE=%q APPDIR=%q: got %q, %v; want %q", tc.image, tc.appDir, got, err, exe)
		}
	}
}

func TestSystemctlWithoutToken(t *testing.T) {
	dir := t.TempDir()
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Fatal(err)
	}
	script := "#!" + sh + `
if [ "${VRCVH_TOKEN+x}" = x ]; then exit 1; fi
echo ActiveState=active
`
	if err := os.WriteFile(filepath.Join(dir, "systemctl"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	t.Setenv("VRCVH_TOKEN", "service-test-marker")
	if state, err := Manage(t.Context(), "status", false, ""); err != nil || state != "active" {
		t.Fatalf("systemctl did not run without the token: %v, %q", err, state)
	}
}

func TestSystemdUnitPaths(t *testing.T) {
	analyze, err := exec.LookPath("systemd-analyze")
	if err != nil {
		t.Skip("requires systemd-analyze")
	}
	dir := t.TempDir()
	exe := filepath.Join(dir, `video helper %n $HOME`)
	if err := os.Symlink(analyze, exe); err != nil {
		t.Fatal(err)
	}
	for _, perUser := range []bool{false, true} {
		text, err := renderUnit(perUser, exe, filepath.Join(dir, `a "quoted" $HOME %h \ path.toml`))
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, unitName)
		if err := os.WriteFile(path, []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
		scope, env := "system", "/etc/vrcvh/token.env"
		if perUser {
			scope, env = "user", "%h/.config/vrcvh/token.env"
		}
		if !strings.Contains(text, "\nEnvironmentFile="+env+"\n") {
			t.Fatalf("%s service missing required token file", scope)
		}
		cmd := exec.CommandContext(t.Context(), analyze, "--"+scope, "--generators=no", "--man=no", "--recursive-errors=no", "verify", path)
		cmd.Env = append(config.ChildEnv(), "HOME="+dir, "XDG_RUNTIME_DIR="+dir, "XDG_CONFIG_HOME="+dir, "SYSTEMD_UNIT_PATH="+dir+":"+filepath.Join(filepath.Dir(analyze), "..", "lib/systemd", scope)+":")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%s unit verification failed: %v: %s", scope, err, out)
		}
	}
}

func TestSystemdLifecycle(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, unitName)
	config := filepath.Join(dir, "settings.toml")
	if err := os.WriteFile(config, []byte("# retain"), 0600); err != nil {
		t.Fatal(err)
	}
	var actions []string
	var fail string
	run := func(action string) (string, error) {
		return systemdAction(action, path, true, "/opt/bin/vrcvh", config, func(args ...string) (string, error) {
			actions = append(actions, args[0])
			if args[0] == fail {
				return "", errors.New("systemd rejected operation")
			}
			return "LoadState=loaded\nActiveState=active", nil
		})
	}
	fail = "enable"
	if _, err := run("install"); err == nil {
		t.Fatal("ignored failed enable")
	}
	fail = ""
	if _, err := run("install"); err != nil {
		t.Fatal(err)
	}
	if _, err := run("install"); !errors.Is(err, os.ErrExist) {
		t.Fatalf("overwrote installed unit: %v", err)
	}
	if state, err := run("status"); err != nil || state != "active" {
		t.Fatalf("status %q: %v", state, err)
	}
	fail = "stop"
	if _, err := run("uninstall"); err == nil {
		t.Fatal("ignored failed stop")
	}
	fail = ""
	if _, err := run("uninstall"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unit not removed: %v", err)
	}
	if data, err := os.ReadFile(config); err != nil || string(data) != "# retain" {
		t.Fatalf("configuration changed: %q, %v", data, err)
	}
	if !slices.Equal(actions, []string{"enable", "enable", "show", "stop", "stop", "disable", "daemon-reload"}) {
		t.Fatalf("unsafe manager lifecycle: %s", strings.Join(actions, " "))
	}
}

func TestSystemdRejectsForeignUnit(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, unitName)
	other := filepath.Join(dir, "other.service")
	if err := os.WriteFile(other, []byte("[Service]\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(other, path); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{path, other} {
		for _, action := range []string{"install", "uninstall"} {
			_, err := systemdAction(action, p, false, "/opt/bin/vrcvh", "/etc/vrcvh.toml", func(...string) (string, error) {
				t.Fatal("changed foreign service")
				return "", nil
			})
			if err == nil {
				t.Fatal("accepted foreign unit")
			}
		}
	}
}
