package statebranch

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// FSDriver is the generic horizontal filesystem + config-delta driver.
// It works out of the box for SQLite databases, embedded KV stores (RocksDB,
// LevelDB, Badger), local object storage dirs (MinIO/S3 fixtures), search
// indexes, and arbitrary config directories.
type FSDriver struct{}

func NewFSDriver() *FSDriver { return &FSDriver{} }

func (d *FSDriver) Name() string { return "fs" }

func (d *FSDriver) Capabilities() Capabilities {
	return Capabilities{
		CoW:         true,
		Checkpoint:  true,
		ConfigDelta: true,
		Diff:        true,
		Suspend:     false,
		Promote:     true,
		SiblingFork: true,
	}
}

func (d *FSDriver) Snapshot(_ context.Context, req SnapshotRequest) (SnapshotResult, error) {
	src := ""
	if req.Branch != nil && req.Branch.DataDir != "" {
		src = req.Branch.DataDir
	} else {
		src = resolveResourceSourceDir(req.Resource.Source.SnapshotDir, req.Resource.Source.DataDir, req.ManifestDir)
	}
	if src == "" {
		if err := os.MkdirAll(req.TargetDir, 0o700); err != nil {
			return SnapshotResult{}, err
		}
		return SnapshotResult{Path: req.TargetDir, Strategy: StrategyNone, Bytes: 0}, nil
	}
	rep, err := CloneTree(src, req.TargetDir)
	if err != nil {
		return SnapshotResult{}, err
	}
	return SnapshotResult{
		Path:     req.TargetDir,
		Strategy: rep.Strategy,
		Bytes:    rep.Bytes,
	}, nil
}

func (d *FSDriver) Fork(ctx context.Context, req ForkRequest) (ForkResult, error) {
	now := time.Now().UTC()
	mode := IsolationMode(req.Resource.EffectiveMode())
	dataDir := filepath.Join(req.BranchDir, "data")
	baseFile := resolveManifestPath(req.Resource.Source.ConfigFile, req.ManifestDir)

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
		ConfigDelta:  cloneStringMap(req.Resource.ConfigDelta),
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
	case ModeShared:
		src := resolveResourceSourceDir(req.Resource.Source.SnapshotDir, req.Resource.Source.DataDir, req.ManifestDir)
		rec.DataDir = src
		rec.StorageStrategy = StrategySharedReference
		rec.Bindings["dir"] = src
		if baseFile != "" {
			rec.ConfigPath = baseFile
			rec.Bindings["config"] = baseFile
		}
		rec.Bindings["mode"] = string(mode)
		rec.BudgetStatus = BudgetUnlimited
		return ForkResult{Record: rec}, nil

	case ModeReadonly:
		src := resolveResourceSourceDir(req.Resource.Source.SnapshotDir, req.Resource.Source.DataDir, req.ManifestDir)
		if src == "" {
			return ForkResult{}, fmt.Errorf("state %q (mode=readonly) requires source.data_dir or source.snapshot_dir", req.Resource.Name)
		}
		rec.DataDir = src
		rec.StorageStrategy = StrategySharedReference
		rec.Bindings["dir"] = src
		rec.Bindings["readonly"] = "true"
		if baseFile != "" {
			rec.ConfigPath = baseFile
			rec.Bindings["config"] = baseFile
		}
		rec.BudgetStatus = BudgetUnlimited
		return ForkResult{Record: rec}, nil

	case ModeEphemeral:
		if err := os.MkdirAll(dataDir, 0o700); err != nil {
			return ForkResult{}, err
		}
		rec.StorageStrategy = StrategyNone
		if rec.ForkedFrom == "" {
			rec.ForkedFrom = "ephemeral"
		}

	case ModeBranch:
		baseDir := req.BaseSnapshotDir
		baseID := req.BaseSnapshotID
		if baseDir == "" {
			src := resolveResourceSourceDir(req.Resource.Source.SnapshotDir, req.Resource.Source.DataDir, req.ManifestDir)
			if src == "" {
				if err := os.MkdirAll(dataDir, 0o700); err != nil {
					return ForkResult{}, err
				}
				rec.StorageStrategy = StrategyNone
			} else if req.BasePool != nil {
				meta, poolData, err := req.BasePool.EnsureCtx(ctx, d.Name(), src, req.RefreshBase, func(target string) (StorageStrategy, error) {
					rep, err := CloneTree(src, target)
					if err != nil {
						return "", err
					}
					return rep.Strategy, nil
				})
				if err != nil {
					return ForkResult{}, fmt.Errorf("prepare golden base for %q: %w", req.Resource.Name, err)
				}
				baseID = meta.ID
				baseDir = poolData
			} else {
				baseDir = src
			}
		}
		if baseDir != "" {
			rep, err := CloneTree(baseDir, dataDir)
			if err != nil {
				return ForkResult{}, fmt.Errorf("CoW clone %q: %w", req.Resource.Name, err)
			}
			rec.StorageStrategy = rep.Strategy
			rec.BaseSnapshotID = baseID
			rec.BaseSnapshotDir = baseDir
			if rec.ForkedFrom == "" {
				rec.ForkedFrom = "master"
			}
		}
	}

	if len(req.Resource.ConfigDelta) > 0 || baseFile != "" {
		format := configFormatFromOptions(req.Resource.Options, ConfigFormatKV)
		cfgDst := filepath.Join(req.BranchDir, "config.override")
		if _, err := RenderConfigOverlay(format, baseFile, cfgDst, req.Resource.ConfigDelta); err != nil {
			return ForkResult{}, err
		}
		rec.ConfigPath = cfgDst
		rec.Bindings["config"] = cfgDst
	}

	rec.Bindings["dir"] = rec.DataDir
	rec.Bindings["branch"] = req.WorktreeID
	if rec.BaseSnapshotDir != "" {
		_, delta, _ := DiffTrees(rec.BaseSnapshotDir, rec.DataDir)
		rec.DeltaBytes = delta
	} else {
		sz, _ := MeasureDirBytes(rec.DataDir)
		rec.DeltaBytes = sz
	}
	rec.BudgetStatus = EvaluateBudget(rec.DeltaBytes, rec.MaxDeltaBytes)
	return ForkResult{Record: rec}, nil
}

func (d *FSDriver) Status(_ context.Context, req StatusRequest) (StatusResult, error) {
	rec := req.Record
	if rec.DataDir == "" {
		rec.State = StateNotCreated
		return StatusResult{Record: rec}, nil
	}
	if _, err := os.Stat(rec.DataDir); errors.Is(err, os.ErrNotExist) {
		rec.State = StateBroken
		rec.Detail = "branch data directory missing on disk"
		rec.Hint = "run `oberth state fork` to recreate this branch"
		return StatusResult{Record: rec}, nil
	}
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

func (d *FSDriver) Rewind(_ context.Context, req RewindRequest) (RewindResult, error) {
	rec := req.Record
	if rec.Mode == ModeShared || rec.Mode == ModeReadonly {
		return RewindResult{}, fmt.Errorf("cannot rewind %q in mode %q", rec.Resource, rec.Mode)
	}
	if req.TargetPath == "" {
		// Rewind ephemeral branch to empty directory.
		if err := os.RemoveAll(rec.DataDir); err != nil {
			return RewindResult{}, err
		}
		if err := os.MkdirAll(rec.DataDir, 0o700); err != nil {
			return RewindResult{}, err
		}
	} else {
		rep, err := CloneTree(req.TargetPath, rec.DataDir)
		if err != nil {
			return RewindResult{}, fmt.Errorf("rewind %q from %s: %w", rec.Resource, req.TargetName, err)
		}
		rec.StorageStrategy = rep.Strategy
	}
	if req.TargetConfigDelta != nil {
		rec.ConfigDelta = cloneStringMap(req.TargetConfigDelta)
		if rec.ConfigPath != "" {
			baseFile := resolveManifestPath(req.Resource.Source.ConfigFile, req.ManifestDir)
			format := configFormatFromOptions(req.Resource.Options, ConfigFormatKV)
			if _, err := RenderConfigOverlay(format, baseFile, rec.ConfigPath, rec.ConfigDelta); err != nil {
				return RewindResult{}, err
			}
		}
	}
	if rec.BaseSnapshotDir != "" {
		_, delta, _ := DiffTrees(rec.BaseSnapshotDir, rec.DataDir)
		rec.DeltaBytes = delta
	} else {
		sz, _ := MeasureDirBytes(rec.DataDir)
		rec.DeltaBytes = sz
	}
	rec.BudgetStatus = EvaluateBudget(rec.DeltaBytes, rec.MaxDeltaBytes)
	rec.UpdatedAt = time.Now().UTC()
	rec.LastActiveAt = rec.UpdatedAt
	return RewindResult{Record: rec}, nil
}

func (d *FSDriver) Destroy(_ context.Context, req DestroyRequest) (DestroyResult, error) {
	if req.Record.BranchDir == "" {
		return DestroyResult{Destroyed: true}, nil
	}
	reclaimed, _ := MeasureDirBytes(req.Record.BranchDir)
	if err := SafeRemoveOwnedDir(req.BranchesRoot, req.Record.BranchDir); err != nil {
		return DestroyResult{}, err
	}
	return DestroyResult{Destroyed: true, ReclaimedBytes: reclaimed}, nil
}

func (d *FSDriver) Diff(_ context.Context, req DiffRequest) (StateDiff, error) {
	rec := req.Record
	baseFile := resolveManifestPath(req.Resource.Source.ConfigFile, req.ManifestDir)
	format := configFormatFromOptions(req.Resource.Options, ConfigFormatKV)
	cfgChanges := DiffConfigDelta(format, baseFile, rec.ConfigDelta)
	var fileChanges []FileChange
	var delta int64
	if rec.Mode == ModeBranch || rec.Mode == ModeEphemeral {
		var err error
		fileChanges, delta, err = DiffTrees(rec.BaseSnapshotDir, rec.DataDir)
		if err != nil {
			return StateDiff{}, err
		}
	}
	return StateDiff{
		Resource:      rec.Resource,
		Driver:        rec.Driver,
		Mode:          rec.Mode,
		BaseRef:       rec.BaseSnapshotID,
		DeltaBytes:    delta,
		ConfigChanges: cfgChanges,
		FileChanges:   fileChanges,
		Summary:       fmt.Sprintf("%d file change(s), %d config delta key(s)", len(fileChanges), len(cfgChanges)),
	}, nil
}

func (d *FSDriver) Promote(_ context.Context, req PromoteRequest) (PromoteExport, error) {
	diff, err := d.Diff(context.Background(), DiffRequest{
		Resource:    req.Resource,
		ManifestDir: req.ManifestDir,
		Record:      req.Record,
	})
	if err != nil {
		return PromoteExport{}, err
	}
	format := configFormatFromOptions(req.Resource.Options, ConfigFormatKV)
	return PromoteExport{
		Resource:    req.Record.Resource,
		Driver:      req.Record.Driver,
		ReadOnly:    true,
		ConfigPatch: RenderPromotePatch(format, req.Record.Resource, req.Record.ConfigDelta),
		Changes:     diff.ConfigChanges,
		FileChanges: diff.FileChanges,
		ApplyHint:   "Review the exported config/file diff and apply intentionally to master; option-berth never mutates master directly.",
	}, nil
}

func resolveManifestPath(raw, manifestDir string) string {
	p := strings.TrimSpace(raw)
	if p == "" {
		return ""
	}
	if filepath.IsAbs(p) {
		return filepath.Clean(p)
	}
	if manifestDir == "" {
		return filepath.Clean(filepath.FromSlash(p))
	}
	return filepath.Join(manifestDir, filepath.FromSlash(p))
}

func resolveResourceSourceDir(snapshotDir, dataDir, manifestDir string) string {
	if s := resolveManifestPath(snapshotDir, manifestDir); s != "" {
		return s
	}
	return resolveManifestPath(dataDir, manifestDir)
}

func configFormatFromOptions(opts map[string]string, fallback ConfigFormat) ConfigFormat {
	if opts == nil {
		return fallback
	}
	switch strings.ToLower(strings.TrimSpace(opts["config_format"])) {
	case "redis":
		return ConfigFormatRedis
	case "postgres":
		return ConfigFormatPostgres
	case "dotenv":
		return ConfigFormatDotenv
	case "kv":
		return ConfigFormatKV
	case "json":
		return ConfigFormatJSON
	default:
		return fallback
	}
}

func cloneStringMap(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}
