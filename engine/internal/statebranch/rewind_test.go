package statebranch

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sheathedsharp/option-berth/engine/internal/groups"
)

func rewindFixture(t *testing.T) (*Manager, *groups.Config, UnitRecord) {
	t.Helper()
	cfg := &groups.Config{Dir: t.TempDir()}
	for _, name := range []string{"first", "second"} {
		cfg.State = append(cfg.State, groups.StateResource{Name: name, Driver: "fs", Mode: groups.StateModeEphemeral, ConfigDelta: map[string]string{"config": "checkpoint"}})
	}
	mgr := NewManager(t.TempDir(), t.TempDir(), nil)
	if _, err := mgr.ForkUnit(t.Context(), cfg.Dir, cfg, ForkOptions{}); err != nil {
		t.Fatal(err)
	}
	unit, _, err := mgr.CheckpointUnit(t.Context(), cfg.Dir, cfg, "v1")
	if err != nil {
		t.Fatal(err)
	}
	for _, rec := range unit.Branches {
		for _, path := range []string{filepath.Join(rec.DataDir, "live"), rec.ConfigPath} {
			if err := os.WriteFile(path, []byte("current"), 0600); err != nil {
				t.Fatal(err)
			}
		}
	}
	return mgr, cfg, unit
}

func assertOldUnit(t *testing.T, mgr *Manager, unit UnitRecord) {
	t.Helper()
	if _, err := mgr.inspectUnit(unit.WorktreeID); err != nil {
		t.Fatal(err)
	}
	for _, rec := range unit.Branches {
		for _, path := range []string{filepath.Join(rec.DataDir, "live"), rec.ConfigPath} {
			if raw, err := os.ReadFile(path); err != nil || string(raw) != "current" {
				t.Fatalf("%s=%q err=%v", path, raw, err)
			}
		}
	}
}

func TestRewindPreparationFailurePreservesEveryBranch(t *testing.T) {
	mgr, cfg, unit := rewindFixture(t)
	// Missing source after preflight simulates a failed second clone.
	var steps []rewindStep
	for _, res := range cfg.State {
		rec := unit.Branches[res.Name]
		path := rec.Checkpoints[0].Path
		if res.Name == "second" {
			path = filepath.Join(path, "missing")
		}
		steps = append(steps, rewindStep{provider: NewFSDriver(), request: RewindRequest{Resource: res, Record: rec, TargetPath: path}})
	}
	if _, err := mgr.runRewind(t.Context(), unit, steps); err == nil || !strings.Contains(err.Error(), "second") {
		t.Fatalf("prepare: %v", err)
	}
	assertOldUnit(t, mgr, unit)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := mgr.runRewind(ctx, unit, steps); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel: %v", err)
	}
	assertOldUnit(t, mgr, unit)
}

func TestRewindRecoversInterruptedSwapBeforeAcceptingAnotherRequest(t *testing.T) {
	mgr, cfg, unit := rewindFixture(t)
	dir, err := os.MkdirTemp(mgr.UnitDir(unit.WorktreeID), ".rewind-")
	if err != nil {
		t.Fatal(err)
	}
	if err := WriteOwnerMarker(dir, OwnerMarker{WorktreeID: unit.WorktreeID, Worktree: unit.WorktreeRoot, Driver: "rewind"}); err != nil {
		t.Fatal(err)
	}
	pending := &rewindIntent{Directory: filepath.Base(dir), Phase: "switching", Resources: []string{"first", "second"}}
	tx := rewindTxn{manager: mgr, unit: unit, intent: pending}
	for _, res := range cfg.State {
		rec := unit.Branches[res.Name]
		d := filepath.Join(dir, res.Name)
		if err := os.Mkdir(d, 0700); err != nil {
			t.Fatal(err)
		}
		paths, err := rewindPaths(rec, d)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := prepareRewind(t.Context(), RewindRequest{Resource: res, Record: rec, TargetPath: rec.Checkpoints[0].Path}, paths); err != nil {
			t.Fatal(err)
		}
		if res.Name == "first" {
			for _, p := range paths {
				if err := p.install(); err != nil {
					t.Fatal(err)
				}
			}
		} else if err := os.Rename(paths[0].live, paths[0].old); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.save(); err != nil {
		t.Fatal(err)
	}
	// Simulate a fresh caller after the original process disappeared.
	fresh := NewManager(mgr.BranchesRoot, mgr.BasesRoot, nil)
	if _, err := fresh.DestroyUnit(t.Context(), cfg.Dir, cfg); err == nil {
		t.Fatal("destroy discarded recovery data")
	}
	if _, err := fresh.PruneGone(t.Context(), false); err == nil {
		t.Fatal("prune accepted partial unit")
	}
	if _, err := fresh.RewindUnit(t.Context(), cfg.Dir, cfg, "base"); err == nil || !strings.Contains(err.Error(), "no new rewind attempted") {
		t.Fatalf("recovery: %v", err)
	}
	assertOldUnit(t, fresh, unit)
	if _, err := fresh.RewindUnit(t.Context(), cfg.Dir, cfg, "v1"); err != nil {
		t.Fatal(err)
	}
	for _, rec := range unit.Branches {
		if _, err := os.Stat(filepath.Join(rec.DataDir, "live")); !os.IsNotExist(err) {
			t.Fatalf("retry failed: %v", err)
		}
	}
}

func TestCommittedRewindOnlyCleansOwnedBackups(t *testing.T) {
	mgr, cfg, unit := rewindFixture(t)
	dir, err := os.MkdirTemp(mgr.UnitDir(unit.WorktreeID), ".rewind-")
	if err != nil {
		t.Fatal(err)
	}
	pending := &rewindIntent{Directory: filepath.Base(dir), Phase: "committed", Resources: []string{"first", "second"}}
	tx := rewindTxn{manager: mgr, unit: unit, intent: pending}
	if err := tx.save(); err != nil {
		t.Fatal(err)
	}
	marker := OwnerMarker{WorktreeID: unit.WorktreeID, Worktree: unit.WorktreeRoot, Driver: "fs"}
	if err := WriteOwnerMarker(dir, marker); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.RewindUnit(t.Context(), cfg.Dir, cfg, "base"); err == nil || !strings.Contains(err.Error(), "ownership mismatch") {
		t.Fatalf("accepted foreign backup: %v", err)
	}
	if _, err := os.Stat(dir); err != nil {
		t.Fatal(err)
	}
	marker.Driver = "rewind"
	if err := WriteOwnerMarker(dir, marker); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.RewindUnit(t.Context(), cfg.Dir, cfg, "base"); err == nil || !strings.Contains(err.Error(), "committed") {
		t.Fatalf("cleanup: %v", err)
	}
	assertOldUnit(t, mgr, unit)
}

func TestRewindRejectsAmbiguousCopies(t *testing.T) {
	root := t.TempDir()
	path := rewindPath{filepath.Join(root, "live"), filepath.Join(root, "next"), filepath.Join(root, "old")}
	for i, p := range []string{path.live, path.next, path.old} {
		if err := os.Mkdir(p, 0700); err != nil {
			t.Fatal(err)
		}
		if err := path.checkCopies(true); (err == nil) != (i == 1) {
			t.Fatalf("%d copies: %v", i+1, err)
		}
	}
}
