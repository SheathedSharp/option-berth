//go:build windows

package statebranch

import (
	"errors"
	"golang.org/x/sys/windows"
	"os"
	"os/exec"
	"time"
)

var stopSignals = []os.Signal{os.Kill}

func detachManagedCmd(_ *exec.Cmd) {}

func processExists(pid int) (bool, error) {
	h, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(pid))
	if errors.Is(err, windows.ERROR_INVALID_PARAMETER) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer windows.CloseHandle(h)
	status, err := windows.WaitForSingleObject(h, 0)
	return status == uint32(windows.WAIT_TIMEOUT), err
}

func StopManagedProcess(pid int, _ time.Duration) error {
	if pid <= 0 {
		return nil
	}
	proc, err := os.FindProcess(pid)
	if err != nil {
		return nil
	}
	_ = proc.Kill()
	return nil
}
