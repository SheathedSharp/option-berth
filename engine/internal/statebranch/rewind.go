package statebranch

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/sheathedsharp/option-berth/engine/internal/groups"
)

var errUseUnitRewind = errors.New("use Manager.RewindUnit to validate and stage state changes")

type rewindStep struct {
	provider Provider
	request  RewindRequest
	paths    []rewindPath
	prepared BranchRecord
}

// The only commit point is publication of the new branch records together
// with phase "committed". Until then the old records and backups win.
type rewindIntent struct {
	Directory string          `json:"directory"`
	Phase     string          `json:"phase"`
	Resources []string        `json:"resources"`
	Restart   map[string]bool `json:"restart"`
	Starting  string          `json:"starting,omitempty"`
}

type rewindTxn struct {
	manager *Manager
	unit    UnitRecord
	intent  *rewindIntent
	steps   []rewindStep
}

func (tx *rewindTxn) dir() string {
	return filepath.Join(tx.manager.UnitDir(tx.unit.WorktreeID), tx.intent.Directory)
}

func (tx *rewindTxn) save() error {
	return writeMetadata(tx.manager.UnitDir(tx.unit.WorktreeID), unitMetaFile, unitFile{tx.unit, tx.intent})
}

func localRewind(prov Provider, rec BranchRecord) bool {
	switch prov.(type) {
	case *FSDriver:
		return true
	case *PostgresDriver, *RedisDriver:
		return rec.Compute != ComputeShared
	}
	return false
}

func (m *Manager) runRewind(ctx context.Context, unit UnitRecord, steps []rewindStep) (UnitRecord, error) {
	if len(steps) == 0 {
		return unit, nil
	}
	for _, step := range steps {
		req := step.request
		if localRewind(step.provider, req.Record) {
			continue
		}
		// Logical resets and external providers have no prepare/undo primitive.
		if len(steps) != 1 {
			return UnitRecord{}, fmt.Errorf("cannot undo a rewind of %q alongside other resources; use a separate state unit", req.Resource.Name)
		}
		result, err := step.provider.Rewind(ctx, req)
		if err != nil {
			return UnitRecord{}, fmt.Errorf("rewind %q: %w", req.Resource.Name, err)
		}
		unit.Branches[req.Resource.Name] = result.Record
		recomputeUnitTotals(&unit)
		return unit, m.saveUnit(unit)
	}
	dir, err := os.MkdirTemp(m.UnitDir(unit.WorktreeID), ".rewind-")
	if err != nil {
		return UnitRecord{}, err
	}
	if err := WriteOwnerMarker(dir, OwnerMarker{WorktreeID: unit.WorktreeID, Worktree: unit.WorktreeRoot, Driver: "rewind"}); err != nil {
		return UnitRecord{}, errors.Join(err, os.Remove(dir))
	}
	intent := &rewindIntent{Directory: filepath.Base(dir), Phase: "preparing", Restart: make(map[string]bool)}
	tx := &rewindTxn{manager: m, unit: unit, intent: intent, steps: steps}
	for _, step := range steps {
		intent.Resources = append(intent.Resources, step.request.Resource.Name)
	}
	if err := tx.save(); err != nil {
		return UnitRecord{}, errors.Join(err, SafeRemoveOwnedDir(m.UnitDir(unit.WorktreeID), dir))
	}
	if err := tx.apply(ctx); err != nil {
		if recoveryErr := tx.recover(context.WithoutCancel(ctx)); recoveryErr != nil {
			return UnitRecord{}, errors.Join(err, fmt.Errorf("rewind recovery incomplete at %s; inspect and rerun oberth state rewind: %w", dir, recoveryErr))
		}
		return UnitRecord{}, err
	}
	if err := tx.cleanup(); err != nil {
		return UnitRecord{}, fmt.Errorf("rewind committed; rerun oberth state rewind to finish cleanup: %w", err)
	}
	return tx.unit, nil
}

func (tx *rewindTxn) apply(ctx context.Context) error {
	for i := range tx.steps {
		step := &tx.steps[i]
		req := step.request
		name := req.Resource.Name
		dir := filepath.Join(tx.dir(), name)
		if err := os.Mkdir(dir, 0o700); err != nil {
			return err
		}
		paths, err := rewindPaths(req.Record, dir)
		if err != nil {
			return err
		}
		step.paths = paths
		step.prepared, err = prepareRewind(ctx, req, paths)
		if err != nil {
			return fmt.Errorf("prepare rewind %q: %w", name, err)
		}
		if req.Record.Driver != "fs" {
			live, err := req.Record.processRunning(ctx)
			if err != nil {
				return err
			}
			tx.intent.Restart[name] = live
		}
	}
	if err := tx.checkBackups(); err != nil {
		return err
	}
	tx.intent.Phase = "switching"
	if err := tx.save(); err != nil {
		return err
	}
	for _, step := range tx.steps {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := tx.stop(ctx, step); err != nil {
			return err
		}
	}
	for _, step := range tx.steps {
		for _, path := range step.paths {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := path.install(); err != nil {
				return fmt.Errorf("install %s: %w", path.live, err)
			}
		}
	}
	result := tx.unit
	result.Branches = maps.Clone(tx.unit.Branches)
	for _, step := range tx.steps {
		if err := tx.start(ctx, step); err != nil {
			return err
		}
		req := step.request
		name := req.Resource.Name
		rec := step.prepared
		current := tx.unit.Branches[name]
		rec.PID, rec.ProcessStartedAt, rec.State = current.PID, current.ProcessStartedAt, current.State
		status, err := step.provider.Status(ctx, StatusRequest{Resource: req.Resource, ManifestDir: req.ManifestDir, Record: rec})
		if err != nil {
			return err
		}
		rec = status.Record
		if rec.State == StateBroken || (tx.intent.Restart[name] && rec.State != StateRunning) {
			return fmt.Errorf("rewound resource %q is %s: %s", name, rec.State, rec.Detail)
		}
		rec.UpdatedAt = time.Now().UTC()
		rec.LastActiveAt = rec.UpdatedAt
		result.Branches[name] = rec
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	recomputeUnitTotals(&result)
	result.UpdatedAt = time.Now().UTC()
	committed := *tx.intent
	committed.Phase = "committed"
	if err := writeMetadata(tx.manager.UnitDir(result.WorktreeID), unitMetaFile, unitFile{result, &committed}); err != nil {
		return err
	}
	tx.unit, tx.intent = result, &committed
	return nil
}

func (tx *rewindTxn) stop(ctx context.Context, step rewindStep) error {
	req := step.request
	name := req.Resource.Name
	if !tx.intent.Restart[name] {
		return nil
	}
	rec := tx.unit.Branches[name]
	susp, ok := step.provider.(Suspender)
	if !ok {
		return fmt.Errorf("cannot suspend %q", name)
	}
	stopped, err := susp.Suspend(ctx, SuspendRequest{Resource: req.Resource, ManifestDir: req.ManifestDir, Record: rec})
	if err != nil {
		return fmt.Errorf("stop %q for rewind: %w", name, err)
	}
	rec.clearProcess()
	rec.State = stopped.State
	tx.unit.Branches[name] = rec
	return tx.save()
}

func (tx *rewindTxn) start(ctx context.Context, step rewindStep) error {
	req := step.request
	name := req.Resource.Name
	if !tx.intent.Restart[name] {
		return nil
	}
	rec := tx.unit.Branches[name]
	if live, err := rec.processRunning(ctx); err != nil || live {
		return err
	}
	rec.clearProcess()
	tx.intent.Starting = name
	if err := tx.save(); err != nil {
		tx.intent.Starting = ""
		return err
	}
	// Do not interrupt pg_ctl between launching the child and recording its PID.
	var err error
	switch driver := step.provider.(type) {
	case *PostgresDriver:
		err = driver.startPG(context.WithoutCancel(ctx), req.Resource.Options, &rec)
	case *RedisDriver:
		err = driver.startChildRedis(context.WithoutCancel(ctx), req.Resource.Options, &rec)
	default:
		return fmt.Errorf("unexpected restart request for %q", name)
	}
	tx.intent.Starting = ""
	tx.unit.Branches[name] = rec
	return errors.Join(err, tx.save())
}

func (tx *rewindTxn) cleanup() error {
	if err := requireDirectory(tx.dir()); err == nil {
		if err := checkOwner(tx.dir(), tx.unit, "", "rewind"); err != nil {
			return err
		}
		if err := SafeRemoveOwnedDir(tx.manager.UnitDir(tx.unit.WorktreeID), tx.dir()); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return tx.manager.saveUnit(tx.unit)
}

func (tx *rewindTxn) checkBackups() error {
	entries, err := os.ReadDir(tx.dir())
	if err != nil {
		return err
	}
	if len(entries) != len(tx.steps)+1 { // one directory per branch plus ownership marker
		return fmt.Errorf("incomplete rewind inventory in %s", tx.dir())
	}
	seen := make(map[string]bool)
	for _, step := range tx.steps {
		name := step.request.Resource.Name
		if seen[name] {
			return fmt.Errorf("duplicate rewind record for %q", name)
		}
		seen[name] = true
		for i, path := range step.paths {
			if err := path.checkCopies(i == 0); err != nil {
				return err
			}
		}
	}
	return nil
}

func (tx *rewindTxn) recover(ctx context.Context) error {
	if tx.intent.Phase == "switching" {
		if tx.intent.Starting != "" {
			return fmt.Errorf("interrupted launch of %q; verify the child identity manually before restoring files", tx.intent.Starting)
		}
		if err := tx.checkBackups(); err != nil {
			return err
		}
		for _, step := range tx.steps {
			if _, err := os.Lstat(step.paths[0].old); err == nil {
				if err := tx.stop(ctx, step); err != nil {
					return err
				}
			} else if !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
		for _, step := range tx.steps {
			for _, path := range step.paths {
				if err := path.restore(); err != nil {
					return fmt.Errorf("restore %s: %w", path.live, err)
				}
			}
		}
		for _, step := range tx.steps {
			if err := tx.start(ctx, step); err != nil {
				return err
			}
		}
		tx.intent.Phase = "restored"
		if err := tx.save(); err != nil {
			return err
		}
	}
	return tx.cleanup()
}

func (m *Manager) recoverRewind(ctx context.Context, cfg *groups.Config, id string, unit UnitRecord, pending *rewindIntent) (UnitRecord, error) {
	dir := pending.Directory
	if !strings.HasPrefix(dir, ".rewind-") || filepath.Base(dir) != dir || len(pending.Resources) == 0 {
		return UnitRecord{}, errors.New("invalid rewind record; inspect unit.json")
	}
	if _, ok := unit.Branches[dir]; ok {
		return UnitRecord{}, errors.New("rewind directory overlaps a branch")
	}
	if _, err := m.validateUnit(id, unit, dir); err != nil {
		return UnitRecord{}, err
	}
	tx := &rewindTxn{manager: m, unit: unit, intent: pending}
	if err := requireDirectory(tx.dir()); err == nil {
		if err := checkOwner(tx.dir(), unit, "", "rewind"); err != nil {
			return UnitRecord{}, err
		}
	} else if pending.Phase == "switching" || !errors.Is(err, os.ErrNotExist) {
		return UnitRecord{}, err
	}
	switch pending.Phase {
	case "preparing", "restored", "committed":
	case "switching":
		for _, name := range pending.Resources {
			rec, ok := unit.Branches[name]
			res, found := cfg.StateNamed(name)
			if !ok || !found || rec.Mode == ModeShared || rec.Mode == ModeReadonly || !strings.EqualFold(rec.Driver, res.Driver) {
				return UnitRecord{}, fmt.Errorf("restore the manifest for %q before recovering the rewind", name)
			}
			prov, err := m.Registry.Resolve(res, cfg.Dir)
			if err != nil || !localRewind(prov, rec) {
				return UnitRecord{}, fmt.Errorf("cannot recover driver for %q", name)
			}
			if rec.Driver != "fs" {
				if _, recorded := pending.Restart[name]; !recorded {
					return UnitRecord{}, fmt.Errorf("missing restart decision for %q; inspect unit.json", name)
				}
			}
			branchDir := filepath.Join(tx.dir(), name)
			if err := requireDirectory(branchDir); err != nil {
				return UnitRecord{}, err
			}
			paths, err := rewindPaths(rec, branchDir)
			if err != nil {
				return UnitRecord{}, err
			}
			tx.steps = append(tx.steps, rewindStep{provider: prov, request: RewindRequest{Resource: res, ManifestDir: cfg.Dir, Record: rec}, paths: paths})
		}
	default:
		return UnitRecord{}, errors.New("unknown rewind phase; inspect unit.json")
	}
	phase := pending.Phase
	if err := tx.recover(ctx); err != nil {
		return UnitRecord{}, fmt.Errorf("recover interrupted rewind: %w", err)
	}
	return UnitRecord{}, fmt.Errorf("recovered previous rewind (%s); no new rewind attempted; check oberth state status before retrying", phase)
}
