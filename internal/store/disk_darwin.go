package store

import (
	"errors"
	"golang.org/x/sys/unix"
)

func localDisk(dir string) error {
	var st unix.Statfs_t
	if err := unix.Statfs(dir, &st); err != nil {
		return err
	}
	if st.Flags&unix.MNT_LOCAL == 0 {
		return errors.New("SQLite WAL requires local storage")
	}
	return nil
}
