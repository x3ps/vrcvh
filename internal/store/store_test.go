package store

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestLegacyStorage(t *testing.T) {
	for _, name := range []string{"vrcvh.db", "vrcvh.db-wal", "vrcvh.db-shm", "vrcvh.db-journal", "symlink"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, name)
			if name == "symlink" {
				path = filepath.Join(dir, "vrcvh.db")
				if err := os.Symlink("missing", path); err != nil {
					if runtime.GOOS == "windows" {
						t.Skip(err)
					}
					t.Fatal(err)
				}
			} else if err := os.WriteFile(path, []byte("legacy"), 0600); err != nil {
				t.Fatal(err)
			}
			s, err := Open(dir)
			if err == nil {
				s.Close()
				t.Fatal("opened legacy storage")
			}
			if err.Error() != "legacy storage detected; choose fresh storage directories" {
				t.Fatal(err)
			}
			for _, file := range []string{"media.db", "server.lock"} {
				if _, err := os.Lstat(filepath.Join(dir, file)); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("unexpected %s: %v", file, err)
				}
			}
			if name == "symlink" {
				if target, err := os.Readlink(path); err != nil || target != "missing" {
					t.Fatal("legacy link changed", err)
				}
			} else if data, err := os.ReadFile(path); err != nil || string(data) != "legacy" {
				t.Fatal("legacy file changed", err)
			}
		})
	}
}

func TestMediaSchema(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	var legacy string
	err = s.QueryRow(`SELECT coalesce(group_concat(name), '') FROM sqlite_schema WHERE type='table' AND
		name IN ('settings','settings_revision','users','tokens','web_sessions','bootstrap','cookie_profiles','proxy_secrets','history_opt_out')`).Scan(&legacy)
	if err != nil || legacy != "" {
		t.Fatal("legacy tables", legacy, err)
	}
	var dependencies int
	err = s.QueryRow(`SELECT count(*) FROM sqlite_schema AS s, pragma_foreign_key_list(s.name) AS fk
		WHERE s.type='table' AND fk."table" IN ('users','settings','cookie_profiles')`).Scan(&dependencies)
	if err != nil || dependencies != 0 {
		t.Fatal("unexpected foreign keys", dependencies, err)
	}
	if _, err := s.Exec(`UPDATE job_queue SET paused=1`); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "media.db")); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	var paused bool
	if err := reopened.QueryRow(`SELECT paused FROM job_queue`).Scan(&paused); err != nil || !paused {
		t.Fatal("lost queue state on restart", err)
	}
}

func TestStore(t *testing.T) {
	data := t.TempDir() + "/test?# path"
	s, err := Open(data)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if other, err := Open(data); err == nil {
		other.Close()
		t.Fatal("concurrent owner")
	}
	for key, want := range map[string]string{"foreign_keys": "1", "busy_timeout": "5000", "journal_mode": "wal"} {
		var value string
		if err = s.QueryRow("PRAGMA " + key).Scan(&value); err != nil || value != want {
			t.Fatal(key, value, err)
		}
	}
	if _, err = s.Exec("PRAGMA user_version=9999"); err != nil {
		t.Fatal(err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	if other, err := Open(data); err == nil {
		other.Close()
		t.Fatal("allowed downgrade")
	}
}
