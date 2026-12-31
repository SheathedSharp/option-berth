package runtimesvc

import (
	"context"
	"time"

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
		if s.opts.StateBranchIdleSuspend > 0 {
			rep, err := mgr.SuspendIdle(ctx, time.Now().UTC(), s.opts.StateBranchIdleSuspend)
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
