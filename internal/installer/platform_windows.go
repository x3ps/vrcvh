package installer

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

func platformTools() ([]string, error) {
	low, err := windows.KnownFolderPath(windows.FOLDERID_LocalAppDataLow, 0)
	if err != nil {
		return nil, err
	}
	return []string{filepath.Join(low, "VRChat", "VRChat", "Tools")}, nil
}

func reparse(fi os.FileInfo) bool {
	data, ok := fi.Sys().(*syscall.Win32FileAttributeData)
	return !ok || data.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0
}

func checkGameClosed() error {
	snapshot, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(snapshot)
	var proc windows.ProcessEntry32
	proc.Size = uint32(unsafe.Sizeof(proc))
	for err = windows.Process32First(snapshot, &proc); err == nil; err = windows.Process32Next(snapshot, &proc) {
		if strings.EqualFold(windows.UTF16ToString(proc.ExeFile[:]), "VRChat.exe") {
			return errGameRunning
		}
	}
	if errors.Is(err, windows.ERROR_NO_MORE_FILES) {
		return nil
	}
	return err
}
