package statebranch

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/sheathedsharp/option-berth/engine/internal/groups"
)

type checkpointBranch struct {
	resource groups.StateResource
	record   BranchRecord
	provider Provider
}

// Resolve the entire unit before the first snapshot or rewind. In particular,
// the built-in logical databases can reset to base but cannot restore a label.
func (m *Manager) checkpointBranches(ctx context.Context, cfg *groups.Config, unit UnitRecord, named bool) ([]checkpointBranch, error) {
	var branches []checkpointBranch
	for _, res := range cfg.State {
		rec, ok := unit.Branches[res.Name]
		if !ok || rec.Mode == ModeShared || rec.Mode == ModeReadonly {
			continue
		}
		if !strings.EqualFold(rec.Driver, res.Driver) {
			return nil, fmt.Errorf("driver changed for %q; check the stored branch before retrying", res.Name)
		}
		prov, err := m.Registry.Resolve(res, cfg.Dir)
		if err != nil {
			return nil, err
		}
		if err := checkCheckpointBranch(ctx, prov, rec, named); err != nil {
			return nil, fmt.Errorf("check %q: %w", res.Name, err)
		}
		branches = append(branches, checkpointBranch{resource: res, record: rec, provider: prov})
	}
	return branches, nil
}

func checkCheckpointBranch(ctx context.Context, prov Provider, rec BranchRecord, named bool) error {
	switch prov.(type) {
	case *RedisDriver, *PostgresDriver:
		if rec.Compute == ComputeShared {
			if named {
				return fmt.Errorf("%s with compute=shared does not support named checkpoints; use dedicated compute for checkpoints", rec.Driver)
			}
			return nil
		}
	case *FSDriver:
	default:
		return nil
	}
	if err := requireDirectory(rec.DataDir); err != nil {
		return err
	}
	switch prov.(type) {
	case *PostgresDriver:
		_, err := postgresRunning(ctx, rec)
		return err
	case *RedisDriver:
		_, err := rec.processRunning(ctx)
		return err
	}
	return nil
}

func checkRewindSource(prov Provider, req RewindRequest) error {
	switch prov.(type) {
	case *FSDriver, *RedisDriver, *PostgresDriver:
	default:
		// External providers may use opaque snapshot references.
		return nil
	}
	rec := req.Record
	if req.TargetName != "base" {
		parent := filepath.Join(rec.BranchDir, "checkpoints")
		if req.TargetName == "" || sanitizeCheckpointLabel(req.TargetName) != req.TargetName || req.TargetPath != filepath.Join(parent, req.TargetName) {
			return fmt.Errorf("unexpected checkpoint path %q", req.TargetPath)
		}
		if err := requireDirectory(parent); err != nil {
			return err
		}
	} else if req.TargetPath == "" {
		if rec.BaseSnapshotID != "" {
			return fmt.Errorf("missing directory for base %q", rec.BaseSnapshotID)
		}
		return nil
	}
	if err := requireDirectory(req.TargetPath); err != nil {
		return err
	}
	if _, ok := prov.(*PostgresDriver); ok {
		return CheckPGDataSafeToClone(req.TargetPath)
	}
	return nil
}
