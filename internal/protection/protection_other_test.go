//go:build !linux && !windows

package protection

import "testing"

func TestUnsupportedProtection(t *testing.T) {
	path := sandbox(t)
	state, err := Set(path)
	expectUnavailable(t, err)
	if Check(path, state) {
		t.Fatal("unsupported platform reported protection")
	}
	expectUnavailable(t, Restore(path, state))
	verifyWritable(t, path)
}
