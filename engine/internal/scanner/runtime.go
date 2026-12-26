package scanner

import (
	"context"
	"github.com/sheathedsharp/option-berth/engine/internal/runtimecore"
	"github.com/sheathedsharp/option-berth/engine/internal/servicefacts"
	"github.com/sheathedsharp/option-berth/engine/internal/state"
	"time"
)

// RuntimeChanged is a bounded wakeup, not another registry or OS observation.
// A run lifecycle transition invalidates cached listener freshness for upcoming
// reads/readiness checks without clearing lastScanAt, so the independent
// runtime projection still knows whether the last OS listener table is fresh.
func (l *Loop) RuntimeChanged() {
	l.mu.Lock()
	l.refreshRequested++
	l.mu.Unlock()
	nudge(l.runtimeWake)
	l.Wake()
}
func (l *Loop) runRuntime(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-l.runtimeWake:
			if _, _, err := l.RefreshRuntimeContext(ctx); err != nil && ctx.Err() == nil {
				l.opts.Logger.Warn("refreshing runtime facts", "error", err)
			}
		}
	}
}
func (l *Loop) projectRuntime(ctx context.Context, snap state.Snapshot, fresh bool) (state.Snapshot, bool, error) {

	if err := ctx.Err(); err != nil {
		return snap, false, err
	}
	// Options.Runs is immutable after New. Obtaining the provider must not
	// take the attribution mutex, whose filesystem/store work can be slow.
	reg := l.registry()
	provider, ok := reg.(servicefacts.Provider)
	if !ok {
		return snap, false, nil
	}
	return runtimecore.Project(snap, provider.ServiceFacts(), fresh), true, nil
}

// RefreshRuntimeContext publishes registered run progress without entering the
// OS/health ordering gate. Listener age remains independent and explicit.
func (l *Loop) RefreshRuntimeContext(ctx context.Context) (state.Snapshot, bool, error) {
	snap, have, _, err := l.refreshRuntime(ctx)
	return snap, have, err
}
func (l *Loop) refreshRuntime(ctx context.Context) (state.Snapshot, bool, bool, error) {
	if err := l.commitMu.LockContext(ctx); err != nil {
		return state.Snapshot{}, false, false, err
	}
	defer l.commitMu.Unlock()
	l.mu.Lock()
	previous, have, at := l.snap, l.haveSnap, l.lastScanAt
	l.mu.Unlock()
	if !have {
		return previous, false, false, nil
	}
	age := l.now().Sub(at)
	fresh := age >= 0 && age < CacheTTL
	next, provided, err := l.projectRuntime(ctx, previous, true)
	if err != nil || !provided {
		return previous, false, false, err
	}
	if err = ctx.Err(); err != nil {
		return previous, false, false, err
	}
	// Cache expiration alone is not a runtime event. An ordinary read will
	// acquire the RPC scan gate and refresh the listener table instead of
	// manufacturing an observation_incomplete snapshot while another scan runs.
	if !snapshotChanged(previous, next, true) {
		return previous, true, false, nil
	}
	if !fresh {
		next, _, err = l.projectRuntime(ctx, previous, false)
		if err != nil {
			return previous, false, false, err
		}
	}
	if err = ctx.Err(); err != nil {
		return previous, false, false, err
	}
	if !snapshotChanged(previous, next, true) {
		return previous, true, false, nil
	}
	needsFullScan := !fresh || l.opts.BackgroundWatch != nil
	l.mu.Lock()
	l.seq++
	next.Seq = l.seq
	next.At = l.now().Format(time.RFC3339)
	l.snap = next
	if needsFullScan {
		l.fullScanNeeded = true
	}
	l.mu.Unlock()
	// Runtime changes are derived by the shared group delta. A stale/unknown
	// listener table must never manufacture port_down history.
	l.publish(previous, next, nil)
	if needsFullScan {
		l.Wake()
	}
	return next, true, true, nil
}
