//go:build !windows

package statebranch

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
	"time"
)

func detachManagedCmd(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
}

// IsProcessAlive reports whether pid exists and responds to signal 0.
func IsProcessAlive(pid int) bool {
	if pid <= 1 {
		return false
	}
	proc, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	err = proc.Signal(syscall.Signal(0))
	return err == nil || errors.Is(err, syscall.EPERM)
}

// StopManagedProcess sends SIGTERM and waits up to grace before SIGKILL.
func StopManagedProcess(pid int, grace time.Duration) error {
	if pid <= 1 || !IsProcessAlive(pid) {
		return nil
	}
	proc, err := os.FindProcess(pid)
	if err != nil {
		return nil
	}
	_ = proc.Signal(syscall.SIGTERM)
	deadline := time.Now().Add(grace)
	for time.Now().Before(deadline) {
		if !IsProcessAlive(pid) {
			return nil
		}
		time.Sleep(40 * time.Millisecond)
	}
	_ = proc.Signal(syscall.SIGKILL)
	killDeadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(killDeadline) {
		if !IsProcessAlive(pid) {
			return nil
		}
		time.Sleep(25 * time.Millisecond)
	}
	return nil
}
