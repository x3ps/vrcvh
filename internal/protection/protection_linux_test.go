package protection

import (
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

func flagsOf(t *testing.T, path string) int {
	t.Helper()
	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	flags, err := unix.IoctlGetInt(int(file.Fd()), unix.FS_IOC_GETFLAGS)
	if err != nil {
		t.Skipf("FS_IOC_GETFLAGS not supported: %v", err)
	}
	return flags
}

func TestImmutableRestoration(t *testing.T) {
	path := sandbox(t)
	parent := filepath.Dir(path)
	file, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	before, parentFlags := flagsOf(t, path), flagsOf(t, parent)
	state, err := Set(path)
	if err != nil {
		expectUnavailable(t, err)
		// Distinguish lack of CAP_LINUX_IMMUTABLE/filesystem support from a
		// failed implementation on a host that can actually set the flag.
		f, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		if unix.IoctlSetPointerInt(int(f.Fd()), unix.FS_IOC_SETFLAGS, before|immutable) == nil {
			if err := unix.IoctlSetPointerInt(int(f.Fd()), unix.FS_IOC_SETFLAGS, before); err != nil {
				t.Fatal(err)
			}
			t.Fatal("Set failed despite immutable support")
		}
		t.Log("immutable unavailable; checking refusal leaves permissions unchanged")
	} else {
		exerciseProtection(t, path, state)
	}
	after, err := os.Stat(path)
	if err != nil || after.Mode() != file.Mode() || flagsOf(t, path) != before || flagsOf(t, parent) != parentFlags {
		t.Fatalf("mode or flags changed: %v", err)
	}
	verifyWritable(t, path)
}
