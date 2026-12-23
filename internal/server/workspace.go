package server

import (
	"errors"
	"os"
	"path/filepath"
	"regexp"
)

var managedName = regexp.MustCompile(`^(work|session|extract)-[A-Za-z0-9_-]{12,128}$`)

func cleanWork(root string) error {
	if err := os.MkdirAll(root, 0700); err != nil {
		return err
	}
	info, err := os.Lstat(root)
	if err != nil || !info.IsDir() {
		return errors.New("unsafe session directory")
	}
	dir, err := os.OpenRoot(root)
	if err != nil {
		return err
	}
	defer dir.Close()
	entries, err := os.ReadDir(root)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.IsDir() && managedName.MatchString(entry.Name()) {
			if err := dir.RemoveAll(entry.Name()); err != nil {
				return err
			}
		}
	}
	return nil
}
func (s *Server) workDir() string { return filepath.Join(s.C.Storage.Temp, "vrcvh-work") }
