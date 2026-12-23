package installer

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

func digest(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// Empty digest means absent, never an empty file. Never follow a link at
// the destination, including Windows reparse points other than symlinks.
func hashFile(path string) (string, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() || reparse(info) {
		return "", fmt.Errorf("unsafe file: %s", path)
	}
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil {
		return "", err
	}
	if !os.SameFile(info, opened) {
		return "", changed(path)
	}
	hash := sha256.New()
	if _, err = io.Copy(hash, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

func changed(path string) error { return fmt.Errorf("file missing or changed: %s", path) }
func verify(path, want string) error {
	got, err := hashFile(path)
	if err != nil {
		return err
	}
	if got != want {
		return changed(path)
	}
	return nil
}

// Keep undo links on the volume being changed. A link preserves metadata
// (including Windows ACLs) and creation fails rather than replacing a backup.
type transaction struct {
	undo    []func() error
	cleanup []func() error
}

func (tx *transaction) finish(err *error) {
	if *err != nil {
		var rollback error
		for i := len(tx.undo) - 1; i >= 0; i-- {
			rollback = errors.Join(rollback, tx.undo[i]())
		}
		if rollback != nil {
			*err = errors.Join(*err, fmt.Errorf("rollback failed; files retained: %w", rollback))
			return
		}
	}
	for _, clean := range tx.cleanup {
		if e := clean(); e != nil && !errors.Is(e, os.ErrNotExist) {
			*err = errors.Join(*err, e)
		}
	}
}

func (tx *transaction) stage(path string, raw []byte, mode os.FileMode) (string, error) {
	f, err := os.CreateTemp(filepath.Dir(path), ".vrcvh-*")
	if err != nil {
		return "", err
	}
	name := f.Name()
	tx.cleanup = append(tx.cleanup, func() error { return os.Remove(name) })
	if _, err = f.Write(raw); err == nil {
		err = f.Chmod(mode)
	}
	if err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return "", err
	}
	return name, nil
}

func (tx *transaction) link(src, dst, sum string) error {
	if err := verify(src, sum); err != nil {
		return err
	}
	if err := os.Link(src, dst); err != nil {
		return err
	}
	tx.undo = append(tx.undo, func() error {
		if err := verify(dst, sum); err != nil {
			return err
		}
		return os.Remove(dst)
	})
	return verify(dst, sum)
}

// For replacement use a single rename. For creation use a no-clobber link,
// dropping the staging name before protection checks the target's link count.
func (tx *transaction) replace(path, before, staged, after string) error {
	if before == after {
		return nil
	}
	if err := verify(path, before); err != nil {
		return err
	}
	if before == "" {
		if err := tx.link(staged, path, after); err != nil {
			return err
		}
		return os.Remove(staged)
	}
	prior, err := tx.stage(path, nil, 0600)
	if err != nil {
		return err
	}
	if err = os.Remove(prior); err != nil {
		return err
	}
	if err = os.Link(path, prior); err != nil {
		return err
	}
	if err = verify(prior, before); err != nil {
		return err
	}
	if staged == "" {
		err = os.Remove(path)
	} else {
		err = os.Rename(staged, path)
	}
	if err != nil {
		return err
	}
	tx.undo = append(tx.undo, func() error {
		if err := verify(path, after); err != nil {
			return err
		}
		if err := verify(prior, before); err != nil {
			return err
		}
		return os.Rename(prior, path)
	})
	return verify(path, after)
}

func (tx *transaction) write(path, before string, raw []byte, mode os.FileMode) error {
	staged, err := tx.stage(path, raw, mode)
	if err != nil {
		return err
	}
	return tx.replace(path, before, staged, digest(raw))
}
