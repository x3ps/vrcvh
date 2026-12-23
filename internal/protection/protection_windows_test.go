package protection

import (
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/windows"
)

// Change only the test-owned temporary directory's non-inheriting ACEs. Explicit
// grants/denies avoid depending on the test runner's profile inheritance.
func fixtureParent(t *testing.T, path string) func(bool) string {
	t.Helper()
	parent := filepath.Dir(path)
	name, err := windows.UTF16PtrFromString(parent)
	if err != nil {
		t.Fatal(err)
	}
	h, err := windows.CreateFile(name, windows.READ_CONTROL|windows.WRITE_DAC, share|windows.FILE_SHARE_DELETE, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { windows.CloseHandle(h) })
	original, err := windows.GetSecurityInfo(h, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := windows.SetKernelObjectSecurity(h, windows.DACL_SECURITY_INFORMATION, original); err != nil {
			t.Error(err)
		}
	})
	s := original.String()
	i := strings.IndexByte(s, '(')
	if i < 2 {
		t.Fatalf("expected temporary folder with a DACL, got %q", s)
	}
	return func(allow bool) string {
		t.Helper()
		ace := "(D;;0x40;;;WD)"
		if allow {
			ace = "(A;;0x40;;;WD)"
		}
		sd, err := windows.SecurityDescriptorFromString(s[:i] + ace + s[i:])
		if err != nil {
			t.Fatal(err)
		}
		if err := windows.SetKernelObjectSecurity(h, windows.DACL_SECURITY_INFORMATION, sd); err != nil {
			t.Fatal(err)
		}
		return folderDACL(t, path)
	}
}

func folderDACL(t *testing.T, path string) string {
	t.Helper()
	sd, err := windows.GetNamedSecurityInfo(filepath.Dir(path), windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		t.Fatal(err)
	}
	return sd.String()
}

func snapshot(t *testing.T, path string) State {
	t.Helper()
	h, file, err := openFile(path, inspect)
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(h)
	file.DACL = dacl(h)
	return file
}

func TestWindowsRestoresDACLAndAttributes(t *testing.T) {
	path := sandbox(t)
	parent := fixtureParent(t, path)(false)
	before := snapshot(t, path)
	state, err := Set(path)
	if err != nil {
		t.Fatal(err)
	}
	exerciseProtection(t, path, state)
	if snapshot(t, path) != before || folderDACL(t, path) != parent {
		t.Fatal("DACL or file attributes changed after restore")
	}
	verifyWritable(t, path)
}

func TestWindowsDeleteChild(t *testing.T) {
	path := sandbox(t)
	setParent := fixtureParent(t, path)
	parent := setParent(true)
	before := snapshot(t, path)
	_, err := Set(path)
	expectUnavailable(t, err)
	if snapshot(t, path) != before || folderDACL(t, path) != parent {
		t.Fatal("file or directory changed on refusal")
	}
	setParent(false)
	state, err := Set(path)
	if err != nil {
		t.Fatal(err)
	}
	parent = setParent(true)
	if Check(path, state) {
		t.Error("protection reported despite new directory DELETE_CHILD grant")
	}
	if err := Restore(path, state); err != nil {
		t.Fatal(err)
	}
	if snapshot(t, path) != before || folderDACL(t, path) != parent {
		t.Fatal("changed parent or failed to restore file")
	}
	verifyWritable(t, path)
}
