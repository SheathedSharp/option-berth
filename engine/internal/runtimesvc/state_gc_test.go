package runtimesvc

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/sheathedsharp/option-berth/engine/internal/groups"
	"github.com/sheathedsharp/option-berth/engine/internal/state"
	"github.com/sheathedsharp/option-berth/engine/internal/statebranch"
)

func TestStateBranchGCWatcherReclaimsGoneWorktree(t *testing.T) {
	tmp := t.TempDir()
	wt := filepath.Join(tmp, "gone-wt")
	master := filepath.Join(tmp, "master-data")
	if err := os.MkdirAll(wt, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(master, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(master, "seed.txt"), []byte("seed"), 0o600); err != nil {
		t.Fatal(err)
	}

	mgr := statebranch.NewManager(filepath.Join(tmp, "branches"), filepath.Join(tmp, "bases"), nil)
	cfg := &groups.Config{
		Name: "demo",
		Dir:  wt,
		State: []groups.StateResource{
			{
				Name:   "data",
				Driver: "fs",
				Mode:   groups.StateModeBranch,
				Source: groups.StateSource{DataDir: master},
			},
		},
	}
	unit, err := mgr.ForkUnit(context.Background(), wt, cfg, statebranch.ForkOptions{})
	if err != nil {
		t.Fatalf("ForkUnit failed: %v", err)
	}
	// Delete the worktree directory so it becomes gone (`exists: false`).
	if err := os.RemoveAll(wt); err != nil {
		t.Fatal(err)
	}

	// Verify the watcher honours disabled-by-default and does not panic on immediate cancel.
	srv := New(Options{
		StateBranchGCEnabled: false,
		StateBranchAutoPrune: true,
		StateBranchManager:   mgr,
	})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	srv.watchStateBranches(ctx)
	if _, err := os.Stat(mgr.UnitDir(unit.WorktreeID)); err != nil {
		t.Fatalf("disabled GC watcher unexpectedly removed unit: %v", err)
	}

	// Direct prune via the same manager reclaims the gone unit cleanly.
	rep, err := mgr.PruneGone(context.Background(), false)
	if err != nil || rep.RemovedUnits != 1 {
		t.Fatalf("PruneGone = %+v err=%v", rep, err)
	}
	if _, err := os.Stat(filepath.Join(master, "seed.txt")); err != nil {
		t.Fatalf("master data was touched: %v", err)
	}
	// Verify GC enabled + context cancel terminates cleanly.
	srv2 := New(Options{
		StateBranchGCEnabled:  true,
		StateBranchAutoPrune:  true,
		StateBranchGCInterval: 30 * time.Second,
		StateBranchManager:    mgr,
	})
	ctx2, cancel2 := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		srv2.watchStateBranches(ctx2)
	}()
	cancel2()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("watchStateBranches did not exit promptly on context cancel")
	}
}

func TestActiveStateConsumer(t *testing.T) {
	snap := state.Snapshot{Groups: []state.Group{{Identity: "wt_one", Services: []state.Service{
		{Name: "api", Running: true, DependsOn: []string{"worker"}},
		{Name: "worker", StateRefs: []string{"db"}},
	}}}}
	for _, tc := range []struct {
		id, name string
		want     bool
	}{{"wt_one", "db", true}, {"wt_one", "cache", false}, {"wt_two", "db", false}} {
		if busy, err := activeStateConsumer(snap, tc.id, tc.name); err != nil || busy != tc.want {
			t.Fatalf("%+v: busy=%v err=%v", tc, busy, err)
		}
	}
	for _, obs := range []*state.Observation{{State: state.ObservationBlind}, {State: state.ObservationPartial}, {State: state.ObservationObservable, Source: "fallback"}} {
		snap.Observation = obs
		if _, err := activeStateConsumer(snap, "wt_two", "db"); err == nil {
			t.Fatalf("accepted incomplete observation %+v", obs)
		}
	}
}
