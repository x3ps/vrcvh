package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

func TestInstallerClientConfig(t *testing.T) {
	dir := t.TempDir()
	for _, key := range []string{"HOME", "XDG_CONFIG_HOME", "APPDATA", "USERPROFILE"} {
		t.Setenv(key, dir)
	}
	if cfg, err := os.UserConfigDir(); err != nil || !strings.HasPrefix(cfg, dir) {
		t.Fatal("not sandboxed")
	}
	client := filepath.Join(dir, "client.toml")
	if err := os.WriteFile(client, []byte("[[backends]]\nname='local'\nurl='http://localhost:17654'\ntoken_env='CLIENT_TOKEN'\n"), 0600); err != nil {
		t.Fatal(err)
	}
	root := &cobra.Command{Use: "vrcvh"}
	root.PersistentFlags().String("config", "", "system TOML file")
	installerCommands(root)
	var buf bytes.Buffer
	root.SetOut(&buf)
	root.SetArgs([]string{"wrapper", "install", "vrchat", "--path", dir, "--config", client, "--dry-run"})
	if err := root.Execute(); err != nil || !strings.Contains(buf.String(), "yt-dlp.exe") {
		t.Fatal(buf.String(), err)
	}
}
