//go:build !windows

package installer

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

func platformTools() ([]string, error) {
	if runtime.GOOS != "linux" {
		return nil, errors.New("automatic VRChat discovery unsupported; specify --path or --target")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	return steamTools(home), nil
}

func reparse(os.FileInfo) bool { return false }

func checkGameClosed() error {
	if runtime.GOOS != "linux" {
		return nil
	}
	names, err := filepath.Glob("/proc/[0-9]*/comm")
	if err != nil {
		return err
	}
	for _, name := range names {
		comm, err := os.ReadFile(name)
		if err == nil && strings.EqualFold(strings.TrimSpace(string(comm)), "VRChat.exe") {
			return errGameRunning
		}
	}
	return nil
}
