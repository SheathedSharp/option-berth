package runtimesvc

import (
	"context"
	"errors"
	"time"

	"github.com/sheathedsharp/option-berth/engine/internal/groups"
	"github.com/sheathedsharp/option-berth/engine/internal/runtimecore"
	"github.com/sheathedsharp/option-berth/engine/internal/state"
	"github.com/sheathedsharp/option-berth/engine/internal/statebranch"
)

const (
	defaultStateGCInterval = 5 * time.Minute
	minStateGCInterval     = 30 * time.Second
)

// watchStateBranches runs inside Runtime Service as a managed background loop
// to govern worktree state branches on this host:
//   - When StateBranchAutoPrune is enabled, reclaims orphaned branches under
//     BERTH_HOME/branches/ whose git worktree directory no longer exists on
//     disk (`exists: false`) and unreferenced golden base snapshots.
//   - When StateBranchIdleSuspend > 0 (or per-resource idle_suspend budgets are
//     recorded), suspends idle dedicated child middleware engines while keeping
//     their CoW data and config deltas intact.
//
// Disabled by default in zero-value Options so offline unit tests stay clean.
func (s *Server) watchStateBranches(ctx context.Context) {
	if !s.opts.StateBranchGCEnabled {
		return
	}
	interval := s.opts.StateBranchGCInterval
	if interval <= 0 {
		interval = defaultStateGCInterval
	}
	if interval < minStateGCInterval {
		interval = minStateGCInterval
	}
	mgr := s.opts.StateBranchManager
	if mgr == nil {
		mgr = statebranch.DefaultManager()
	}

	runPass := func() {
		if s.opts.StateBranchAutoPrune {
			rep, err := mgr.PruneGone(ctx, false)
			if err != nil {
				s.logger.Debug("state branch prune pass failed", "error", err)
			} else if rep.RemovedUnits > 0 || rep.RemovedBases > 0 {
				s.logger.Info("reclaimed orphaned worktree state branches",
					"units", rep.RemovedUnits, "bases", rep.RemovedBases, "bytes", rep.ReclaimedBytes)
			}
		}
		s.suspendIdleBranches(ctx, mgr)
	}

	// Short initial delay so startup stays snappy; cancelled cleanly on shutdown.
	initial := 10 * time.Second
	if interval < initial {
		initial = interval
	}
	timer := time.NewTimer(initial)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return
	case <-timer.C:
		runPass()
	}

	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			runPass()
		}
	}
}

func (s *Server) suspendIdleBranches(ctx context.Context, mgr *statebranch.Manager) {
	rep, err := mgr.SuspendIdle(ctx, time.Now().UTC(), s.opts.StateBranchIdleSuspend, s.stateConsumerActive)
	if err != nil {
		s.logger.Debug("state branch idle suspend failed", "error", err)
	}
	suspended := 0
	for _, item := range rep.Items {
		if item.Error != "" {
			s.logger.Warn("idle state branch suspend refused", "worktree", item.WorktreeID, "resource", item.Resource, "error", item.Error)
		} else if item.Suspended {
			suspended++
		}
	}
	if suspended > 0 {
		s.logger.Info("suspended idle state branch engines", "count", suspended)
	}
}

func (s *Server) stateConsumerActive(ctx context.Context, id, name string) (bool, error) {
	// Readiness scans propagate errors instead of serving the last good sample.
	snap, err := s.loop.SnapshotForReadinessContext(ctx)
	if err != nil {
		return false, err
	}
	return activeStateConsumer(snap, id, name)
}

func activeStateConsumer(snap state.Snapshot, id, name string) (bool, error) {
	if o := snap.Observation; o != nil && (o.State != state.ObservationObservable || o.Narrow()) {
		return false, errors.New("incomplete runtime observation")
	}
	for _, group := range snap.Groups {
		identity := group.Identity
		if identity == "" && group.RootDir != nil {
			identity, _ = groups.WorktreeIdentityFor(*group.RootDir)
		}
		if identity != "" && identity != id {
			continue
		}
		world := runtimecore.ReduceWorld(runtimecore.WorldInput{Group: group, Ports: snap.Ports})
		if runtimecore.StateBranchHasActiveDependent(name, group, world.Services) {
			if identity == "" {
				return false, errors.New("cannot identify worktree of active state consumer")
			}
			return true, nil
		}
	}
	return false, nil
}
