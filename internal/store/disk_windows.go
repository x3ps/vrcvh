package store

import (
	"errors"
	"golang.org/x/sys/windows"
	"path/filepath"
)

func localDisk(dir string) error {
	root, err := windows.UTF16PtrFromString(filepath.VolumeName(dir) + `\`)
	if err != nil {
		return err
	}
	if windows.GetDriveType(root) == windows.DRIVE_REMOTE {
		return errors.New("SQLite WAL requires local storage")
	}
	return nil
}
