// Package process runs trusted tools without a shell and cancels their descendants.
package process

import (
	"context"
	"os/exec"
	"time"
)

func Command(ctx context.Context, name string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.WaitDelay = time.Second
	isolate(cmd)
	return cmd
}
