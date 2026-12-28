//go:build windows

package kernel

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/Microsoft/go-winio"
	"golang.org/x/sys/windows"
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

func lockRange() *windows.Overlapped {
	return &windows.Overlapped{Offset: 0, OffsetHigh: 1 << 30}
}

func acquireLock(path string) (*InstanceLock, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		if errors.Is(err, windows.ERROR_LOCK_VIOLATION) || errors.Is(err, windows.ERROR_SHARING_VIOLATION) {
			return nil, errAlreadyRunning
		}
		return nil, err
	}
	_ = windows.SetHandleInformation(windows.Handle(f.Fd()), windows.HANDLE_FLAG_INHERIT, 0)
	err = windows.LockFileEx(windows.Handle(f.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, lockRange())
	if err != nil {
		_ = f.Close()
		if errors.Is(err, windows.ERROR_LOCK_VIOLATION) || errors.Is(err, windows.ERROR_IO_PENDING) {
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
	_ = windows.UnlockFileEx(windows.Handle(l.file.Fd()), 0, 1, 0, lockRange())
	err := l.file.Close()
	l.file = nil
	return err
}

func listenIPC(pipePath string) (net.Listener, error) {
	tok := windows.GetCurrentProcessToken()
	tu, err := tok.GetTokenUser()
	if err != nil {
		return nil, err
	}
	sddl := fmt.Sprintf("D:P(A;;GA;;;%s)(A;;GA;;;SY)", tu.User.Sid.String())
	cfg := &winio.PipeConfig{SecurityDescriptor: sddl}
	deadline := time.Now().Add(5 * time.Second)
	for {
		ln, err := winio.ListenPipe(pipePath, cfg)
		if err == nil {
			return ln, nil
		}
		if (!errors.Is(err, windows.ERROR_ACCESS_DENIED) && !errors.Is(err, windows.ERROR_PIPE_BUSY)) || !time.Now().Before(deadline) {
			return nil, err
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func dialIPC(ctx context.Context, pipePath string) (net.Conn, error) {
	return winio.DialPipeContext(ctx, pipePath)
}

func cleanupIPC(string) {}
