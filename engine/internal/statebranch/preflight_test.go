package statebranch

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sheathedsharp/option-berth/engine/internal/groups"
)

func TestSharedComputeRejectsNamedCheckpointsBeforeAnyMutation(t *testing.T) {
	for _, driver := range []string{"postgres", "redis"} {
		t.Run(driver, func(t *testing.T) {
			cfg := &groups.Config{Dir: t.TempDir(), State: []groups.StateResource{
				{Name: "files", Driver: "fs", Mode: groups.StateModeEphemeral},
				{Name: "db", Driver: driver, Mode: groups.StateModeBranch, Compute: groups.StateComputeShared,
					Source:  groups.StateSource{URL: driver + "://127.0.0.1:1/app"},
					Options: map[string]string{"skip_process_start": "true"}},
			}}
			mgr := NewManager(t.TempDir(), t.TempDir(), nil)
			ctx := t.Context()
			unit, err := mgr.ForkUnit(ctx, cfg.Dir, cfg, ForkOptions{})
			if err != nil {
				t.Fatal(err)
			}
			files := unit.Branches["files"]
			db := unit.Branches["db"]
			// Keep even a regressed test offline. Simulate a checkpoint produced
			// by an older version that did not snapshot the logical database.
			db.Bindings["url"] = ""
			db.Checkpoints = []CheckpointRecord{{Name: "v1"}}
			unit.Branches["db"] = db
			previous := filepath.Join(files.BranchDir, "checkpoints", "v1")
			if err := os.MkdirAll(previous, 0700); err != nil {
				t.Fatal(err)
			}
			files.Checkpoints = []CheckpointRecord{{Name: "v1", Path: previous}}
			unit.Branches["files"] = files
			if err := mgr.saveUnit(unit); err != nil {
				t.Fatal(err)
			}
			sentinel := filepath.Join(files.DataDir, "live")
			if err := os.WriteFile(sentinel, []byte("current"), 0600); err != nil {
				t.Fatal(err)
			}
			for _, target := range []string{"v1", ""} {
				_, err := mgr.RewindUnit(ctx, cfg.Dir, cfg, target)
				if err == nil || !strings.Contains(err.Error(), "compute=shared") {
					t.Errorf("target %q: %v", target, err)
				}
				if raw, err := os.ReadFile(sentinel); err != nil || string(raw) != "current" {
					t.Fatalf("earlier resource changed: %v", err)
				}
			}
			if _, _, err := mgr.CheckpointUnit(ctx, cfg.Dir, cfg, "new"); err == nil || !strings.Contains(err.Error(), "compute=shared") {
				t.Fatalf("checkpoint: %v", err)
			}
			if _, err := os.Stat(filepath.Join(files.BranchDir, "checkpoints", "new")); !os.IsNotExist(err) {
				t.Fatalf("earlier resource checkpoint written: %v", err)
			}
			if _, err := mgr.RewindUnit(ctx, cfg.Dir, cfg, "base"); err == nil || !strings.Contains(err.Error(), "cannot undo") {
				t.Fatalf("mixed reset must fail before mutation: %v", err)
			}
			if raw, err := os.ReadFile(sentinel); err != nil || string(raw) != "current" {
				t.Fatalf("mixed base reset changed earlier resource: %v", err)
			}
			cfg.State = cfg.State[1:]
			if _, err := mgr.RewindUnit(ctx, cfg.Dir, cfg, "base"); err != nil {
				t.Fatalf("explicit base: %v", err)
			}
		})
	}
}

func TestRewindChecksAllTargetsBeforeChangingFirstBranch(t *testing.T) {
	cfg := &groups.Config{Dir: t.TempDir(), State: []groups.StateResource{
		{Name: "a", Driver: "fs", Mode: groups.StateModeEphemeral},
		{Name: "b", Driver: "fs", Mode: groups.StateModeEphemeral},
	}}
	mgr := NewManager(t.TempDir(), t.TempDir(), nil)
	ctx := t.Context()
	if _, err := mgr.ForkUnit(ctx, cfg.Dir, cfg, ForkOptions{}); err != nil {
		t.Fatal(err)
	}
	unit, _, err := mgr.CheckpointUnit(ctx, cfg.Dir, cfg, "v1")
	if err != nil {
		t.Fatal(err)
	}
	sentinel := filepath.Join(unit.Branches["a"].DataDir, "live")
	if err := os.WriteFile(sentinel, []byte("current"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(unit.Branches["b"].Checkpoints[0].Path); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.RewindUnit(ctx, cfg.Dir, cfg, "v1"); err == nil {
		t.Fatal("accepted missing target")
	}
	if raw, err := os.ReadFile(sentinel); err != nil || string(raw) != "current" {
		t.Fatalf("earlier resource changed: %v", err)
	}
}
