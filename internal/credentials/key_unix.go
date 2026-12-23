//go:build !windows

package credentials

import "os"

func createPrivate(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
}

func private(f *os.File) bool {
	info, err := f.Stat()
	return err == nil && (info.Mode().Perm() == 0400 || info.Mode().Perm() == 0600)
}
