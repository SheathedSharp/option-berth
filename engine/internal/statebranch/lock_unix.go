//go:build !windows

package statebranch

import (
	"errors"
	"os"
	"syscall"
)

var errLockBusy = errors.New("statebranch lock held by another process")

func tryLockFile(file *os.File, shared bool) error {
	mode := syscall.LOCK_EX
	if shared {
		mode = syscall.LOCK_SH
	}
	err := syscall.Flock(int(file.Fd()), mode|syscall.LOCK_NB)
	if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
		return errLockBusy
	}
	return err
}

func unlockFile(file *os.File) error {
	return syscall.Flock(int(file.Fd()), syscall.LOCK_UN)
}

func isLockedOpenError(error) bool { return false }

// markNotInheritable is a no-op on Unix because Go opens descriptors with O_CLOEXEC.
func markNotInheritable(*os.File) {}
