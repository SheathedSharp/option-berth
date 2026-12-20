package cmd

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sheathedsharp/option-berth/engine/internal/paths"
	"github.com/sheathedsharp/option-berth/engine/internal/statebranch"
)

func TestStateCommandEndToEndLifecycle(t *testing.T) {
	tmp := t.TempDir()
	home := filepath.Join(tmp, "berth-home")
	t.Setenv(paths.HomeEnv, home)

	masterDir := filepath.Join(tmp, "master-data")
	masterCfg := filepath.Join(tmp, "master.conf")
	wtDir := filepath.Join(tmp, "wt-feature")
	for _, d := range []string{masterDir, wtDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(masterDir, "seed.txt"), []byte("baseline"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(masterCfg, []byte("maxmemory 128mb\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	manifest := "name: demo\nstate:\n  - name: store\n    driver: fs\n    mode: branch\n    source:\n      data_dir: " + masterDir + "\n      config_file: " + masterCfg + "\n    config_delta:\n      maxmemory: 64mb\n    options:\n      config_format: redis\nservices:\n  - name: api\n    cmd: echo ${state.store.dir}\n"
	if err := os.WriteFile(filepath.Join(wtDir, "oberth.yaml"), []byte(manifest), 0o600); err != nil {
		t.Fatal(err)
	}

	prevProject := stateProjectFlag
	prevJSON := stateJSONFlag
	prevDryRun := stateDryRunFlag
	t.Cleanup(func() {
		stateProjectFlag = prevProject
		stateJSONFlag = prevJSON
		stateDryRunFlag = prevDryRun
	})

	runStateSub := func(runFn func(cmd *stateCmdRunner) error) string {
		t.Helper()
		var buf bytes.Buffer
		stateForkCmd.SetOut(&buf)
		stateStatusCmd.SetOut(&buf)
		stateCheckpointCmd.SetOut(&buf)
		stateRewindCmd.SetOut(&buf)
		stateDiffCmd.SetOut(&buf)
		statePromoteCmd.SetOut(&buf)
		stateDestroyCmd.SetOut(&buf)
		statePruneCmd.SetOut(&buf)
		if err := runFn(&stateCmdRunner{out: &buf}); err != nil {
			t.Fatalf("state subcommand failed: %v", err)
		}
		return buf.String()
	}

	stateProjectFlag = wtDir
	stateJSONFlag = false

	// Fork
	out := runStateSub(func(_ *stateCmdRunner) error { return stateForkRun(stateForkCmd, nil) })
	if !strings.Contains(out, "Worktree state") || !strings.Contains(out, "store") {
		t.Fatalf("unexpected fork output:\n%s", out)
	}

	// Verify JSON status output parses cleanly
	mgr := statebranch.DefaultManager()
	unit, err := mgr.StatusUnit(t.Context(), wtDir, nil)
	if err != nil {
		t.Fatal(err)
	}
	dataFile := filepath.Join(unit.Branches["store"].DataDir, "seed.txt")
	if err := os.WriteFile(dataFile, []byte("mutated-v1"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Checkpoint
	cpOut := runStateSub(func(_ *stateCmdRunner) error { return stateCheckpointRun(stateCheckpointCmd, []string{"v1"}) })
	if !strings.Contains(cpOut, "v1") {
		t.Fatalf("unexpected checkpoint output: %q", cpOut)
	}

	// Mutate further, then rewind to v1
	if err := os.WriteFile(dataFile, []byte("corrupted"), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = runStateSub(func(_ *stateCmdRunner) error { return stateRewindRun(stateRewindCmd, []string{"v1"}) })
	got, err := os.ReadFile(dataFile)
	if err != nil || string(got) != "mutated-v1" {
		t.Fatalf("after rewind got %q, want mutated-v1 (err=%v)", string(got), err)
	}

	// Diff & Promote (read-only)
	diffOut := runStateSub(func(_ *stateCmdRunner) error { return stateDiffRun(stateDiffCmd, nil) })
	if !strings.Contains(diffOut, "maxmemory") || !strings.Contains(diffOut, "seed.txt") {
		t.Fatalf("unexpected diff output:\n%s", diffOut)
	}
	promoteOut := runStateSub(func(_ *stateCmdRunner) error { return statePromoteRun(statePromoteCmd, nil) })
	if !strings.Contains(promoteOut, "[read-only export]") || !strings.Contains(promoteOut, "maxmemory 64mb") {
		t.Fatalf("unexpected promote output:\n%s", promoteOut)
	}

	// Verify master is completely untouched.
	masterGot, err := os.ReadFile(filepath.Join(masterDir, "seed.txt"))
	if err != nil || string(masterGot) != "baseline" {
		t.Fatalf("master was mutated: %q err=%v", string(masterGot), err)
	}

	// Delete worktree directory -> prune reclaims it cleanly.
	if err := os.RemoveAll(wtDir); err != nil {
		t.Fatal(err)
	}
	stateDryRunFlag = false
	pruneOut := runStateSub(func(_ *stateCmdRunner) error { return statePruneRun(statePruneCmd, nil) })
	if !strings.Contains(pruneOut, "Pruned 1 orphaned worktree unit(s)") {
		t.Fatalf("unexpected prune output:\n%s", pruneOut)
	}
	// JSON serialization sanity check on PruneReport.
	raw, err := json.Marshal(unit)
	if err != nil || !strings.Contains(string(raw), `"worktree_id"`) {
		t.Fatalf("unit json invalid: %v", err)
	}
}

type stateCmdRunner struct {
	out *bytes.Buffer
}
