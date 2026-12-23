package protection

import "golang.org/x/sys/unix"

// State identifies the inode on which we set FS_IMMUTABLE_FL. We never take
// ownership of an existing immutable flag or overwrite unrelated file flags.
type State struct {
	Device uint64 `json:"device"`
	Inode  uint64 `json:"inode"`
}

// Linux UAPI linux/fs.h: FS_IMMUTABLE_FL. Unlike chmod, this blocks unlink
// and replacement even for callers with write access to the parent directory.
const immutable = 0x10

func openFile(path string) (int, State, int, error) {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NONBLOCK|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return -1, State{}, 0, unavailable()
	}
	var st unix.Stat_t
	if unix.Fstat(fd, &st) == nil && st.Mode&unix.S_IFMT == unix.S_IFREG && st.Nlink == 1 {
		if flags, err := unix.IoctlGetInt(fd, unix.FS_IOC_GETFLAGS); err == nil {
			return fd, State{uint64(st.Dev), st.Ino}, flags, nil
		}
	}
	unix.Close(fd)
	return -1, State{}, 0, unavailable()
}

func setImmutable(fd, flags int, enabled bool) bool {
	want := flags &^ immutable
	if enabled {
		want |= immutable
	}
	return unix.IoctlSetPointerInt(fd, unix.FS_IOC_SETFLAGS, want) == nil
}

func Set(path string) (State, error) {
	fd, state, flags, err := openFile(path)
	if err != nil {
		return State{}, err
	}
	defer unix.Close(fd)
	if flags&immutable != 0 || !setImmutable(fd, flags, true) {
		return State{}, unavailable()
	}
	if !Check(path, state) {
		if !setImmutable(fd, flags, false) {
			return state, rollbackFailed()
		}
		return State{}, unavailable()
	}
	return state, nil
}

func Check(path string, state State) bool {
	fd, actual, flags, err := openFile(path)
	if err != nil {
		return false
	}
	unix.Close(fd)
	return actual == state && flags&immutable != 0
}

func Restore(path string, state State) error {
	fd, actual, flags, err := openFile(path)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	if actual != state || flags&immutable == 0 || !setImmutable(fd, flags, false) {
		return unavailable()
	}
	if flags, err = unix.IoctlGetInt(fd, unix.FS_IOC_GETFLAGS); err != nil || flags&immutable != 0 {
		return unavailable()
	}
	return nil
}
