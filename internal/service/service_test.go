package service

import (
	"os"
	"path/filepath"
	"testing"
)

func TestRejectInvalidServiceConfig(t *testing.T) {
	dir := t.TempDir()
	invalid := filepath.Join(dir, "broken.toml")
	if err := os.WriteFile(invalid, []byte("[invalid"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"", "config.toml", dir, invalid, filepath.Join(dir, "missing.toml")} {
		if _, err := installation(path); err == nil {
			t.Fatalf("accepted invalid service configuration %q", path)
		}
	}
}
