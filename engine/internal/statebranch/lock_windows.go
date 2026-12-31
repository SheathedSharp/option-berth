//go:build windows

package statebranch

import (
	"errors"
	"os"

	"golang.org/x/sys/windows"
)

var errLockBusy = errors.New("statebranch lock held by another process")

const (
	lockBytesHigh  = 0
	lockBytesLow   = 1
	lockOffsetHigh = 1 << 30
	lockOffsetLow  = 0
)

func lockRange() *windows.Overlapped {
	return &windows.Overlapped{Offset: lockOffsetLow, OffsetHigh: lockOffsetHigh}
}

func tryLockFile(f *os.File, shared bool) error {
	flags := uint32(windows.LOCKFILE_FAIL_IMMEDIATELY)
	if !shared {
		flags |= windows.LOCKFILE_EXCLUSIVE_LOCK
	}
	err := windows.LockFileEx(windows.Handle(f.Fd()),
		flags,
		0, lockBytesLow, lockBytesHigh, lockRange())
	if errors.Is(err, windows.ERROR_LOCK_VIOLATION) || errors.Is(err, windows.ERROR_IO_PENDING) {
		return errLockBusy
	}
	return err
}

func unlockFile(f *os.File) error {
	return windows.UnlockFileEx(windows.Handle(f.Fd()), 0,
		lockBytesLow, lockBytesHigh, lockRange())
}

func isLockedOpenError(cause error) bool {
	return errors.Is(cause, windows.ERROR_LOCK_VIOLATION) ||
		errors.Is(cause, windows.ERROR_SHARING_VIOLATION)
}

func markNotInheritable(f *os.File) {
	_ = windows.SetHandleInformation(windows.Handle(f.Fd()), windows.HANDLE_FLAG_INHERIT, 0)
}
