package process

import (
	"context"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	"golang.org/x/sys/windows"
)

func isolate(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: windows.CREATE_NEW_PROCESS_GROUP}
	cmd.Cancel = func() error {
		// Use only the system utility, never a PATH or working-directory copy.
		if dir, err := windows.GetSystemDirectory(); err == nil {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			kill := exec.CommandContext(ctx, filepath.Join(dir, "taskkill.exe"), "/F", "/T", "/PID", strconv.Itoa(cmd.Process.Pid))
			kill.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
			if kill.Run() == nil {
				return nil
			}
		}
		return cmd.Process.Kill()
	}
}
