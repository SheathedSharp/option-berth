//go:build windows

package statebranch

import (
	"os"
	"os/exec"
	"time"
)

func detachManagedCmd(_ *exec.Cmd) {}

func IsProcessAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	_, err := os.FindProcess(pid)
	return err == nil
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
