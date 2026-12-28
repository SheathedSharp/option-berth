package statebranch

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// SQLiteDriver provides zero-overhead CoW branching for single-file SQLite
// databases (including companion `-wal` and `-shm` files when present) without
// mutating or dirtying the source database file.
type SQLiteDriver struct{}

func NewSQLiteDriver() *SQLiteDriver { return &SQLiteDriver{} }

func (d *SQLiteDriver) Name() string { return "sqlite" }

func (d *SQLiteDriver) Capabilities() Capabilities {
	return Capabilities{
		CoW:         true,
		Checkpoint:  true,
		ConfigDelta: false,
		Diff:        true,
		Suspend:     false,
		Promote:     false,
		SiblingFork: true,
	}
}

func (d *SQLiteDriver) Snapshot(_ context.Context, req SnapshotRequest) (SnapshotResult, error) {
	if err := os.MkdirAll(req.TargetDir, 0o700); err != nil {
		return SnapshotResult{}, err
	}
	var srcFile string
	if req.Branch != nil && req.Branch.Bindings["path"] != "" {
		srcFile = req.Branch.Bindings["path"]
	} else {
		srcFile = resolveSQLiteSourceFile(req.Resource.Source.DataDir, req.Resource.Source.SnapshotDir, req.Resource.Source.URL, req.ManifestDir)
	}
	if srcFile == "" {
		return SnapshotResult{Path: req.TargetDir, Strategy: StrategyNone}, nil
	}
	info, err := os.Stat(srcFile)
	if err != nil {
		return SnapshotResult{}, err
	}
	if info.IsDir() {
		rep, err := CloneTree(srcFile, req.TargetDir)
		if err != nil {
			return SnapshotResult{}, err
		}
		return SnapshotResult{Path: req.TargetDir, Strategy: rep.Strategy, Bytes: rep.Bytes}, nil
	}
	dstFile := filepath.Join(req.TargetDir, filepath.Base(srcFile))
	rep, err := cloneSQLiteWithCompanions(srcFile, dstFile)
	if err != nil {
		return SnapshotResult{}, err
	}
	return SnapshotResult{Path: req.TargetDir, Strategy: rep.Strategy, Bytes: rep.Bytes}, nil
}

func (d *SQLiteDriver) Fork(ctx context.Context, req ForkRequest) (ForkResult, error) {
	now := time.Now().UTC()
	mode := IsolationMode(req.Resource.EffectiveMode())
	dataDir := filepath.Join(req.BranchDir, "data")
	srcFile := resolveSQLiteSourceFile(req.Resource.Source.DataDir, req.Resource.Source.SnapshotDir, req.Resource.Source.URL, req.ManifestDir)
	baseName := "berth.db"
	if srcFile != "" {
		baseName = filepath.Base(srcFile)
	}

	rec := BranchRecord{
		WorktreeID:   req.WorktreeID,
		WorktreeRoot: req.WorktreeRoot,
		Resource:     req.Resource.Name,
		Driver:       d.Name(),
		Mode:         mode,
		Compute:      ComputeNone,
		State:        StateReady,
		BranchDir:    req.BranchDir,
		DataDir:      dataDir,
		ForkedFrom:   req.ForkedFrom,
		Bindings:     make(map[string]string),
		CreatedAt:    now,
		UpdatedAt:    now,
		LastActiveAt: now,
	}
	if req.Resource.Budget != nil {
		rec.MaxDeltaBytes = req.Resource.Budget.MaxDeltaBytes
		rec.IdleSuspend = req.Resource.Budget.IdleSuspend
	}

	switch mode {
	case ModeShared, ModeReadonly:
		if srcFile == "" {
			return ForkResult{}, fmt.Errorf("sqlite state %q (mode=%s) requires source.data_dir or source.url", req.Resource.Name, mode)
		}
		rec.DataDir = filepath.Dir(srcFile)
		rec.StorageStrategy = StrategySharedReference
		rec.Bindings["path"] = srcFile
		rec.Bindings["url"] = "file:" + srcFile
		rec.Bindings["mode"] = string(mode)
		if mode == ModeReadonly {
			rec.Bindings["readonly"] = "true"
		}
		rec.BudgetStatus = BudgetUnlimited
		return ForkResult{Record: rec}, nil

	case ModeEphemeral:
		if err := os.MkdirAll(dataDir, 0o700); err != nil {
			return ForkResult{}, err
		}
		dbPath := filepath.Join(dataDir, baseName)
		rec.StorageStrategy = StrategyNone
		if rec.ForkedFrom == "" {
			rec.ForkedFrom = "ephemeral"
		}
		rec.Bindings["path"] = dbPath
		rec.Bindings["url"] = "file:" + dbPath
		rec.Bindings["dir"] = dataDir
		rec.Bindings["mode"] = string(mode)
		rec.BudgetStatus = EvaluateBudget(0, rec.MaxDeltaBytes)
		return ForkResult{Record: rec}, nil

	case ModeBranch:
		if err := os.MkdirAll(dataDir, 0o700); err != nil {
			return ForkResult{}, err
		}
		baseDir := req.BaseSnapshotDir
		baseID := req.BaseSnapshotID
		if baseDir == "" && srcFile != "" && req.BasePool != nil {
			meta, poolData, err := req.BasePool.EnsureCtx(ctx, d.Name(), srcFile, req.RefreshBase, func(target string) (StorageStrategy, error) {
				if err := os.MkdirAll(target, 0o700); err != nil {
					return "", err
				}
				rep, err := cloneSQLiteWithCompanions(srcFile, filepath.Join(target, baseName))
				if err != nil {
					return "", err
				}
				return rep.Strategy, nil
			})
			if err != nil {
				return ForkResult{}, fmt.Errorf("prepare golden sqlite base for %q: %w", req.Resource.Name, err)
			}
			baseID = meta.ID
			baseDir = poolData
		}

		dbPath := filepath.Join(dataDir, baseName)
		if baseDir != "" {
			rep, err := CloneTree(baseDir, dataDir)
			if err != nil {
				return ForkResult{}, fmt.Errorf("clone sqlite base %q: %w", req.Resource.Name, err)
			}
			rec.StorageStrategy = rep.Strategy
			rec.BaseSnapshotID = baseID
			rec.BaseSnapshotDir = baseDir
			if found := findFirstFileInDir(dataDir); found != "" {
				dbPath = found
			}
		} else if srcFile != "" {
			rep, err := cloneSQLiteWithCompanions(srcFile, dbPath)
			if err != nil {
				return ForkResult{}, fmt.Errorf("clone sqlite file %q: %w", req.Resource.Name, err)
			}
			rec.StorageStrategy = rep.Strategy
		} else {
			rec.StorageStrategy = StrategyNone
		}
		rec.Bindings["path"] = dbPath
		rec.Bindings["url"] = "file:" + dbPath
		rec.Bindings["dir"] = dataDir
		rec.Bindings["mode"] = string(mode)
		rec.BudgetStatus = EvaluateBudget(0, rec.MaxDeltaBytes)
		return ForkResult{Record: rec}, nil

	default:
		return ForkResult{}, fmt.Errorf("unsupported sqlite mode %q", mode)
	}
}

func (d *SQLiteDriver) Status(_ context.Context, req StatusRequest) (StatusResult, error) {
	rec := req.Record
	rec.State = StateReady
	if rec.Mode == ModeBranch || rec.Mode == ModeEphemeral {
		if rec.BaseSnapshotDir != "" {
			_, delta, _ := DiffTrees(rec.BaseSnapshotDir, rec.DataDir)
			rec.DeltaBytes = delta
		} else {
			sz, _ := MeasureDirBytes(rec.DataDir)
			rec.DeltaBytes = sz
		}
	}
	rec.BudgetStatus = EvaluateBudget(rec.DeltaBytes, rec.MaxDeltaBytes)
	return StatusResult{Record: rec}, nil
}

func (d *SQLiteDriver) Rewind(_ context.Context, req RewindRequest) (RewindResult, error) {
	rec := req.Record
	if rec.Mode == ModeShared || rec.Mode == ModeReadonly {
		return RewindResult{}, fmt.Errorf("cannot rewind sqlite %q in mode %q", rec.Resource, rec.Mode)
	}
	if req.TargetPath == "" {
		if err := os.RemoveAll(rec.DataDir); err != nil {
			return RewindResult{}, err
		}
		if err := os.MkdirAll(rec.DataDir, 0o700); err != nil {
			return RewindResult{}, err
		}
	} else {
		rep, err := CloneTree(req.TargetPath, rec.DataDir)
		if err != nil {
			return RewindResult{}, fmt.Errorf("rewind sqlite %q from %s: %w", rec.Resource, req.TargetName, err)
		}
		rec.StorageStrategy = rep.Strategy
	}
	if found := findFirstFileInDir(rec.DataDir); found != "" {
		rec.Bindings["path"] = found
		rec.Bindings["url"] = "file:" + found
	}
	rec.UpdatedAt = time.Now().UTC()
	rec.LastActiveAt = rec.UpdatedAt
	return RewindResult{Record: rec}, nil
}

func (d *SQLiteDriver) Destroy(_ context.Context, req DestroyRequest) (DestroyResult, error) {
	if req.Record.BranchDir == "" {
		return DestroyResult{Destroyed: true}, nil
	}
	reclaimed, _ := MeasureDirBytes(req.Record.BranchDir)
	if err := SafeRemoveOwnedDir(req.BranchesRoot, req.Record.BranchDir); err != nil {
		return DestroyResult{}, err
	}
	return DestroyResult{Destroyed: true, ReclaimedBytes: reclaimed}, nil
}

func cloneSQLiteWithCompanions(srcFile, dstFile string) (CloneReport, error) {
	rep, err := CloneFile(srcFile, dstFile)
	if err != nil {
		return CloneReport{}, err
	}
	for _, suffix := range []string{"-wal", "-shm"} {
		compSrc := srcFile + suffix
		if info, sErr := os.Stat(compSrc); sErr == nil && !info.IsDir() {
			compRep, cErr := CloneFile(compSrc, dstFile+suffix)
			if cErr == nil {
				rep.Files += compRep.Files
				rep.Bytes += compRep.Bytes
			}
		}
	}
	return rep, nil
}

func resolveSQLiteSourceFile(dataDir, snapshotDir, rawURL, manifestDir string) string {
	if p := resolveResourceSourceDir(snapshotDir, dataDir, manifestDir); p != "" {
		return p
	}
	u := strings.TrimSpace(rawURL)
	for _, prefix := range []string{"sqlite:///", "sqlite://", "file:"} {
		if strings.HasPrefix(u, prefix) {
			u = strings.TrimPrefix(u, prefix)
			if q := strings.IndexByte(u, '?'); q >= 0 {
				u = u[:q]
			}
			return resolveManifestPath(u, manifestDir)
		}
	}
	return ""
}

func findFirstFileInDir(dir string) string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return ""
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if strings.HasSuffix(name, "-wal") || strings.HasSuffix(name, "-shm") {
			continue
		}
		return filepath.Join(dir, name)
	}
	return ""
}
