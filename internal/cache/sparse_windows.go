package cache

import (
	"golang.org/x/sys/windows"
	"os"
)

func supportsSparse(file *os.File) bool {
	const fsctlSetSparse = 0x900c4
	var returned uint32
	return windows.DeviceIoControl(windows.Handle(file.Fd()), fsctlSetSparse, nil, 0, nil, 0, &returned, nil) == nil
}
