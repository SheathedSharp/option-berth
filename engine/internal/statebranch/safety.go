package statebranch

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const ownerMarkerCreator = "option-berth"

// WriteOwnerMarker stamps dir as an option-berth-owned state workspace so
// destroy and prune can prove ownership before removing anything.
func WriteOwnerMarker(dir string, marker OwnerMarker) error {
	if marker.CreatedBy == "" {
		marker.CreatedBy = ownerMarkerCreator
	}
	if marker.CreatedAt.IsZero() {
		marker.CreatedAt = time.Now().UTC()
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	return writeMetadata(dir, OwnerMarkerFile, marker)
}

// VerifyOwnerMarker confirms that dir exists and contains a valid ownership
// marker stamped by option-berth.
func VerifyOwnerMarker(dir string) (OwnerMarker, error) {
	data, err := os.ReadFile(filepath.Join(dir, OwnerMarkerFile))
	if err != nil {
		return OwnerMarker{}, fmt.Errorf("missing branch ownership marker in %s: %w", dir, err)
	}
	var m OwnerMarker
	if err := json.Unmarshal(data, &m); err != nil {
		return OwnerMarker{}, fmt.Errorf("corrupt branch ownership marker in %s: %w", dir, err)
	}
	if m.CreatedBy != ownerMarkerCreator || strings.TrimSpace(m.WorktreeID) == "" {
		return OwnerMarker{}, fmt.Errorf("invalid branch ownership marker in %s", dir)
	}
	return m, nil
}

// SafeRemoveOwnedDir deletes targetDir ONLY when both safety invariants hold:
//  1. targetDir is strictly nested inside allowedRoot (never allowedRoot itself,
//     never a parent/sibling, never user home or master data).
//  2. targetDir carries a valid OwnerMarkerFile stamped by option-berth.
//
// Failing either check fails closed and refuses deletion.
func SafeRemoveOwnedDir(allowedRoot, targetDir string) error {
	if strings.TrimSpace(allowedRoot) == "" || strings.TrimSpace(targetDir) == "" {
		return errors.New("refusing delete: empty root or target path")
	}
	absRoot, err := filepath.Abs(allowedRoot)
	if err != nil {
		return fmt.Errorf("resolve allowed root: %w", err)
	}
	absTarget, err := filepath.Abs(targetDir)
	if err != nil {
		return fmt.Errorf("resolve target dir: %w", err)
	}
	// A provider may have already removed the final component. Resolve
	// both parents consistently even with aliases such as /var on macOS.
	// Never follow a final symlink into another owned branch.
	absRoot, err = filepath.EvalSymlinks(absRoot)
	if err != nil {
		return fmt.Errorf("resolve allowed root: %w", err)
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(absTarget))
	if err != nil {
		return fmt.Errorf("resolve target parent: %w", err)
	}
	absTarget = filepath.Join(parent, filepath.Base(absTarget))
	rel, err := filepath.Rel(absRoot, absTarget)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return fmt.Errorf("refusing delete: %s is outside managed branch root %s", absTarget, absRoot)
	}
	if err := requireDirectory(absTarget); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return fmt.Errorf("refusing delete: %w", err)
	}
	if _, err := VerifyOwnerMarker(absTarget); err != nil {
		return fmt.Errorf("refusing delete of unmarked directory %s: %w", absTarget, err)
	}
	return os.RemoveAll(absTarget)
}

// ErrUnsafeHotPGData is returned when a caller attempts raw filesystem CoW
// cloning against a live Postgres data directory with an active postmaster.
var ErrUnsafeHotPGData = errors.New("refusing raw filesystem clone of live Postgres data directory")

// CheckPGDataSafeToClone enforces the Postgres master safety guard: cloning a
// live PGDATA directory without a consistent backup protocol corrupts WAL and
// shared buffers. If postmaster.pid exists and its PID is alive (or the pidfile
// cannot be verified stopped), this returns an actionable error.
func CheckPGDataSafeToClone(dataDir string) error {
	pidPath := filepath.Join(dataDir, "postmaster.pid")
	raw, err := os.ReadFile(pidPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("%w (%s): unreadable postmaster.pid: %v; use source.url (pg_basebackup) or a stopped source.snapshot_dir", ErrUnsafeHotPGData, dataDir, err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) == 0 {
		return fmt.Errorf("%w (%s): postmaster.pid is present; stop Postgres or use source.url / source.snapshot_dir", ErrUnsafeHotPGData, dataDir)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(lines[0]))
	if err != nil || pid <= 0 {
		return fmt.Errorf("%w (%s): postmaster.pid has unparseable PID %q; use source.url (pg_basebackup) or a stopped snapshot_dir", ErrUnsafeHotPGData, dataDir, lines[0])
	}
	if IsProcessAlive(pid) {
		return fmt.Errorf("%w (%s): live postmaster PID %d is running; raw CoW clone would risk WAL/buffer corruption — configure source.url (for pg_basebackup), source.snapshot_cmd, or a clean stopped source.snapshot_dir", ErrUnsafeHotPGData, dataDir, pid)
	}
	// Stale pidfile from a non-running PID still signals an unclean shutdown;
	// fail closed rather than silently cloning crash-recovery state.
	return fmt.Errorf("%w (%s): stale postmaster.pid (PID %d not running) indicates unclean shutdown; run clean shutdown or provide source.url / source.snapshot_dir", ErrUnsafeHotPGData, dataDir, pid)
}

// AllocateLocalPort returns a free loopback TCP port for a dedicated child
// middleware engine. It prefers a deterministic port seeded from
// (worktreeID, resourceName) inside [31000, 48000) so restarts stay stable,
// falling back to an OS-assigned ephemeral port if the deterministic slot is
// busy.
func AllocateLocalPort(worktreeID, resourceName string, preferred int) (int, error) {
	if preferred > 0 && preferred <= 65535 && canBindLoopback(preferred) {
		return preferred, nil
	}
	h := sha256.Sum256([]byte(worktreeID + ":" + resourceName))
	seed := int(binary.BigEndian.Uint16(h[:2]))
	basePort := 31000 + (seed % 17000)
	for offset := 0; offset < 64; offset++ {
		candidate := basePort + offset
		if canBindLoopback(candidate) {
			return candidate, nil
		}
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, fmt.Errorf("allocate loopback port: %w", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port, nil
}

func canBindLoopback(port int) bool {
	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		return false
	}
	_ = ln.Close()
	return true
}

// WaitTCPReady waits until 127.0.0.1:<port> accepts a TCP connection or ctx/timeout expires.
func WaitTCPReady(ctx context.Context, port int, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	addr := fmt.Sprintf("127.0.0.1:%d", port)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		conn, err := net.DialTimeout("tcp", addr, 150*time.Millisecond)
		if err == nil {
			_ = conn.Close()
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("timed out waiting for %s after %s: %w", addr, timeout, err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(60 * time.Millisecond):
		}
	}
}
