package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestPrivateKeyAndAliasedStorage(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	c, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if err = os.Mkdir(filepath.Dir(c.Storage.KeyFile), 0700); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(c.Storage.KeyFile, make([]byte, 31), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = Load(""); err == nil {
		t.Fatal("accepted truncated key")
	}
	if err = os.WriteFile(c.Storage.KeyFile, make([]byte, 32), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = Load(""); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS == "windows" {
		return
	}
	if err = os.Chmod(c.Storage.KeyFile, 0644); err != nil {
		t.Fatal(err)
	}
	if _, err = Load(""); err == nil {
		t.Fatal("accepted shared key")
	}
	if err = os.Chmod(c.Storage.KeyFile, 0600); err != nil {
		t.Fatal(err)
	}
	if err = os.Mkdir(c.Storage.Data, 0700); err != nil {
		t.Fatal(err)
	}
	if err = os.Symlink(c.Storage.Data, "alias"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile("config.toml", []byte(`storage.temp="alias/work"`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = Load(""); err == nil {
		t.Fatal("temp can overwrite data via a symlink")
	}
}

func TestDiscoveryAvoidsGameAndCWD(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix executable permissions")
	}
	dir := t.TempDir()
	t.Chdir(dir)
	game := filepath.Join(dir, "VRChat", "VRChat", "Tools")
	trusted := filepath.Join(dir, "trusted")
	for _, p := range []string{dir, game, trusted} {
		if err := os.MkdirAll(p, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(p, "yt-dlp"), nil, 0700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", strings.Join([]string{".", dir, game, trusted}, string(os.PathListSeparator)))
	c, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if c.Tools.YtDlp != filepath.Join(trusted, "yt-dlp") {
		t.Fatal("unsafe PATH resolution")
	}
	if err := os.WriteFile("config.toml", []byte(`tools.yt_dlp="VRChat/VRChat/Tools/yt-dlp"`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = Load(""); err == nil {
		t.Fatal("allowed VRChat wrapper as server tool")
	}
}

func TestProbeEnvironment(t *testing.T) {
	if os.Args[len(os.Args)-1] == "probe-child" {
		if os.Getenv("VRCVH_TEST_PROBE") != "child" {
			t.Fatal("probe lost the rest of the environment")
		}
		for _, key := range []string{"VRCVH_TOKEN", "vrcvh_token"} {
			if _, ok := os.LookupEnv(key); ok {
				t.Fatal("probe inherited token")
			}
		}
		return
	}
	t.Setenv("VRCVH_TEST_PROBE", "child")
	t.Setenv("VRCVH_TOKEN", "test-token")
	t.Setenv("vrcvh_token", "case-insensitive")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if _, code := probe(t.Context(), exe, "-test.run=^TestProbeEnvironment$", "--", "probe-child"); code != 0 {
		t.Fatalf("diagnostic child exited with %d", code)
	}
}

func TestLocalURL(t *testing.T) {
	for _, listen := range []string{"localhost:8000", "127.1.2.3:8000", "[::1]:8000"} {
		s := Server{Listen: listen, PublicURL: "https://media.example"}
		if got, err := s.LocalURL(); err != nil || got != "http://"+listen {
			t.Errorf("LocalURL for %s: %q, %v", listen, got, err)
		}
	}
	for _, listen := range []string{":8000", "0.0.0.0:8000", "[::]:8000", "media.example:8000"} {
		if _, err := (Server{Listen: listen}).LocalURL(); err == nil {
			t.Errorf("implicit client allowed for %s", listen)
		}
	}
}

func TestDoctorLocalTools(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("HTTPS_PROXY", "http://example:secret42@127.0.0.1:19090")
	c, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	c.Server.Listen = "127.0.0.1:0"
	checks := Diagnose(t.Context(), c)
	b, err := json.Marshal(checks)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "secret42") {
		t.Fatal("proxy credentials exposed")
	}
	for _, check := range checks {
		if !check.OK {
			t.Errorf("%s: %s", check.Name, check.Detail)
		}
	}
}
