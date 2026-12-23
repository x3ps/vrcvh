package store

import (
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/gofrs/flock"
	_ "modernc.org/sqlite"
)

//go:embed migrations/*.sql
var schema embed.FS

type Store struct {
	*sql.DB
	lock *flock.Flock
}

// CheckLegacy refuses even dangling symlinks at legacy storage locations.
func CheckLegacy(paths ...string) error {
	for _, path := range paths {
		_, err := os.Lstat(path)
		if err == nil {
			return errors.New("legacy storage detected; choose fresh storage directories")
		}
		if !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

func Open(data string) (*Store, error) {
	dir, err := filepath.Abs(data)
	if err != nil {
		return nil, err
	}
	legacy := filepath.Join(dir, "vrcvh.db")
	if err = CheckLegacy(legacy, legacy+"-wal", legacy+"-shm", legacy+"-journal"); err != nil {
		return nil, err
	}
	if err = os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	if err = localDisk(dir); err != nil {
		return nil, err
	}
	lock := flock.New(filepath.Join(dir, "server.lock"))
	ok, err := lock.TryLock()
	if err != nil || !ok {
		return nil, errors.New("data directory locked or inaccessible")
	}
	path := filepath.ToSlash(filepath.Join(dir, "media.db"))
	if runtime.GOOS == "windows" {
		path = "/" + path
	}
	u := url.URL{Scheme: "file", Path: path, RawQuery: "_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=synchronous(FULL)&_txlock=immediate"}
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		lock.Close()
		return nil, err
	}
	db.SetMaxOpenConns(1)
	s := &Store{db, lock}
	if err = s.migrate(); err != nil {
		s.Close()
		return nil, err
	}
	return s, nil
}
func (s *Store) Close() error { return errors.Join(s.DB.Close(), s.lock.Close()) }
func (s *Store) migrate() error {
	var version string
	if err := s.QueryRow("SELECT sqlite_version()").Scan(&version); err != nil {
		return errors.New("cannot access SQLite database")
	}
	var major, minor, patch int
	if n, _ := fmt.Sscanf(version, "%d.%d.%d", &major, &minor, &patch); n != 3 || major*1000000+minor*1000+patch < 3051003 {
		return errors.New("SQLite 3.51.3 or later required")
	}
	files, err := schema.ReadDir("migrations")
	if err != nil {
		return err
	}
	var current int
	if err = s.QueryRow("PRAGMA user_version").Scan(&current); err != nil {
		return err
	}
	if current < 0 || current > len(files) {
		return errors.New("incompatible database version; downgrade refused")
	}
	for i, f := range files {
		if !strings.HasPrefix(f.Name(), fmt.Sprintf("%03d_", i+1)) {
			return errors.New("non-contiguous migrations")
		}
		if i < current {
			continue
		}
		sqlText, err := schema.ReadFile("migrations/" + f.Name())
		if err != nil {
			return err
		}
		tx, err := s.Begin()
		if err != nil {
			return err
		}
		if _, err = tx.Exec(string(sqlText)); err == nil {
			_, err = tx.Exec(fmt.Sprintf("PRAGMA user_version=%d", i+1))
		}
		if err != nil {
			tx.Rollback()
			return fmt.Errorf("migration %s: %w", f.Name(), err)
		}
		if err = tx.Commit(); err != nil {
			return err
		}
	}
	return nil
}
