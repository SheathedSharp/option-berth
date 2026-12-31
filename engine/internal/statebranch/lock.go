package statebranch

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// inProcLocks serializes concurrent goroutines within the same process before
// taking the OS-level advisory lock. Using a size-1 buffered channel instead of
// sync.Mutex makes in-process lock acquisition cancel cleanly on ctx.Done().
var inProcLocks sync.Map // cleaned lock file path -> chan struct{}

type fileLock struct {
	path  string
	file  *os.File
	token chan struct{}
	once  sync.Once
}

func inProcLockFor(cleanPath string) chan struct{} {
	if existing, ok := inProcLocks.Load(cleanPath); ok {
		return existing.(chan struct{})
	}
	ch := make(chan struct{}, 1)
	actual, _ := inProcLocks.LoadOrStore(cleanPath, ch)
	return actual.(chan struct{})
}

// acquireFileLock takes an exclusive in-process + cross-process advisory lock
// on lockPath, honoring ctx cancellation while waiting. The lock file lives
// outside any directory deleted by DestroyUnit/PruneUnreferenced so its inode
// remains stable across concurrent destroy/fork cycles on Unix and Windows.
func acquireFileLock(ctx context.Context, lockPath string) (*fileLock, error) {
	return lockFileMode(ctx, lockPath, false)
}

// Forks share this lock from base selection through unit publication. A prune
// takes it exclusively before inventory and holds it through base removal.
// Lock order: inventory, unit, base pool. No operation upgrades its own lock.
func (m *Manager) lockInventory(ctx context.Context, shared bool) (*fileLock, error) {
	return lockFileMode(ctx, filepath.Join(m.BranchesRoot, ".locks", "inventory.lock"), shared)
}

func lockFileMode(ctx context.Context, lockPath string, shared bool) (*fileLock, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cleanPath := filepath.Clean(lockPath)
	if err := os.MkdirAll(filepath.Dir(cleanPath), 0o700); err != nil {
		return nil, fmt.Errorf("create lock dir for %s: %w", cleanPath, err)
	}

	var token chan struct{}
	if !shared {
		token = inProcLockFor(cleanPath)
		select {
		case token <- struct{}{}:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	releaseToken := func() {
		if token != nil {
			<-token
		}
	}
	backoff := 5 * time.Millisecond
	const maxBackoff = 25 * time.Millisecond

	for {
		if err := ctx.Err(); err != nil {
			releaseToken()
			return nil, err
		}
		f, err := os.OpenFile(cleanPath, os.O_CREATE|os.O_RDWR, 0o600)
		if err != nil {
			if isLockedOpenError(err) {
				if waitErr := sleepWithContext(ctx, backoff); waitErr != nil {
					releaseToken()
					return nil, waitErr
				}
				backoff = nextLockBackoff(backoff, maxBackoff)
				continue
			}
			releaseToken()
			return nil, fmt.Errorf("open lock file %s: %w", cleanPath, err)
		}
		markNotInheritable(f)

		err = tryLockFile(f, shared)
		if err == nil {
			return &fileLock{path: cleanPath, file: f, token: token}, nil
		}
		_ = f.Close()
		if errors.Is(err, errLockBusy) {
			if waitErr := sleepWithContext(ctx, backoff); waitErr != nil {
				releaseToken()
				return nil, waitErr
			}
			backoff = nextLockBackoff(backoff, maxBackoff)
			continue
		}
		releaseToken()
		return nil, fmt.Errorf("lock file %s: %w", cleanPath, err)
	}
}

// Release unlocks the OS handle, closes the file descriptor, and releases the
// in-process mutex. It is safe to call more than once.
func (l *fileLock) Release() {
	if l == nil {
		return
	}
	l.once.Do(func() {
		if l.file != nil {
			_ = unlockFile(l.file)
			_ = l.file.Close()
			l.file = nil
		}
		if l.token != nil {
			<-l.token
		}
	})
}

func nextLockBackoff(cur, max time.Duration) time.Duration {
	next := cur * 2
	if next > max {
		return max
	}
	return next
}

func sleepWithContext(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
