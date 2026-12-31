package statebranch

import (
	"fmt"

	"golang.org/x/sys/unix"
)

func directoryIdentity(path string) (string, error) {
	var st unix.Stat_t
	if err := unix.Lstat(path, &st); err != nil {
		return "", err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFDIR || st.Btim.Sec <= 0 {
		return "", fmt.Errorf("cannot identify checkout directory %s", path)
	}
	return fmt.Sprintf("darwin:%d:%d:%d:%d", st.Dev, st.Ino, st.Btim.Sec, st.Btim.Nsec), nil
}
