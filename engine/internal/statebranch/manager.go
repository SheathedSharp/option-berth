package statebranch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/sheathedsharp/option-berth/engine/internal/groups"
	"github.com/sheathedsharp/option-berth/engine/internal/paths"
)

const unitMetaFile = "unit.json"

// ForkOptions controls how a coordinated Worktree State Unit is forked.
type ForkOptions struct {
	// Only restricts forking to the named resources (empty = all declared).
	Only []string
	// From names an optional sibling worktree path, worktree identity (`wt_...`),
	// or `<wt_...>:<checkpoint>` to branch from instead of master.
	From string
	// RefreshBase forces refreshing the shared golden base snapshot from master.
	RefreshBase bool
	// ForceRecreate rebuilds existing branches even when already present.
	ForceRecreate bool
}

// Manager coordinates multi-resource Worktree State Units under BranchesRoot
// and shares immutable golden bases under BasesRoot.
type Manager struct {
	BranchesRoot string
	BasesRoot    string
	Registry     *Registry
	BasePool     *BasePool
}

// DefaultManager returns a Manager anchored at paths.StateBranches() and
// paths.StateBases().
func DefaultManager() *Manager {
	return NewManager(paths.StateBranches(), paths.StateBases(), nil)
}

// NewManager creates an isolated Manager suitable for production or tests.
func NewManager(branchesRoot, basesRoot string, registry *Registry) *Manager {
	if registry == nil {
		registry = NewRegistry()
	}
	return &Manager{
		BranchesRoot: branchesRoot,
		BasesRoot:    basesRoot,
		Registry:     registry,
		BasePool:     NewBasePool(basesRoot),
	}
}

// UnitDir returns the managed workspace directory for worktreeID.
func (m *Manager) UnitDir(worktreeID string) string {
	return filepath.Join(m.BranchesRoot, worktreeID)
}

// unitLockPath returns the advisory lock path for worktreeID. It lives under a
// sibling `.locks/` directory outside UnitDir so DestroyUnit can safely remove
// UnitDir without unlinking or conflicting with the open lock handle.
func (m *Manager) unitLockPath(worktreeID string) string {
	return filepath.Join(m.BranchesRoot, ".locks", worktreeID+".lock")
}

func (m *Manager) lockUnit(ctx context.Context, worktreeID string) (*fileLock, error) {
	return acquireFileLock(ctx, m.unitLockPath(worktreeID))
}

// ForkUnit ensures or forks the coordinated Worktree State Unit declared by
// cfg for worktreeRoot. All resources in `cfg.State` (or opts.Only) are
// coordinated together under one worktree identity and returned as a single
// UnitRecord ready to inject `${state.<name>.<field>}` bindings into services.
func (m *Manager) ForkUnit(ctx context.Context, worktreeRoot string, cfg *groups.Config, opts ForkOptions) (UnitRecord, error) {
	if cfg == nil {
		return UnitRecord{}, errors.New("manifest config is nil")
	}
	wtID, canonicalRoot := worktreeIdentity(worktreeRoot, cfg.Dir)

	inventory, err := m.lockInventory(ctx, true)
	if err != nil {
		return UnitRecord{}, fmt.Errorf("lock state inventory for fork: %w", err)
	}
	defer inventory.Release()

	// Resolve any sibling fork source before acquiring our own unit lock so
	// concurrent sibling forks cannot deadlock across two worktree locks.
	var siblingUnit *UnitRecord
	siblingCheckpoint := ""
	if strings.TrimSpace(opts.From) != "" {
		su, cpName, err := m.resolveSiblingSource(opts.From)
		if err != nil {
			return UnitRecord{}, err
		}
		siblingUnit = &su
		siblingCheckpoint = cpName
	}

	selected, err := selectResources(cfg.State, opts.Only)
	if err != nil {
		return UnitRecord{}, err
	}

	lk, err := m.lockUnit(ctx, wtID)
	if err != nil {
		return UnitRecord{}, fmt.Errorf("lock state unit %s: %w", wtID, err)
	}
	defer lk.Release()

	unitDir := m.UnitDir(wtID)
	if err := m.claimCheckout(wtID, canonicalRoot); err != nil {
		return UnitRecord{}, err
	}

	unit, err := m.loadCheckoutUnit(wtID)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return UnitRecord{}, err
	}
	now := time.Now().UTC()
	if err != nil {
		unit = UnitRecord{
			WorktreeID:   wtID,
			WorktreeRoot: canonicalRoot,
			ProjectName:  cfg.Name,
			Branches:     make(map[string]BranchRecord),
			CreatedAt:    now,
			UpdatedAt:    now,
		}
	}
	if unit.Branches == nil {
		unit.Branches = make(map[string]BranchRecord)
	}
	unit.WorktreeRoot = canonicalRoot
	unit.ProjectName = cfg.Name
	unit.Exists, err = checkoutExists(canonicalRoot)
	if err != nil {
		return UnitRecord{}, err
	}

	for _, res := range selected {
		prov, err := m.Registry.Resolve(res, cfg.Dir)
		if err != nil {
			return UnitRecord{}, err
		}
		existing, hasExisting := unit.Branches[res.Name]
		if hasExisting {
			if !strings.EqualFold(res.Driver, existing.Driver) {
				return UnitRecord{}, fmt.Errorf("driver changed for %q; check the stored branch before retrying", res.Name)
			}
			st, err := prov.Status(ctx, StatusRequest{Resource: res, ManifestDir: cfg.Dir, Record: existing})
			if err != nil {
				return UnitRecord{}, fmt.Errorf("inspect %q before fork: %w", res.Name, err)
			}
			rec := st.Record
			if opts.ForceRecreate || siblingUnit != nil {
				if rec.State == StateRunning {
					return UnitRecord{}, fmt.Errorf("suspend running state %q before replacing its data", res.Name)
				}
			} else {
				if rec.State == StateSuspended {
					if susp, ok := prov.(Suspender); ok {
						rec, err = susp.Wake(ctx, SuspendRequest{Resource: res, ManifestDir: cfg.Dir, Record: rec})
						if err != nil {
							return UnitRecord{}, fmt.Errorf("wake %q before fork: %w", res.Name, err)
						}
					}
				}
				if rec.State == StateReady || rec.State == StateRunning {
					rec.LastActiveAt = time.Now().UTC()
					if err := m.recordBranch(&unit, res.Name, rec); err != nil {
						return UnitRecord{}, err
					}
					continue
				}
			}
		}

		branchDir := filepath.Join(unitDir, res.Name)
		if err := WriteOwnerMarker(branchDir, OwnerMarker{
			CreatedBy:  ownerMarkerCreator,
			WorktreeID: wtID,
			Worktree:   canonicalRoot,
			Resource:   res.Name,
			Driver:     res.Driver,
		}); err != nil {
			return UnitRecord{}, err
		}

		req := ForkRequest{
			WorktreeID:   wtID,
			WorktreeRoot: canonicalRoot,
			Resource:     res,
			ManifestDir:  cfg.Dir,
			BranchDir:    branchDir,
			BasePool:     m.BasePool,
			RefreshBase:  opts.RefreshBase,
		}
		if hasExisting {
			cp := existing
			req.Existing = &cp
		}
		if siblingUnit != nil {
			if srcBranch, ok := siblingUnit.Branches[res.Name]; ok {
				if siblingCheckpoint != "" {
					cpRec, found := findCheckpoint(srcBranch, siblingCheckpoint)
					if !found {
						return UnitRecord{}, fmt.Errorf("sibling worktree %s resource %q has no checkpoint %q", siblingUnit.WorktreeID, res.Name, siblingCheckpoint)
					}
					req.BaseSnapshotDir = cpRec.Path
					req.BaseSnapshotID = siblingUnit.WorktreeID + ":" + siblingCheckpoint
					req.ForkedFrom = siblingUnit.WorktreeID + ":" + siblingCheckpoint
				} else {
					req.BaseSnapshotDir = srcBranch.DataDir
					req.BaseSnapshotID = siblingUnit.WorktreeID
					req.ForkedFrom = siblingUnit.WorktreeID
				}
			}
		}

		fres, err := prov.Fork(ctx, req)
		if err != nil {
			return UnitRecord{}, fmt.Errorf("state %q (%s): %w", res.Name, res.Driver, err)
		}
		rec := fres.Record
		rec.WorktreeID = wtID
		rec.WorktreeRoot = canonicalRoot
		rec.Resource = res.Name
		rec.BranchDir = branchDir
		rec.UpdatedAt = time.Now().UTC()
		rec.LastActiveAt = rec.UpdatedAt
		if hasExisting && len(existing.Checkpoints) > 0 && !opts.ForceRecreate {
			rec.Checkpoints = existing.Checkpoints
		}
		if err := m.recordBranch(&unit, res.Name, rec); err != nil {
			return UnitRecord{}, err
		}
	}

	recomputeUnitTotals(&unit)
	if err := m.saveUnit(unit); err != nil {
		return UnitRecord{}, err
	}
	return unit, nil
}

// StatusUnit observes the live status of all declared and persisted branches
// for worktreeRoot. It is read-only and never starts child processes or mutates
// master.
func (m *Manager) StatusUnit(ctx context.Context, worktreeRoot string, cfg *groups.Config) (UnitRecord, error) {
	manifestDir := ""
	projectName := ""
	if cfg != nil {
		manifestDir = cfg.Dir
		projectName = cfg.Name
	}
	wtID, canonicalRoot := worktreeIdentity(worktreeRoot, manifestDir)
	unit, err := m.loadCheckoutUnit(wtID)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return UnitRecord{}, err
	}
	if err != nil {
		unit = UnitRecord{
			WorktreeID:   wtID,
			WorktreeRoot: canonicalRoot,
			ProjectName:  projectName,
			Branches:     make(map[string]BranchRecord),
		}
	}
	unit.Exists, err = checkoutExists(unit.WorktreeRoot)
	if err != nil {
		return UnitRecord{}, err
	}
	if unit.Branches == nil {
		unit.Branches = make(map[string]BranchRecord)
	}
	if cfg != nil {
		for _, res := range cfg.State {
			existing, ok := unit.Branches[res.Name]
			if !ok {
				unit.Branches[res.Name] = BranchRecord{
					WorktreeID:      wtID,
					WorktreeRoot:    canonicalRoot,
					Resource:        res.Name,
					Driver:          res.Driver,
					Mode:            IsolationMode(res.EffectiveMode()),
					Compute:         ComputeMode(res.EffectiveCompute()),
					State:           StateNotCreated,
					StorageStrategy: StrategyNone,
					ConfigDelta:     cloneStringMap(res.ConfigDelta),
					BudgetStatus:    EvaluateBudget(0, budgetMax(res.Budget)),
				}
				continue
			}
			prov, err := m.Registry.Resolve(res, cfg.Dir)
			if err != nil {
				existing.State = StateBroken
				existing.Detail = err.Error()
				unit.Branches[res.Name] = existing
				continue
			}
			if st, err := prov.Status(ctx, StatusRequest{Resource: res, ManifestDir: cfg.Dir, Record: existing}); err == nil {
				unit.Branches[res.Name] = st.Record
			} else {
				existing.State = StateBroken
				existing.Detail = err.Error()
				unit.Branches[res.Name] = existing
			}
		}
	}
	recomputeUnitTotals(&unit)
	return unit, nil
}

// CheckpointUnit captures a coordinated point-in-time CoW snapshot across all
// branched/ephemeral resources of the worktree state unit.
func (m *Manager) CheckpointUnit(ctx context.Context, worktreeRoot string, cfg *groups.Config, label string) (UnitRecord, string, error) {
	if cfg == nil {
		return UnitRecord{}, "", errors.New("manifest config is nil")
	}
	label = sanitizeCheckpointLabel(label)
	wtID, _ := worktreeIdentity(worktreeRoot, cfg.Dir)
	lk, err := m.lockUnit(ctx, wtID)
	if err != nil {
		return UnitRecord{}, "", fmt.Errorf("lock state unit %s: %w", wtID, err)
	}
	defer lk.Release()

	unit, err := m.loadCheckoutUnit(wtID)
	if err != nil {
		return UnitRecord{}, "", fmt.Errorf("load state for worktree %s: %w", wtID, err)
	}
	branches, err := m.checkpointBranches(ctx, cfg, unit, true)
	if err != nil {
		return UnitRecord{}, "", err
	}
	progress := unit
	progress.Branches = maps.Clone(unit.Branches)
	now := time.Now().UTC()
	for _, branch := range branches {
		res, rec, prov := branch.resource, branch.record, branch.provider
		cpDir := filepath.Join(rec.BranchDir, "checkpoints", label)
		cpRec := rec
		snap, err := prov.Snapshot(ctx, SnapshotRequest{
			WorktreeID:   wtID,
			WorktreeRoot: unit.WorktreeRoot,
			Resource:     res,
			ManifestDir:  cfg.Dir,
			TargetDir:    cpDir,
			Branch:       &cpRec,
			Label:        label,
		})
		// A checkpoint can restart Postgres even when cloning fails. Persist
		// its new identity without publishing an incomplete checkpoint set.
		if cpRec.PID != rec.PID || !cpRec.ProcessStartedAt.Equal(rec.ProcessStartedAt) || cpRec.State != rec.State {
			rec = cpRec
			progress.Branches[res.Name] = rec
			if saveErr := m.saveUnit(progress); saveErr != nil {
				return UnitRecord{}, "", errors.Join(err, saveErr)
			}
		}
		if err != nil {
			return UnitRecord{}, "", fmt.Errorf("checkpoint %q on %q: %w", label, res.Name, err)
		}
		rec.Checkpoints = upsertCheckpoint(rec.Checkpoints, CheckpointRecord{
			Name:        label,
			CreatedAt:   now,
			Path:        snap.Path,
			Strategy:    snap.Strategy,
			Bytes:       snap.Bytes,
			ConfigDelta: cloneStringMap(rec.ConfigDelta),
		})
		rec.UpdatedAt = now
		rec.LastActiveAt = now
		unit.Branches[res.Name] = rec
	}
	recomputeUnitTotals(&unit)
	if err := m.saveUnit(unit); err != nil {
		return UnitRecord{}, "", err
	}
	return unit, label, nil
}

// RewindUnit rolls the coordinated worktree state unit back to target (a named
// checkpoint, the latest checkpoint when target is empty, or "base" to reset
// to the initial fork baseline).
func (m *Manager) RewindUnit(ctx context.Context, worktreeRoot string, cfg *groups.Config, target string) (UnitRecord, error) {
	if cfg == nil {
		return UnitRecord{}, errors.New("manifest config is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	wtID, _ := worktreeIdentity(worktreeRoot, cfg.Dir)
	// A sibling fork reads its source without acquiring the source unit lock.
	inventory, err := m.lockInventory(ctx, false)
	if err != nil {
		return UnitRecord{}, err
	}
	defer inventory.Release()
	lk, err := m.lockUnit(ctx, wtID)
	if err != nil {
		return UnitRecord{}, fmt.Errorf("lock state unit %s: %w", wtID, err)
	}
	defer lk.Release()

	unit, pending, err := m.readUnitFile(wtID)
	if err != nil {
		return UnitRecord{}, fmt.Errorf("read state branch for worktree %s: %w", wtID, err)
	}
	if err := m.checkCheckout(wtID, unit); err != nil {
		return UnitRecord{}, err
	}
	if pending != nil {
		return m.recoverRewind(ctx, cfg, wtID, unit, pending)
	}
	if _, err := m.validateUnit(wtID, unit, ""); err != nil {
		return UnitRecord{}, err
	}
	target = strings.TrimSpace(target)
	branches, err := m.checkpointBranches(ctx, cfg, unit, target != "base")
	if err != nil {
		return UnitRecord{}, err
	}
	steps := make([]rewindStep, 0, len(branches))
	for _, branch := range branches {
		res, rec := branch.resource, branch.record
		req := RewindRequest{
			Resource:    res,
			ManifestDir: cfg.Dir,
			Record:      rec,
		}
		if target == "base" {
			req.TargetName = "base"
			req.TargetPath = rec.BaseSnapshotDir
			req.TargetConfigDelta = cloneStringMap(res.ConfigDelta)
		} else {
			cpName := target
			if cpName == "" {
				if len(rec.Checkpoints) == 0 {
					return UnitRecord{}, fmt.Errorf("resource %q has no checkpoints (pass `base` to rewind to initial fork)", res.Name)
				}
				cpName = rec.Checkpoints[len(rec.Checkpoints)-1].Name
			}
			cp, found := findCheckpoint(rec, cpName)
			if !found {
				return UnitRecord{}, fmt.Errorf("resource %q has no checkpoint named %q", res.Name, cpName)
			}
			req.TargetName = cp.Name
			req.TargetPath = cp.Path
			req.TargetConfigDelta = cloneStringMap(cp.ConfigDelta)
		}
		if err := checkRewindSource(branch.provider, req); err != nil {
			return UnitRecord{}, fmt.Errorf("check rewind %q to %q: %w", res.Name, req.TargetName, err)
		}
		steps = append(steps, rewindStep{provider: branch.provider, request: req})
	}
	return m.runRewind(ctx, unit, steps)
}

// DiffUnit inspects minimal config and data deltas across the worktree's
// branches compared to their fork baseline.
func (m *Manager) DiffUnit(ctx context.Context, worktreeRoot string, cfg *groups.Config, resourceFilter string) ([]StateDiff, error) {
	if cfg == nil {
		return nil, errors.New("manifest config is nil")
	}
	wtID, _ := worktreeIdentity(worktreeRoot, cfg.Dir)
	unit, err := m.loadCheckoutUnit(wtID)
	if err != nil {
		return nil, fmt.Errorf("load state for worktree %s: %w", wtID, err)
	}
	var out []StateDiff
	for _, res := range cfg.State {
		if resourceFilter != "" && res.Name != resourceFilter {
			continue
		}
		rec, ok := unit.Branches[res.Name]
		if !ok {
			continue
		}
		prov, err := m.Registry.Resolve(res, cfg.Dir)
		if err != nil {
			return nil, err
		}
		if differ, ok := prov.(Differ); ok {
			d, err := differ.Diff(ctx, DiffRequest{Resource: res, ManifestDir: cfg.Dir, Record: rec})
			if err != nil {
				return nil, fmt.Errorf("diff %q: %w", res.Name, err)
			}
			out = append(out, d)
		} else {
			out = append(out, StateDiff{
				Resource:   res.Name,
				Driver:     res.Driver,
				Mode:       rec.Mode,
				DeltaBytes: rec.DeltaBytes,
				Summary:    "driver does not expose structured diff",
			})
		}
	}
	return out, nil
}

// SuspendUnit pauses all dedicated child engines in the worktree state unit
// while preserving CoW disk state and config deltas intact. worktreeIDOrRoot
// accepts either a checkout path or a `wt_...` worktree identity.
func (m *Manager) SuspendUnit(ctx context.Context, worktreeIDOrRoot string, cfg *groups.Config) (UnitRecord, error) {
	manifestDir := ""
	if cfg != nil {
		manifestDir = cfg.Dir
	}
	wtID, _ := resolveUnitID(worktreeIDOrRoot, manifestDir)
	if wtID == "" {
		return UnitRecord{}, nil
	}
	if _, err := os.Stat(m.UnitDir(wtID)); errors.Is(err, os.ErrNotExist) {
		return UnitRecord{}, nil
	}
	lk, err := m.lockUnit(ctx, wtID)
	if err != nil {
		return UnitRecord{}, fmt.Errorf("lock state unit %s: %w", wtID, err)
	}
	defer lk.Release()

	unit, err := m.loadCheckoutUnit(wtID)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return UnitRecord{}, nil
		}
		return UnitRecord{}, err
	}
	for name, rec := range unit.Branches {
		res, _ := resourceFromConfig(cfg, name, rec)
		updated, err := m.suspendBranch(ctx, res, manifestDir, rec)
		if err != nil {
			return UnitRecord{}, fmt.Errorf("suspend %q: %w", name, err)
		}
		if err := m.recordBranch(&unit, name, updated); err != nil {
			return UnitRecord{}, err
		}
	}
	recomputeUnitTotals(&unit)
	if err := m.saveUnit(unit); err != nil {
		return UnitRecord{}, err
	}
	return unit, nil
}

func (m *Manager) suspendBranch(ctx context.Context, res groups.StateResource, manifestDir string, rec BranchRecord) (BranchRecord, error) {
	if !strings.EqualFold(res.Driver, rec.Driver) {
		return rec, fmt.Errorf("driver changed for %q; check the stored branch before retrying", res.Name)
	}
	prov, err := m.Registry.Resolve(res, manifestDir)
	if err != nil {
		return rec, err
	}
	if susp, ok := prov.(Suspender); ok {
		updated, err := susp.Suspend(ctx, SuspendRequest{Resource: res, ManifestDir: manifestDir, Record: rec})
		if err != nil {
			return rec, err
		}
		// The manager owns these coordinates even when an external provider
		// returns only the lifecycle fields.
		updated.WorktreeID, updated.WorktreeRoot = rec.WorktreeID, rec.WorktreeRoot
		updated.Driver, updated.Resource, updated.BranchDir = rec.Driver, rec.Resource, rec.BranchDir
		return updated, nil
	}
	if rec.PID != 0 || rec.State == StateRunning {
		return rec, fmt.Errorf("provider %q cannot suspend a running branch", res.Driver)
	}
	return rec, nil
}

// Save a changed process identity before touching the next resource. A later
// provider error must not strand a child or leave a stale PID in unit.json.
func (m *Manager) recordBranch(unit *UnitRecord, name string, rec BranchRecord) error {
	old := unit.Branches[name]
	unit.Branches[name] = rec
	if old.PID == rec.PID && old.ProcessStartedAt.Equal(rec.ProcessStartedAt) {
		return nil
	}
	recomputeUnitTotals(unit)
	return m.saveUnit(*unit)
}

// WakeUnit resumes suspended dedicated child engines in the worktree state unit.
func (m *Manager) WakeUnit(ctx context.Context, worktreeRoot string, cfg *groups.Config) (UnitRecord, error) {
	if cfg == nil {
		return UnitRecord{}, errors.New("manifest config is nil")
	}
	wtID, _ := worktreeIdentity(worktreeRoot, cfg.Dir)
	lk, err := m.lockUnit(ctx, wtID)
	if err != nil {
		return UnitRecord{}, fmt.Errorf("lock state unit %s: %w", wtID, err)
	}
	defer lk.Release()

	unit, err := m.loadCheckoutUnit(wtID)
	if err != nil {
		return UnitRecord{}, fmt.Errorf("load state for worktree %s: %w", wtID, err)
	}
	for _, res := range cfg.State {
		rec, ok := unit.Branches[res.Name]
		if !ok {
			continue
		}
		prov, err := m.Registry.Resolve(res, cfg.Dir)
		if err != nil {
			return UnitRecord{}, err
		}
		if susp, ok := prov.(Suspender); ok {
			updated, err := susp.Wake(ctx, SuspendRequest{Resource: res, ManifestDir: cfg.Dir, Record: rec})
			if err != nil {
				return UnitRecord{}, fmt.Errorf("wake %q: %w", res.Name, err)
			}
			if err := m.recordBranch(&unit, res.Name, updated); err != nil {
				return UnitRecord{}, err
			}
		}
	}
	recomputeUnitTotals(&unit)
	if err := m.saveUnit(unit); err != nil {
		return UnitRecord{}, err
	}
	return unit, nil
}

// PromoteUnit exports strictly read-only diffs/patches of the worktree's state
// changes for human review. Master is never modified.
func (m *Manager) PromoteUnit(ctx context.Context, worktreeRoot string, cfg *groups.Config, resourceFilter string) ([]PromoteExport, error) {
	if cfg == nil {
		return nil, errors.New("manifest config is nil")
	}
	wtID, _ := worktreeIdentity(worktreeRoot, cfg.Dir)
	unit, err := m.loadCheckoutUnit(wtID)
	if err != nil {
		return nil, fmt.Errorf("load state for worktree %s: %w", wtID, err)
	}
	var out []PromoteExport
	for _, res := range cfg.State {
		if resourceFilter != "" && res.Name != resourceFilter {
			continue
		}
		rec, ok := unit.Branches[res.Name]
		if !ok {
			continue
		}
		prov, err := m.Registry.Resolve(res, cfg.Dir)
		if err != nil {
			return nil, err
		}
		if promoter, ok := prov.(Promoter); ok {
			exp, err := promoter.Promote(ctx, PromoteRequest{Resource: res, ManifestDir: cfg.Dir, Record: rec})
			if err != nil {
				return nil, fmt.Errorf("promote %q: %w", res.Name, err)
			}
			exp.ReadOnly = true
			out = append(out, exp)
		}
	}
	return out, nil
}

// DestroyUnit tears down all state branches owned by worktreeIDOrRoot, stops
// dedicated child engines, drops logical branch DBs, and removes ONLY the
// verified owned unit workspace under BranchesRoot.
func (m *Manager) DestroyUnit(ctx context.Context, worktreeIDOrRoot string, cfg *groups.Config) (int64, error) {
	manifestDir := ""
	if cfg != nil {
		manifestDir = cfg.Dir
	}
	wtID, _ := resolveUnitID(worktreeIDOrRoot, manifestDir)
	if wtID == "" {
		return 0, nil
	}
	if _, err := os.Stat(m.UnitDir(wtID)); errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	lk, err := m.lockUnit(ctx, wtID)
	if err != nil {
		return 0, fmt.Errorf("lock state unit %s: %w", wtID, err)
	}
	defer lk.Release()

	unit, err := m.inspectUnit(wtID)
	if err != nil {
		return 0, err
	}
	return m.destroyLocked(ctx, unit, cfg, manifestDir)
}

func (m *Manager) destroyLocked(ctx context.Context, unit UnitRecord, cfg *groups.Config, manifestDir string) (int64, error) {
	// Direct CLI handlers can be called before Cobra installs a context.
	if ctx == nil {
		ctx = context.Background()
	}
	unitDir := m.UnitDir(unit.WorktreeID)
	size, err := MeasureDirBytes(unitDir)
	if err != nil {
		return 0, err
	}
	var reclaimed int64
	for name, rec := range unit.Branches {
		if err := ctx.Err(); err != nil {
			return reclaimed, err
		}
		if err := m.checkDestroyTarget(unit); err != nil {
			return reclaimed, err
		}
		res, _ := resourceFromConfig(cfg, name, rec)
		if !strings.EqualFold(res.Driver, rec.Driver) {
			return reclaimed, fmt.Errorf("driver changed for %q; check the stored branch before retrying", name)
		}
		prov, err := m.Registry.Resolve(res, manifestDir)
		if err != nil {
			return reclaimed, err
		}
		result, err := prov.Destroy(ctx, DestroyRequest{
			Resource: res, ManifestDir: manifestDir, Record: rec, BranchesRoot: m.BranchesRoot,
		})
		if err != nil {
			return reclaimed, fmt.Errorf("destroy state %q: %w", name, err)
		}
		if !result.Destroyed {
			return reclaimed, fmt.Errorf("provider did not confirm removal of %q", name)
		}
		// External providers can leave the manager-owned workspace behind.
		if err := SafeRemoveOwnedDir(unitDir, rec.BranchDir); err != nil {
			return reclaimed, err
		}
		reclaimed += result.ReclaimedBytes
		delete(unit.Branches, name)
		recomputeUnitTotals(&unit)
		if err := m.saveUnit(unit); err != nil {
			return reclaimed, err
		}
	}
	if err := m.checkDestroyTarget(unit); err != nil {
		return reclaimed, err
	}
	if err := SafeRemoveOwnedDir(m.BranchesRoot, unitDir); err != nil {
		return reclaimed, err
	}
	return max(size, reclaimed), nil
}

// PruneGone finds every persisted Worktree State Unit whose worktree checkout
// directory no longer exists on disk (`exists: false`) and destroys its
// orphaned branch clones, followed by pruning unreferenced golden bases.
// Existing worktrees and master data are NEVER touched.
func (m *Manager) PruneGone(ctx context.Context, dryRun bool) (PruneReport, error) {
	if err := requireDirectory(m.BranchesRoot); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			if _, baseErr := os.Lstat(m.BasesRoot); errors.Is(baseErr, os.ErrNotExist) {
				return PruneReport{DryRun: dryRun}, nil
			}
		}
		return PruneReport{}, fmt.Errorf("cannot inspect state branch inventory: %w", err)
	}
	if !dryRun {
		inventory, err := m.lockInventory(ctx, false)
		if err != nil {
			return PruneReport{}, fmt.Errorf("lock state inventory for prune: %w", err)
		}
		defer inventory.Release()
	}
	units, err := m.readUnits()
	if err != nil {
		return PruneReport{}, err
	}
	units, err = pruneOrder(units)
	if err != nil {
		return PruneReport{}, err
	}
	rep := PruneReport{DryRun: dryRun}
	referencedBases := make(map[string]bool)

	for _, unit := range units {
		var reclaimed int64
		pinned := referencedBases[unit.WorktreeID]
		if !dryRun && !unit.Exists && !pinned {
			current, bytesRemoved, err := m.pruneCandidate(ctx, unit.WorktreeID)
			if err != nil {
				return rep, err
			}
			unit, reclaimed = current, bytesRemoved
		}
		if unit.Exists || pinned {
			if unit.Exists {
				rep.ActiveUnitsKept++
			}
			for _, b := range unit.Branches {
				if b.BaseSnapshotID != "" {
					source, _, _ := strings.Cut(b.BaseSnapshotID, ":")
					referencedBases[source] = true
				}
			}
			continue
		}
		unitDir := m.UnitDir(unit.WorktreeID)
		if dryRun {
			reclaimed, err = MeasureDirBytes(unitDir)
			if err != nil {
				return rep, err
			}
		} else {
			rep.RemovedUnits++
		}
		rep.ReclaimedBytes += reclaimed
		rep.Items = append(rep.Items, PruneItem{
			Kind: "branch_unit", ID: unit.WorktreeID, WorktreeRoot: unit.WorktreeRoot,
			Path: unitDir, ReclaimedB: reclaimed, Removed: !dryRun,
		})
	}

	if m.BasePool != nil {
		baseItems, err := m.BasePool.PruneUnreferencedCtx(ctx, referencedBases, dryRun)
		if err != nil {
			return rep, err
		}
		for _, bi := range baseItems {
			rep.Items = append(rep.Items, bi)
			if bi.Removed {
				rep.RemovedBases++
				rep.ReclaimedBytes += bi.ReclaimedB
			} else if dryRun {
				rep.ReclaimedBytes += bi.ReclaimedB
			}
		}
	}
	return rep, nil
}

// A checkout can reappear while an earlier unit is being reclaimed.
func (m *Manager) pruneCandidate(ctx context.Context, id string) (UnitRecord, int64, error) {
	lk, err := m.lockUnit(ctx, id)
	if err != nil {
		return UnitRecord{}, 0, err
	}
	defer lk.Release()
	u, err := m.inspectUnit(id)
	if err != nil || u.Exists {
		return u, 0, err
	}
	reclaimed, err := m.destroyLocked(ctx, u, nil, "")
	return u, reclaimed, err
}

// SuspendIdle inspects all running dedicated child engines across all worktrees
// and suspends any whose idle duration exceeds their resource budget (or
// globalFallback when non-zero). CoW data and config deltas stay preserved.
func (m *Manager) SuspendIdle(ctx context.Context, now time.Time, globalFallback time.Duration) (SuspendIdleReport, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	units, err := m.ListAllUnits()
	if err != nil {
		return SuspendIdleReport{}, err
	}
	var rep SuspendIdleReport
	for _, unit := range units {
		if !unitHasIdleCandidate(unit, now, globalFallback) {
			continue
		}
		items, err := m.suspendIdleUnit(ctx, unit.WorktreeID, now, globalFallback)
		if err != nil {
			return rep, err
		}
		rep.Items = append(rep.Items, items...)
	}
	return rep, nil
}

func unitHasIdleCandidate(unit UnitRecord, now time.Time, globalFallback time.Duration) bool {
	for _, rec := range unit.Branches {
		if rec.State != StateRunning || rec.PID <= 0 {
			continue
		}
		limit := globalFallback
		if rec.IdleSuspend != "" {
			if d, err := time.ParseDuration(rec.IdleSuspend); err == nil && d > 0 {
				limit = d
			}
		}
		if limit <= 0 {
			continue
		}
		refTime := rec.LastActiveAt
		if refTime.IsZero() {
			refTime = rec.UpdatedAt
		}
		if now.Sub(refTime) >= limit {
			return true
		}
	}
	return false
}

// suspendIdleUnit acquires the unit's exclusive lock and re-reads unit.json
// before deciding to suspend, preventing concurrent Fork/Checkpoint updates
// from being clobbered by a stale snapshot.
func (m *Manager) suspendIdleUnit(ctx context.Context, worktreeID string, now time.Time, globalFallback time.Duration) ([]SuspendIdleItem, error) {
	lk, err := m.lockUnit(ctx, worktreeID)
	if err != nil {
		return nil, err
	}
	defer lk.Release()

	unit, err := m.loadCheckoutUnit(worktreeID)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var items []SuspendIdleItem
	changed := false
	for name, rec := range unit.Branches {
		if rec.State != StateRunning || rec.PID <= 0 || !IsProcessAlive(rec.PID) {
			continue
		}
		limit := globalFallback
		if rec.IdleSuspend != "" {
			if d, err := time.ParseDuration(rec.IdleSuspend); err == nil && d > 0 {
				limit = d
			}
		}
		if limit <= 0 {
			continue
		}
		refTime := rec.LastActiveAt
		if refTime.IsZero() {
			refTime = rec.UpdatedAt
		}
		idleFor := now.Sub(refTime)
		if idleFor < limit {
			continue
		}
		item := SuspendIdleItem{
			WorktreeID: unit.WorktreeID,
			Resource:   name,
			IdleFor:    idleFor.Round(time.Second).String(),
		}
		res, _ := resourceFromConfig(nil, name, rec)
		updated, err := m.suspendBranch(ctx, res, "", rec)
		if err != nil {
			item.Error = err.Error()
		} else {
			unit.Branches[name] = updated
			item.Suspended = true
			changed = true
		}
		items = append(items, item)
	}
	if changed {
		recomputeUnitTotals(&unit)
		if err := m.saveUnit(unit); err != nil {
			return items, err
		}
	}
	return items, nil
}

// ListAllUnits lists every recorded Worktree State Unit on disk, refreshing
// `Exists` against the real filesystem at read time.
func (m *Manager) ListAllUnits() ([]UnitRecord, error) {
	if _, err := os.Lstat(m.BranchesRoot); errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	return m.readUnits()
}

func (m *Manager) readUnits() ([]UnitRecord, error) {
	entries, err := os.ReadDir(m.BranchesRoot)
	if err != nil {
		return nil, err
	}
	var out []UnitRecord
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), "wt_") {
			continue
		}
		u, err := m.inspectUnit(entry.Name())
		if err != nil {
			return nil, fmt.Errorf("inspect state unit %s before continuing: %w", entry.Name(), err)
		}
		recomputeUnitTotals(&u)
		out = append(out, u)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].WorktreeID < out[j].WorktreeID })
	return out, nil
}

// UnitBindings extracts the map[resourceName]map[field]value ready to feed into
// groups.Values.State for `${state.<name>.<field>}` expansion.
func UnitBindings(u UnitRecord) map[string]map[string]string {
	if len(u.Branches) == 0 {
		return nil
	}
	out := make(map[string]map[string]string, len(u.Branches))
	for name, b := range u.Branches {
		if len(b.Bindings) == 0 {
			continue
		}
		out[name] = cloneStringMap(b.Bindings)
	}
	return out
}

func (m *Manager) loadUnit(worktreeID string) (UnitRecord, error) {
	unit, pending, err := m.readUnitFile(worktreeID)
	if err == nil && pending != nil {
		return UnitRecord{}, fmt.Errorf("unfinished rewind for %s; run oberth state rewind to recover before continuing", worktreeID)
	}
	return unit, err
}

// The recovery intent is internal to unit.json. It is never a second source
// of process or branch records and does not change the CLI JSON contract.
type unitFile struct {
	UnitRecord
	Pending *rewindIntent `json:"pending_rewind,omitempty"`
}

func (m *Manager) readUnitFile(worktreeID string) (UnitRecord, *rewindIntent, error) {
	data, err := os.ReadFile(filepath.Join(m.UnitDir(worktreeID), unitMetaFile))
	if err != nil {
		return UnitRecord{}, nil, err
	}
	var file unitFile
	if err := json.Unmarshal(data, &file); err != nil {
		return UnitRecord{}, nil, err
	}
	if file.Branches == nil {
		return UnitRecord{}, nil, fmt.Errorf("missing branches in unit %s", worktreeID)
	}
	return file.UnitRecord, file.Pending, nil
}

func (m *Manager) saveUnit(unit UnitRecord) error {
	unit.UpdatedAt = time.Now().UTC()
	dir := m.UnitDir(unit.WorktreeID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	return writeMetadata(dir, unitMetaFile, unit)
}

// Publish only complete JSON to readers that scan without holding a unit lock.
func writeMetadata(dir, name string, value any) error {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, name+".tmp-*")
	if err != nil {
		return err
	}
	tmpPath := f.Name()
	if _, err := f.Write(append(data, '\n')); err != nil {
		_ = f.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, filepath.Join(dir, name)); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
}

func (m *Manager) resolveSiblingSource(from string) (UnitRecord, string, error) {
	ref := strings.TrimSpace(from)
	wtPart := ref
	cpPart := ""
	if idx := strings.LastIndexByte(ref, ':'); idx > 0 && !filepath.IsAbs(ref) {
		wtPart = ref[:idx]
		cpPart = ref[idx+1:]
	} else if strings.HasPrefix(ref, "wt_") {
		if a, b, ok := strings.Cut(ref, ":"); ok {
			wtPart = a
			cpPart = b
		}
	}
	wtID := wtPart
	if !strings.HasPrefix(wtID, "wt_") {
		wtID, _ = groups.WorktreeIdentityFor(wtPart)
	}
	unit, err := m.loadCheckoutUnit(wtID)
	if err != nil {
		return UnitRecord{}, "", fmt.Errorf("sibling state source %q (id %s) not found: %w", from, wtID, err)
	}
	return unit, cpPart, nil
}

func worktreeIdentity(worktreeRoot, manifestDir string) (id, canonicalRoot string) {
	target := strings.TrimSpace(worktreeRoot)
	if target == "" {
		target = strings.TrimSpace(manifestDir)
	}
	return groups.WorktreeIdentityFor(target)
}

// resolveUnitID accepts either an explicit `wt_...` worktree identity or a
// checkout filesystem path (falling back to manifestDir).
func resolveUnitID(worktreeIDOrRoot, manifestDir string) (id, canonicalRoot string) {
	raw := strings.TrimSpace(worktreeIDOrRoot)
	if strings.HasPrefix(raw, "wt_") {
		return raw, ""
	}
	if raw == "" && strings.TrimSpace(manifestDir) == "" {
		return "", ""
	}
	return worktreeIdentity(raw, manifestDir)
}

func selectResources(all []groups.StateResource, only []string) ([]groups.StateResource, error) {
	if len(only) == 0 {
		return all, nil
	}
	byName := make(map[string]groups.StateResource, len(all))
	for _, r := range all {
		byName[r.Name] = r
	}
	var out []groups.StateResource
	seen := make(map[string]bool)
	for _, raw := range only {
		name := strings.TrimSpace(raw)
		if name == "" || seen[name] {
			continue
		}
		res, ok := byName[name]
		if !ok {
			return nil, fmt.Errorf("state resource %q is not declared in oberth.yaml", name)
		}
		seen[name] = true
		out = append(out, res)
	}
	return out, nil
}

func resourceFromConfig(cfg *groups.Config, name string, rec BranchRecord) (groups.StateResource, bool) {
	if cfg != nil {
		if res, ok := cfg.StateNamed(name); ok {
			return res, true
		}
	}
	return groups.StateResource{
		Name:        name,
		Driver:      rec.Driver,
		Mode:        string(rec.Mode),
		Compute:     string(rec.Compute),
		ConfigDelta: cloneStringMap(rec.ConfigDelta),
	}, true
}

func recomputeUnitTotals(u *UnitRecord) {
	var total int64
	for _, b := range u.Branches {
		total += b.DeltaBytes
	}
	u.TotalDelta = total
}

func budgetMax(b *groups.StateBudget) int64 {
	if b == nil {
		return 0
	}
	return b.MaxDeltaBytes
}

func findCheckpoint(rec BranchRecord, name string) (CheckpointRecord, bool) {
	for _, cp := range rec.Checkpoints {
		if cp.Name == name {
			return cp, true
		}
	}
	return CheckpointRecord{}, false
}

func upsertCheckpoint(list []CheckpointRecord, item CheckpointRecord) []CheckpointRecord {
	for i := range list {
		if list[i].Name == item.Name {
			list[i] = item
			return list
		}
	}
	return append(list, item)
}

func sanitizeCheckpointLabel(label string) string {
	s := strings.TrimSpace(label)
	if s == "" {
		return "cp-" + time.Now().UTC().Format("20060102-150405")
	}
	var b strings.Builder
	for _, r := range s {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	out := strings.Trim(b.String(), "-.")
	if out == "" || out == "base" {
		return "cp-" + time.Now().UTC().Format("20060102-150405")
	}
	return out
}
