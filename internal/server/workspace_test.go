package server

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"vrcvh/internal/config"
)

func refuseStartup(t *testing.T, c config.Config, token string) error {
	t.Helper()
	s, err := New(c, token)
	if err == nil {
		s.Close()
		t.Fatal("unsafe startup succeeded")
	}
	return err
}

func TestRefuseStartupBeforeStorage(t *testing.T) {
	for _, tc := range []struct {
		name, document, token, legacy string
	}{
		{"invalid-token", "", "too-short", ""},
		{"invalid-policy", "[cookies]\ndefault='absent'", fixtureToken, ""},
		{"legacy-cache", "", fixtureToken, "cache/vrcvh-videos"},
		{"legacy-temp", "", fixtureToken, "temp/vrcvh-sessions"},
		{"legacy-database", "", fixtureToken, "data/vrcvh.db-wal"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			c := fixtureConfig(t, dir, tc.document)
			// A managed orphan would be removed by startup cleanup.
			keep := []string{filepath.Join(c.Storage.Temp, "vrcvh-work", "work-0123456789abcdef", "keep")}
			if tc.legacy != "" {
				path := filepath.Join(dir, tc.legacy)
				if !strings.HasSuffix(path, "-wal") {
					path = filepath.Join(path, "keep")
				}
				keep = append(keep, path)
			}
			for _, path := range keep {
				if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte("untouched"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			err := refuseStartup(t, c, tc.token)
			if tc.legacy != "" && !strings.Contains(err.Error(), "legacy storage detected") {
				t.Fatal(err)
			}
			for _, path := range keep {
				if data, err := os.ReadFile(path); err != nil || string(data) != "untouched" {
					t.Errorf("startup modified %s: %v", path, err)
				}
			}
			for _, path := range []string{filepath.Join(c.Storage.Data, "media.db"), c.Storage.KeyFile} {
				if _, err := os.Lstat(path); !os.IsNotExist(err) {
					t.Errorf("unexpected file %s: %v", path, err)
				}
			}
		})
	}
}

func TestRefuseMasterKeyReplacement(t *testing.T) {
	c := fixtureConfig(t, t.TempDir(), "")
	s, err := New(c, fixtureToken)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	path := c.Storage.KeyFile
	if err := os.Rename(path, path+".saved"); err != nil {
		t.Fatal(err)
	}
	refuseStartup(t, c, fixtureToken)
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatalf("missing key regenerated: %v", err)
	}
	if err := os.Rename(path+".saved", path); err != nil {
		t.Fatal(err)
	}
	key, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	key[0] ^= 1
	if err := os.WriteFile(path, key, 0600); err != nil {
		t.Fatal(err)
	}
	refuseStartup(t, c, fixtureToken)
	if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, key) {
		t.Fatal("mismatched key modified", err)
	}
	key[0] ^= 1
	if err := os.WriteFile(path, key, 0600); err != nil {
		t.Fatal(err)
	}
	// Failed startups must release the lock and preserve the original verifier.
	reopened, err := New(c, fixtureToken)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
}

func TestManagedCleanup(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	active := filepath.Join(root, "work-0123456789abcdef")
	if err := os.Mkdir(active, 0700); err != nil {
		t.Fatal(err)
	}
	keep := filepath.Join(outside, "keep")
	if err := os.WriteFile(keep, []byte("X"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(active, "linked")); err != nil {
		t.Skip(err)
	}
	foreign := filepath.Join(root, "foreign")
	if err := os.Mkdir(foreign, 0700); err != nil {
		t.Fatal(err)
	}
	if err := cleanWork(root); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(active); !os.IsNotExist(err) {
		t.Fatal("orphan remains")
	}
	for _, file := range []string{keep, foreign} {
		if _, err := os.Stat(file); err != nil {
			t.Fatal(err)
		}
	}
}
