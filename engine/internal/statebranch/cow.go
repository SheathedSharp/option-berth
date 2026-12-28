package statebranch

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"time"
)

// CloneReport states the honest physical strategy used to clone a tree.
type CloneReport struct {
	Strategy   StorageStrategy `json:"strategy"`
	Files      int             `json:"files"`
	Bytes      int64           `json:"bytes"`
	DurationMs int64           `json:"duration_ms"`
}

// CloneTree creates a copy-on-write clone of src at dst when the underlying
// filesystem supports it (macOS APFS clonefile, Linux Btrfs/XFS reflink), and
// falls back transparently to a regular copy otherwise — always reporting the
// exact strategy that actually ran.
//
// dst must not exist yet (or be empty); its parent directory is created.
func CloneTree(src, dst string) (CloneReport, error) {
	start := time.Now()
	info, err := os.Stat(src)
	if err != nil {
		return CloneReport{}, fmt.Errorf("stat clone source %s: %w", src, err)
	}
	if !info.IsDir() {
		return CloneReport{}, fmt.Errorf("clone source %s is not a directory", src)
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return CloneReport{}, fmt.Errorf("create parent for %s: %w", dst, err)
	}
	if _, err := os.Lstat(dst); err == nil {
		if err := os.RemoveAll(dst); err != nil {
			return CloneReport{}, fmt.Errorf("clear destination %s: %w", dst, err)
		}
	}

	strategy, err := tryPlatformCoWClone(src, dst)
	if err != nil {
		// Clean up any partial destination before falling back to regular copy.
		_ = os.RemoveAll(dst)
		if copyErr := copyTreeRegular(src, dst); copyErr != nil {
			return CloneReport{}, fmt.Errorf("clone %s -> %s: cow failed (%v), regular copy failed: %w", src, dst, err, copyErr)
		}
		strategy = StrategyRegularCopy
	}

	files, totalBytes, _ := measureTree(dst)
	return CloneReport{
		Strategy:   strategy,
		Files:      files,
		Bytes:      totalBytes,
		DurationMs: time.Since(start).Milliseconds(),
	}, nil
}

// CloneFile creates a copy-on-write clone of a single regular file (e.g. a
// SQLite database) using platform CoW when available, falling back cleanly to
// a regular file copy while reporting the honest physical strategy.
func CloneFile(src, dst string) (CloneReport, error) {
	start := time.Now()
	info, err := os.Stat(src)
	if err != nil {
		return CloneReport{}, fmt.Errorf("stat clone source file %s: %w", src, err)
	}
	if info.IsDir() {
		return CloneTree(src, dst)
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return CloneReport{}, fmt.Errorf("create parent for %s: %w", dst, err)
	}
	if _, err := os.Lstat(dst); err == nil {
		if err := os.Remove(dst); err != nil {
			return CloneReport{}, fmt.Errorf("clear destination file %s: %w", dst, err)
		}
	}

	strategy, err := tryPlatformCoWClone(src, dst)
	if err != nil {
		_ = os.Remove(dst)
		if copyErr := copySingleFile(src, dst, info.Mode().Perm()); copyErr != nil {
			return CloneReport{}, fmt.Errorf("clone file %s -> %s: cow failed (%v), regular copy failed: %w", src, dst, err, copyErr)
		}
		strategy = StrategyRegularCopy
	}
	// Ensure owner-writable so a read-only tracked DB file can be opened RW in the berth.
	_ = os.Chmod(dst, info.Mode().Perm()|0o200)
	return CloneReport{
		Strategy:   strategy,
		Files:      1,
		Bytes:      info.Size(),
		DurationMs: time.Since(start).Milliseconds(),
	}, nil
}

// copyTreeRegular performs a clean recursive copy preserving file permissions
// and relative symlinks, without crossing device or special files.
func copyTreeRegular(src, dst string) error {
	return filepath.WalkDir(src, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := dst
		if rel != "." {
			target = filepath.Join(dst, rel)
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		mode := info.Mode()
		switch {
		case mode.IsDir():
			perm := mode.Perm()
			if perm == 0 {
				perm = 0o755
			}
			// Ensure owner writable so we can populate files inside even if base was 0555.
			return os.MkdirAll(target, perm|0o700)
		case mode&os.ModeSymlink != 0:
			linkTarget, err := os.Readlink(path)
			if err != nil {
				return err
			}
			return os.Symlink(linkTarget, target)
		case mode.IsRegular():
			return copySingleFile(path, target, mode.Perm())
		default:
			// Skip unix sockets / pipes / device nodes (e.g., stale sockets).
			return nil
		}
	})
}

func copySingleFile(src, dst string, perm fs.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return err
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	if perm == 0 {
		perm = 0o600
	}
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, perm|0o200)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(out, in)
	closeErr := out.Close()
	if copyErr != nil {
		return copyErr
	}
	return closeErr
}

// MeasureDirBytes returns total regular-file bytes under root. Missing
// directories return 0 without error.
func MeasureDirBytes(root string) (int64, error) {
	if root == "" {
		return 0, nil
	}
	if _, err := os.Stat(root); errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	_, total, err := measureTree(root)
	return total, err
}

func measureTree(root string) (files int, totalBytes int64, err error) {
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			if errors.Is(walkErr, os.ErrNotExist) {
				return nil
			}
			return walkErr
		}
		if d.IsDir() || d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		info, infoErr := d.Info()
		if infoErr != nil {
			return nil
		}
		if info.Mode().IsRegular() {
			files++
			totalBytes += info.Size()
		}
		return nil
	})
	return files, totalBytes, err
}

type fileDigest struct {
	size   int64
	sha256 string
}

// DiffTrees compares branchDir against baseDir and returns deterministic file
// changes plus estimated delta bytes (bytes of added/modified files in branch).
// When baseDir is empty or missing, every regular file in branchDir is counted
// as added.
func DiffTrees(baseDir, branchDir string) ([]FileChange, int64, error) {
	baseMap, err := indexTreeFiles(baseDir)
	if err != nil {
		return nil, 0, err
	}
	branchMap, err := indexTreeFiles(branchDir)
	if err != nil {
		return nil, 0, err
	}

	var changes []FileChange
	var deltaBytes int64

	for rel, bInfo := range branchMap {
		baseInfo, existed := baseMap[rel]
		if !existed {
			changes = append(changes, FileChange{
				Path:     rel,
				Kind:     "added",
				NewBytes: bInfo.size,
			})
			deltaBytes += bInfo.size
			continue
		}
		if baseInfo.size != bInfo.size || baseInfo.sha256 != bInfo.sha256 {
			changes = append(changes, FileChange{
				Path:      rel,
				Kind:      "modified",
				BaseBytes: baseInfo.size,
				NewBytes:  bInfo.size,
			})
			deltaBytes += bInfo.size
		}
	}
	for rel, baseInfo := range baseMap {
		if _, exists := branchMap[rel]; !exists {
			changes = append(changes, FileChange{
				Path:      rel,
				Kind:      "removed",
				BaseBytes: baseInfo.size,
			})
		}
	}
	sort.Slice(changes, func(i, j int) bool {
		return changes[i].Path < changes[j].Path
	})
	return changes, deltaBytes, nil
}

func indexTreeFiles(root string) (map[string]fileDigest, error) {
	out := make(map[string]fileDigest)
	if root == "" {
		return out, nil
	}
	if _, err := os.Stat(root); errors.Is(err, os.ErrNotExist) {
		return out, nil
	}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			if errors.Is(walkErr, os.ErrNotExist) {
				return nil
			}
			return walkErr
		}
		if d.IsDir() || d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		name := d.Name()
		if name == OwnerMarkerFile {
			return nil
		}
		info, err := d.Info()
		if err != nil || !info.Mode().IsRegular() {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		sum, err := hashFile(path)
		if err != nil {
			return err
		}
		out[filepath.ToSlash(rel)] = fileDigest{size: info.Size(), sha256: sum}
		return nil
	})
	return out, err
}

func hashFile(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
