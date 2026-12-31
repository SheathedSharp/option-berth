package statebranch

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const baseMetaFile = ".oberth-base-meta.json"

// GoldenBaseMeta records one shared immutable baseline snapshot stored in the
// host-wide golden base pool (`BERTH_HOME/state-bases/<id>/`). Multiple
// worktrees CoW-clone from the same golden base without duplicating baseline
// bytes on disk.
type GoldenBaseMeta struct {
	ID         string          `json:"id"`
	Driver     string          `json:"driver"`
	SourceKey  string          `json:"source_key"`
	Strategy   StorageStrategy `json:"storage_strategy"`
	Bytes      int64           `json:"bytes"`
	CreatedAt  time.Time       `json:"created_at"`
	LastUsedAt time.Time       `json:"last_used_at"`
}

// BasePool manages shared immutable golden base snapshots under root.
type BasePool struct {
	Root string
}

// NewBasePool returns a BasePool rooted at dir.
func NewBasePool(root string) *BasePool {
	return &BasePool{Root: root}
}

// ComputeBaseID derives a stable fingerprint for a driver + source identity.
func ComputeBaseID(driver, sourceKey string) string {
	h := sha256.Sum256([]byte(strings.ToLower(strings.TrimSpace(driver)) + "|" + strings.TrimSpace(sourceKey)))
	return "base_" + hex.EncodeToString(h[:])[:16]
}

func (p *BasePool) lockPool(ctx context.Context) (*fileLock, error) {
	return acquireFileLock(ctx, filepath.Join(p.Root, ".locks", "pool.lock"))
}

// Ensure returns an existing golden base matching id, or invokes populate(dataDir)
// atomically into a staging directory and renames it into place so partial
// snapshots are never visible to other worktrees.
func (p *BasePool) Ensure(driver, sourceKey string, refresh bool, populate func(dataDir string) (StorageStrategy, error)) (GoldenBaseMeta, string, error) {
	return p.EnsureCtx(context.Background(), driver, sourceKey, refresh, populate)
}

// EnsureCtx behaves like Ensure while serializing pool mutations across
// goroutines and processes and honoring ctx cancellation.
func (p *BasePool) EnsureCtx(ctx context.Context, driver, sourceKey string, refresh bool, populate func(dataDir string) (StorageStrategy, error)) (GoldenBaseMeta, string, error) {
	if err := os.MkdirAll(p.Root, 0o700); err != nil {
		return GoldenBaseMeta{}, "", fmt.Errorf("create state-bases root: %w", err)
	}
	lk, err := p.lockPool(ctx)
	if err != nil {
		return GoldenBaseMeta{}, "", fmt.Errorf("lock state-bases pool: %w", err)
	}
	defer lk.Release()

	id := ComputeBaseID(driver, sourceKey)
	baseDir := filepath.Join(p.Root, id)
	dataDir := filepath.Join(baseDir, "data")
	metaPath := filepath.Join(baseDir, baseMetaFile)

	if !refresh {
		if existing, err := p.readMeta(metaPath); err == nil {
			if info, statErr := os.Stat(dataDir); statErr == nil && info.IsDir() {
				existing.LastUsedAt = time.Now().UTC()
				_ = p.writeMeta(metaPath, existing)
				return existing, dataDir, nil
			}
		}
	}

	stagingDir, err := os.MkdirTemp(p.Root, ".staging-"+id+"-*")
	if err != nil {
		return GoldenBaseMeta{}, "", fmt.Errorf("create staging base dir: %w", err)
	}
	defer func() {
		if stagingDir != "" {
			_ = os.RemoveAll(stagingDir)
		}
	}()
	stagingData := filepath.Join(stagingDir, "data")
	if err := os.MkdirAll(stagingData, 0o700); err != nil {
		return GoldenBaseMeta{}, "", err
	}
	strategy, err := populate(stagingData)
	if err != nil {
		return GoldenBaseMeta{}, "", err
	}
	sizeBytes, _ := MeasureDirBytes(stagingData)
	now := time.Now().UTC()
	meta := GoldenBaseMeta{
		ID:         id,
		Driver:     driver,
		SourceKey:  sourceKey,
		Strategy:   strategy,
		Bytes:      sizeBytes,
		CreatedAt:  now,
		LastUsedAt: now,
	}
	if err := p.writeMeta(filepath.Join(stagingDir, baseMetaFile), meta); err != nil {
		return GoldenBaseMeta{}, "", err
	}
	if err := WriteOwnerMarker(stagingDir, OwnerMarker{
		CreatedBy:  ownerMarkerCreator,
		WorktreeID: "golden-base-pool",
		Worktree:   p.Root,
		Resource:   id,
		Driver:     driver,
		CreatedAt:  now,
	}); err != nil {
		return GoldenBaseMeta{}, "", err
	}
	if refresh {
		_ = os.RemoveAll(baseDir)
	}
	if err := os.Rename(stagingDir, baseDir); err != nil {
		// Another concurrent caller may have populated the same immutable base.
		if existing, rerr := p.readMeta(metaPath); rerr == nil {
			return existing, dataDir, nil
		}
		return GoldenBaseMeta{}, "", fmt.Errorf("commit golden base %s: %w", id, err)
	}
	stagingDir = ""
	return meta, dataDir, nil
}

// List returns all golden bases currently stored in the pool.
func (p *BasePool) List() ([]GoldenBaseMeta, error) {
	entries, err := os.ReadDir(p.Root)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []GoldenBaseMeta
	for _, entry := range entries {
		if !entry.IsDir() || strings.HasPrefix(entry.Name(), ".") {
			continue
		}
		meta, err := p.readMeta(filepath.Join(p.Root, entry.Name(), baseMetaFile))
		if err != nil {
			return nil, fmt.Errorf("read base %s: %w", entry.Name(), err)
		}
		if meta.ID != entry.Name() {
			return nil, fmt.Errorf("base identity mismatch at %s", entry.Name())
		}
		out = append(out, meta)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

// PruneUnreferenced removes golden bases whose IDs are not referenced by any
// active branch record.
func (p *BasePool) PruneUnreferenced(referenced map[string]bool, dryRun bool) ([]PruneItem, error) {
	return p.PruneUnreferencedCtx(context.Background(), referenced, dryRun)
}

// PruneUnreferencedCtx behaves like PruneUnreferenced while holding the pool
// lock for non-dry-run deletions and honoring ctx cancellation.
func (p *BasePool) PruneUnreferencedCtx(ctx context.Context, referenced map[string]bool, dryRun bool) ([]PruneItem, error) {
	if err := requireDirectory(p.Root); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	if !dryRun {
		lk, err := p.lockPool(ctx)
		if err != nil {
			return nil, fmt.Errorf("lock state-bases pool: %w", err)
		}
		defer lk.Release()
	}
	bases, err := p.List()
	if err != nil {
		return nil, err
	}
	var items []PruneItem
	for _, b := range bases {
		if referenced[b.ID] {
			continue
		}
		if err := verifyBase(p.Root, b.ID, b.Driver); err != nil {
			return nil, err
		}
		dir := filepath.Join(p.Root, b.ID)
		sz, _ := MeasureDirBytes(dir)
		item := PruneItem{
			Kind:       "golden_base",
			ID:         b.ID,
			Path:       dir,
			ReclaimedB: sz,
		}
		if !dryRun {
			if err := SafeRemoveOwnedDir(p.Root, dir); err != nil {
				item.Error = err.Error()
			} else {
				item.Removed = true
			}
		}
		items = append(items, item)
	}
	return items, nil
}

func (p *BasePool) readMeta(path string) (GoldenBaseMeta, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return GoldenBaseMeta{}, err
	}
	var m GoldenBaseMeta
	if err := json.Unmarshal(data, &m); err != nil {
		return GoldenBaseMeta{}, err
	}
	return m, nil
}

func (p *BasePool) writeMeta(path string, meta GoldenBaseMeta) error {
	data, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, baseMetaFile+".tmp-*")
	if err != nil {
		return err
	}
	tmpPath := f.Name()
	payload := append(data, '\n')
	if _, err := f.Write(payload); err != nil {
		_ = f.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
}

// EvaluateBudget compares deltaBytes against maxDeltaBytes (0 = unlimited).
func EvaluateBudget(deltaBytes, maxDeltaBytes int64) BudgetStatus {
	if maxDeltaBytes <= 0 {
		return BudgetUnlimited
	}
	if deltaBytes > maxDeltaBytes {
		return BudgetExceeded
	}
	if deltaBytes*10 >= maxDeltaBytes*8 {
		return BudgetWarning
	}
	return BudgetOK
}
