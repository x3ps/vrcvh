package integration_test

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"vrcvh/internal/api"
	"vrcvh/internal/installer"
)

const installBackend = "http://127.0.0.1:17654"

func installerSandbox(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	for _, key := range []string{"APPDATA", "XDG_CONFIG_HOME", "HOME", "USERPROFILE"} {
		t.Setenv(key, root)
	}
	cfg, err := os.UserConfigDir()
	if err != nil || !strings.HasPrefix(cfg, root) {
		t.Fatalf("unsafe user config directory %q: %v", cfg, err)
	}
	tools := filepath.Join(root, "VRChat Tools")
	if err = os.Mkdir(tools, 0700); err != nil {
		t.Fatal(err)
	}
	return tools
}

func installerWrite(t *testing.T, p string, raw []byte) {
	t.Helper()
	if err := os.WriteFile(p, raw, 0700); err != nil {
		t.Fatal(err)
	}
}
func installerRead(t *testing.T, p string) []byte {
	t.Helper()
	data, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return data
}
func installerAbsent(t *testing.T, paths ...string) {
	t.Helper()
	for _, p := range paths {
		if _, err := os.Lstat(p); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected absence: %s (%v)", p, err)
		}
	}
}
func installerRun(t *testing.T, op string, o installer.Options) installer.Result {
	t.Helper()
	r, err := installer.Run(op, o)
	if err != nil {
		t.Fatal(op, err)
	}
	return r
}

func TestInstallerLifecycle(t *testing.T) {
	tools := installerSandbox(t)
	target := filepath.Join(tools, "yt-dlp.exe")
	backup := filepath.Join(tools, "yt-dlp.original.exe")
	cfg := filepath.Join(tools, "vrcvh.toml")
	original := []byte("original\x00resolver")
	installerWrite(t, target, original)
	info, err := os.Stat(target)
	if err != nil {
		t.Fatal(err)
	}
	o := installer.Options{Path: tools, Backend: installBackend, DryRun: true}
	preview := installerRun(t, "install", o)
	installerAbsent(t, backup, cfg, filepath.Dir(preview.Journal))
	if !bytes.Equal(installerRead(t, target), original) {
		t.Fatal("dry run changed target")
	}
	o.DryRun = false
	installed := installerRun(t, "install", o)
	if !strings.Contains(string(installerRead(t, cfg)), "VRCVH_TOKEN") || !bytes.Equal(installerRead(t, backup), original) {
		t.Fatal("missing credentials reference or backup")
	}
	wrapper := installerRead(t, target)
	if !bytes.HasPrefix(wrapper, []byte("MZ")) {
		t.Fatal("expected embedded Windows PE")
	}
	installerRun(t, "install", o)
	installerWrite(t, backup, []byte("different"))
	if _, err = installer.Run("uninstall", installer.Options{Force: true}); err == nil || !bytes.Equal(installerRead(t, target), wrapper) {
		t.Fatal("untrusted backup restored")
	}
	installerWrite(t, backup, original)
	installerWrite(t, target, []byte("other resolver"))
	for _, action := range []string{"update", "repair", "uninstall"} {
		if _, err = installer.Run(action, installer.Options{Force: true}); err == nil || string(installerRead(t, target)) != "other resolver" {
			t.Fatal("overwrote unknown target:", action)
		}
	}
	if err = os.Remove(target); err != nil {
		t.Fatal(err)
	}
	installerRun(t, "repair", installer.Options{})
	if !bytes.Equal(installerRead(t, target), wrapper) {
		t.Fatal("failed to restore missing wrapper")
	}
	custom := filepath.Join(tools, "custom.exe")
	updated := append(wrapper, []byte("new build")...)
	installerWrite(t, custom, updated)
	installerRun(t, "update", installer.Options{Source: custom})
	status := installerRun(t, "status", installer.Options{})
	if status.Digest == installed.Digest || !bytes.Equal(installerRead(t, target), updated) {
		t.Fatal("did not update to custom PE")
	}
	installerRun(t, "uninstall", installer.Options{})
	restored, err := os.Stat(target)
	if err != nil || !os.SameFile(info, restored) || !bytes.Equal(installerRead(t, target), original) {
		t.Fatal("lost original file or metadata", err)
	}
	installerAbsent(t, backup, cfg, installed.Journal)
}

func TestInstallerConflictsAndAbsentOriginal(t *testing.T) {
	tools := installerSandbox(t)
	target := filepath.Join(tools, "custom.exe")
	cfg := filepath.Join(tools, "vrcvh.toml")
	backup := filepath.Join(tools, "yt-dlp.original.exe")
	options := installer.Options{Target: target, Backend: installBackend}
	installerWrite(t, cfg, []byte("unrelated"))
	if _, err := installer.Run("install", options); err == nil || string(installerRead(t, cfg)) != "unrelated" {
		t.Fatal("clobbered foreign configuration")
	}
	installerAbsent(t, target, backup)
	if err := os.Remove(cfg); err != nil {
		t.Fatal(err)
	}
	installerWrite(t, backup, []byte("foreign"))
	if _, err := installer.Run("install", options); err == nil {
		t.Fatal("accepted foreign backup")
	}
	installerAbsent(t, target, cfg)
	options.Source = backup
	if err := os.Rename(backup, backup+".invalid"); err != nil {
		t.Fatal(err)
	}
	options.Source += ".invalid"
	if _, err := installer.Run("install", options); err == nil {
		t.Fatal("accepted invalid PE")
	}
	if runtime.GOOS != "windows" {
		if err := os.Symlink(options.Source, target); err != nil {
			t.Fatal(err)
		}
		if _, err := installer.Run("install", installer.Options{Target: target, Backend: installBackend}); err == nil {
			t.Fatal("accepted symlink")
		}
		if err := os.Remove(target); err != nil {
			t.Fatal(err)
		}
	}
	client := []byte("[[backends]]\nname='home'\nurl='https://example.org'\ntoken_env='MY_TOKEN'\n")
	installerWrite(t, cfg, client)
	installerRun(t, "install", installer.Options{Target: target, Config: cfg})
	installerAbsent(t, backup)
	installerRun(t, "uninstall", installer.Options{})
	installerAbsent(t, target, backup)
	if !bytes.Equal(installerRead(t, cfg), client) {
		t.Fatal("removed original configuration")
	}
}

func TestInstallerProtectionRollback(t *testing.T) {
	tools := installerSandbox(t)
	target := filepath.Join(tools, "yt-dlp.exe")
	original := []byte("keep me")
	installerWrite(t, target, original)
	r, err := installer.Run("install", installer.Options{Path: tools, Backend: installBackend, Protect: true})
	if err != nil {
		var e *api.Error
		if !errors.As(err, &e) || e.Code != "protection_unavailable" {
			t.Fatal(err)
		}
		installerAbsent(t, r.Journal, filepath.Join(tools, "vrcvh.toml"), filepath.Join(tools, "yt-dlp.original.exe"))
	} else {
		_, blocked := installer.Run("uninstall", installer.Options{})
		installerRun(t, "uninstall", installer.Options{Force: true})
		if blocked == nil {
			t.Fatal("protected uninstall without force")
		}
	}
	if !bytes.Equal(installerRead(t, target), original) {
		t.Fatal("protection operation lost original")
	}
}

func TestInstallerSteamDiscovery(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Proton only")
	}
	library := installerSandbox(t)
	steam := filepath.Join(os.Getenv("HOME"), ".var/app/com.valvesoftware.Steam/.local/share/Steam/steamapps")
	suffix := "compatdata/438100/pfx/drive_c/users/steamuser/AppData/LocalLow/VRChat/VRChat/Tools"
	tools := filepath.Join(library, "steamapps", suffix)
	for _, dir := range []string{steam, tools} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	installerWrite(t, filepath.Join(steam, "libraryfolders.vdf"), []byte("\"libraryfolders\"\n{\n\"1\"\n{\n\t\"path\"\t\""+library+"\"\n}\n}\n"))
	o := installer.Options{Backend: installBackend, DryRun: true}
	if installerRun(t, "install", o).Target != filepath.Join(tools, "yt-dlp.exe") {
		t.Fatal("did not discover Flatpak library")
	}
	if err := os.MkdirAll(filepath.Join(steam, suffix), 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := installer.Run("install", o); err == nil {
		t.Fatal("ambiguous discovery accepted")
	}
}
