package statebranch

import (
	"fmt"

	"golang.org/x/sys/unix"
)

func directoryIdentity(path string) (string, error) {
	var st unix.Statx_t
	const mask = unix.STATX_TYPE | unix.STATX_INO | unix.STATX_BTIME
	if err := unix.Statx(unix.AT_FDCWD, path, unix.AT_SYMLINK_NOFOLLOW, mask, &st); err != nil {
		return "", err
	}
	if st.Mask&mask != mask || st.Mode&unix.S_IFMT != unix.S_IFDIR || st.Btime.Sec <= 0 {
		return "", fmt.Errorf("cannot verify checkout identity at %s; filesystem must report directory birth time", path)
	}
	return fmt.Sprintf("linux:%d:%d:%d:%d:%d", st.Dev_major, st.Dev_minor, st.Ino, st.Btime.Sec, st.Btime.Nsec), nil
}
