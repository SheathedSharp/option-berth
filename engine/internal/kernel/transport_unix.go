//go:build !windows

package kernel

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

var errAlreadyRunning = errors.New("berth kernel already running")

// InstanceLock holds an exclusive advisory file lock on disk.
type InstanceLock struct {
	file *os.File
	path string
}

// AcquireLock takes a non-blocking exclusive advisory lock on path.
func AcquireLock(path string) (*InstanceLock, error) {
	return acquireLock(path)
}

// IsAlreadyRunning reports whether err indicates another process holds the lock.
func IsAlreadyRunning(err error) bool {
	return errors.Is(err, errAlreadyRunning)
}

func acquireLock(path string) (*InstanceLock, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return nil, errAlreadyRunning
		}
		return nil, err
	}
	_ = f.Truncate(0)
	_, _ = f.Seek(0, 0)
	_, _ = f.WriteString(strconv.Itoa(os.Getpid()) + "\n")
	_ = f.Sync()
	return &InstanceLock{file: f, path: path}, nil
}

func (l *InstanceLock) Release() error {
	if l == nil || l.file == nil {
		return nil
	}
	_ = syscall.Flock(int(l.file.Fd()), syscall.LOCK_UN)
	err := l.file.Close()
	l.file = nil
	return err
}

func listenIPC(socketPath string) (net.Listener, error) {
	dir := filepath.Dir(socketPath)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create kernel socket dir: %w", err)
	}
	if err := os.Remove(socketPath); err != nil && !os.IsNotExist(err) {
		return nil, fmt.Errorf("remove stale kernel socket: %w", err)
	}
	prev := syscall.Umask(0o177)
	ln, err := net.Listen("unix", socketPath)
	syscall.Umask(prev)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(socketPath, 0o600); err != nil {
		_ = ln.Close()
		return nil, err
	}
	return ln, nil
}

func dialIPC(ctx context.Context, socketPath string) (net.Conn, error) {
	var d net.Dialer
	return d.DialContext(ctx, "unix", socketPath)
}

func cleanupIPC(socketPath string) {
	if strings.TrimSpace(socketPath) != "" {
		_ = os.Remove(socketPath)
	}
}
