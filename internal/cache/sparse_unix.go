//go:build !windows

package cache

import (
	"os"
	"path/filepath"
	"syscall"
)

func supportsSparse(file *os.File) bool {
	probe, err := os.CreateTemp(filepath.Dir(file.Name()), ".sparse-")
	if err != nil {
		return false
	}
	defer os.Remove(probe.Name())
	defer probe.Close()
	if _, err := probe.WriteAt([]byte{1}, blockSize); err != nil {
		return false
	}
	st, err := probe.Stat()
	if err != nil {
		return false
	}
	return st.Sys().(*syscall.Stat_t).Blocks*512 < blockSize
}
