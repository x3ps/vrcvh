package protection

import (
	"fmt"
	"path/filepath"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

// State records the original file's attributes and DACL (including inheritance
// flags) as SDDL. Neither owner nor auditing information is changed.
type State struct {
	Volume     uint32 `json:"volume"`
	FileID     uint64 `json:"file_id"`
	Attributes uint32 `json:"attributes"`
	DACL       string `json:"dacl"`
}

const (
	deleteChild = 0x40 // FILE_DELETE_CHILD on a directory
	denyMask    = windows.FILE_WRITE_DATA | windows.FILE_APPEND_DATA | windows.FILE_WRITE_EA | windows.FILE_WRITE_ATTRIBUTES | windows.DELETE
	inspect     = windows.FILE_READ_ATTRIBUTES | windows.READ_CONTROL
	share       = windows.FILE_SHARE_READ | windows.FILE_SHARE_WRITE
)

func openFile(path string, access uint32) (windows.Handle, State, error) {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return 0, State{}, unavailable()
	}
	// Do not permit substitution while checking or changing the descriptor.
	h, err := windows.CreateFile(name, access, share, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return 0, State{}, unavailable()
	}
	var info windows.ByHandleFileInformation
	kind, err := windows.GetFileType(h)
	if err != nil || kind != windows.FILE_TYPE_DISK || windows.GetFileInformationByHandle(h, &info) != nil ||
		info.NumberOfLinks != 1 || info.FileAttributes&(windows.FILE_ATTRIBUTE_DIRECTORY|windows.FILE_ATTRIBUTE_REPARSE_POINT) != 0 {
		windows.CloseHandle(h)
		return 0, State{}, unavailable()
	}
	return h, State{
		Volume:     info.VolumeSerialNumber,
		FileID:     uint64(info.FileIndexHigh)<<32 | uint64(info.FileIndexLow),
		Attributes: info.FileAttributes,
	}, nil
}

// Ask Windows for the effective access of this token. A sharing violation,
// missing path or unsupported operation is not evidence that access is denied.
func denied(path string, mask, flags uint32) bool {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return false
	}
	h, err := windows.CreateFile(name, mask, share|windows.FILE_SHARE_DELETE, nil, windows.OPEN_EXISTING, flags, 0)
	if err == nil {
		windows.CloseHandle(h)
	}
	return err == windows.ERROR_ACCESS_DENIED
}

func parentSafe(path string) bool {
	// DELETE on a file and DELETE_CHILD on its parent are independent grants.
	return denied(filepath.Dir(path), deleteChild, windows.FILE_FLAG_BACKUP_SEMANTICS)
}

func dacl(h windows.Handle) string {
	sd, err := windows.GetSecurityInfo(h, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return ""
	}
	return sd.String()
}

// Prepend an explicit, non-inheriting deny for Everyone. Leave WRITE_DAC
// available to restore the file. Reject null or unrepresentable DACLs.
func withDeny(original string, mask uint32) *windows.SECURITY_DESCRIPTOR {
	i := strings.IndexByte(original, '(')
	if i < 2 || !strings.HasPrefix(original, "D:") {
		return nil
	}
	sd, err := windows.SecurityDescriptorFromString(original[:i] + fmt.Sprintf("(D;;0x%x;;;WD)", mask) + original[i:])
	if err != nil {
		return nil
	}
	return sd
}

func apply(h windows.Handle, sd *windows.SECURITY_DESCRIPTOR) bool {
	// Set exactly this file's DACL, without recalculating inherited entries.
	return windows.SetKernelObjectSecurity(h, windows.DACL_SECURITY_INFORMATION, sd) == nil && dacl(h) == sd.String()
}

func attributes(h windows.Handle, value uint32) bool {
	// FILE_BASIC_INFO: zero timestamps leave all times unchanged.
	info := struct {
		Times      [4]int64
		Attributes uint32
		Padding    uint32
	}{Attributes: value}
	if windows.SetFileInformationByHandle(h, windows.FileBasicInfo, (*byte)(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info))) != nil {
		return false
	}
	var got windows.ByHandleFileInformation
	return windows.GetFileInformationByHandle(h, &got) == nil && got.FileAttributes == value
}

func Set(path string) (State, error) {
	h, state, err := openFile(path, inspect|windows.WRITE_DAC|windows.FILE_WRITE_ATTRIBUTES)
	if err != nil {
		return State{}, err
	}
	defer windows.CloseHandle(h)
	if !parentSafe(path) {
		return State{}, unavailable()
	}
	state.DACL = dacl(h)
	original, err := windows.SecurityDescriptorFromString(state.DACL)
	if err != nil || original.String() != state.DACL {
		return State{}, unavailable()
	}
	protected := withDeny(state.DACL, denyMask)
	if protected == nil || protected.String() == state.DACL {
		return State{}, unavailable()
	}
	// The original handle keeps both rights for rollback after the deny ACE.
	if attributes(h, state.Attributes&^windows.FILE_ATTRIBUTE_NORMAL|windows.FILE_ATTRIBUTE_READONLY) && apply(h, protected) && Check(path, state) {
		return state, nil
	}
	restored := apply(h, original)
	if !attributes(h, state.Attributes) || !restored {
		return state, rollbackFailed()
	}
	return State{}, unavailable()
}

func matches(h windows.Handle, actual, state State) bool {
	protected := withDeny(state.DACL, denyMask)
	return actual.Volume == state.Volume && actual.FileID == state.FileID && protected != nil && dacl(h) == protected.String()
}

func Check(path string, state State) bool {
	h, actual, err := openFile(path, inspect)
	if err != nil {
		return false
	}
	defer windows.CloseHandle(h)
	if actual.Attributes&windows.FILE_ATTRIBUTE_READONLY == 0 || !matches(h, actual, state) || !parentSafe(path) {
		return false
	}
	for _, right := range []uint32{windows.FILE_WRITE_DATA, windows.FILE_APPEND_DATA, windows.FILE_WRITE_EA, windows.FILE_WRITE_ATTRIBUTES, windows.DELETE} {
		if !denied(path, right, windows.FILE_FLAG_OPEN_REPARSE_POINT) {
			return false
		}
	}
	return true
}

func Restore(path string, state State) error {
	h, actual, err := openFile(path, inspect|windows.WRITE_DAC)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(h)
	if !matches(h, actual, state) {
		return unavailable()
	}
	original, err := windows.SecurityDescriptorFromString(state.DACL)
	if err != nil || original.String() != state.DACL {
		return unavailable()
	}
	// Only once the original ACL is back can we open for WRITE_ATTRIBUTES.
	if apply(h, original) {
		attr, file, err := openFile(path, windows.FILE_WRITE_ATTRIBUTES|windows.FILE_READ_ATTRIBUTES)
		if err == nil {
			defer windows.CloseHandle(attr)
			if file.Volume == state.Volume && file.FileID == state.FileID && attributes(attr, state.Attributes) {
				return nil
			}
		}
	}
	if !apply(h, withDeny(state.DACL, denyMask)) {
		return rollbackFailed()
	}
	return unavailable()
}
