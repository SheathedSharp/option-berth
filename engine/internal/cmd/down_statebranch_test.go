package cmd

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/sheathedsharp/option-berth/engine/internal/groups"
	"github.com/sheathedsharp/option-berth/engine/internal/mcp"
	"github.com/sheathedsharp/option-berth/engine/internal/statebranch"
)

func setupStateBranchDownProject(t *testing.T, name string) (dir string, cfg *groups.Config, markerPath string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell test provider")
	}
	dir = t.TempDir()
	markerPath = filepath.Join(dir, "suspend-called.txt")
	pluginPath := filepath.Join(dir, "mock-state-provider.sh")
	script := `#!/bin/sh
set -eu
verb="$1"
case "$verb" in
  capabilities)
    echo '{"cow":true,"suspend":true}'
    ;;
  fork)
    echo '{"record":{"driver":"command","mode":"branch","compute":"dedicated","state":"running","storage_strategy":"external","bindings":{"url":"mock://127.0.0.1:54399"}}}'
    ;;
  status)
    if [ -f "` + markerPath + `" ]; then
      echo '{"record":{"driver":"command","mode":"branch","compute":"dedicated","state":"suspended","storage_strategy":"external","bindings":{"url":"mock://127.0.0.1:54399"}}}'
    else
      echo '{"record":{"driver":"command","mode":"branch","compute":"dedicated","state":"running","storage_strategy":"external","bindings":{"url":"mock://127.0.0.1:54399"}}}'
    fi
    ;;
  suspend)
    echo "suspended" > "` + markerPath + `"
    echo '{"record":{"driver":"command","mode":"branch","compute":"dedicated","state":"suspended","storage_strategy":"external","bindings":{"url":"mock://127.0.0.1:54399"}}}'
    ;;
  destroy)
    echo '{"destroyed":true,"reclaimed_bytes":256}'
    ;;
  *)
    echo '{}'
    ;;
esac
`
	if err := os.WriteFile(pluginPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	manifest := "name: " + name + "\nstate:\n  - name: db\n    driver: command\n    mode: branch\n    compute: dedicated\n    provider:\n      exec: ./mock-state-provider.sh\nservices:\n  - name: api\n    cmd: echo api\n"
	manifestPath := filepath.Join(dir, "oberth.yaml")
	if err := os.WriteFile(manifestPath, []byte(manifest), 0o600); err != nil {
		t.Fatal(err)
	}
	loaded, err := groups.Load(manifestPath)
	if err != nil {
		t.Fatalf("load manifest: %v", err)
	}
	return dir, loaded, markerPath
}

func TestMCPBackendDownSuspendsDedicatedStateBranchesByWorktreeAndIdentity(t *testing.T) {
	t.Run("by worktree root", func(t *testing.T) {
		dir, cfg, markerPath := setupStateBranchDownProject(t, "mcp-down-wt")
		resetRouting(t)
		startRuntimeServiceWhereTheCommandLooks(t)

		ctx := context.Background()
		mgr := statebranch.DefaultManager()
		unit, err := mgr.ForkUnit(ctx, dir, cfg, statebranch.ForkOptions{})
		if err != nil {
			t.Fatalf("ForkUnit: %v", err)
		}
		if unit.Branches["db"].State != statebranch.StateRunning {
			t.Fatalf("initial state = %s, want running", unit.Branches["db"].State)
		}
		// Seed a data file inside the branch dir to verify suspend preserves CoW data.
		seedFile := filepath.Join(unit.Branches["db"].BranchDir, "preserved.dat")
		if err := os.WriteFile(seedFile, []byte("keep-me"), 0o600); err != nil {
			t.Fatal(err)
		}

		backend := newCmdMCPBackend(false)
		snap, err := backend.Down(ctx, mcp.DownRequest{WorktreeRoot: dir})
		if err != nil {
			t.Fatalf("MCP Down(worktree): %v", err)
		}
		if !snap.OK {
			t.Fatalf("MCP Down snapshot not OK: %+v", snap)
		}
		if _, err := os.Stat(markerPath); err != nil {
			t.Fatalf("expected MCP Down to suspend dedicated state branch (marker missing: %v)", err)
		}
		after, err := mgr.StatusUnit(ctx, dir, cfg)
		if err != nil {
			t.Fatalf("StatusUnit after MCP Down: %v", err)
		}
		if after.Branches["db"].State != statebranch.StateSuspended {
			t.Fatalf("state after MCP Down = %s, want suspended", after.Branches["db"].State)
		}
		if raw, err := os.ReadFile(seedFile); err != nil || string(raw) != "keep-me" {
			t.Fatalf("branch CoW data not preserved on MCP Down: %q (err=%v)", string(raw), err)
		}
	})

	t.Run("by wt identity", func(t *testing.T) {
		dir, cfg, markerPath := setupStateBranchDownProject(t, "mcp-down-id")
		resetRouting(t)
		startRuntimeServiceWhereTheCommandLooks(t)

		ctx := context.Background()
		// Register worktree identity in runtime service store via status read.
		if _, err := execInspect(ctx, inspectExecOpts{WorktreeDir: dir, SkipWorld: true}); err != nil {
			t.Fatalf("register worktree via inspect: %v", err)
		}
		mgr := statebranch.DefaultManager()
		unit, err := mgr.ForkUnit(ctx, dir, cfg, statebranch.ForkOptions{})
		if err != nil {
			t.Fatalf("ForkUnit: %v", err)
		}

		backend := newCmdMCPBackend(false)
		snap, err := backend.Down(ctx, mcp.DownRequest{Identity: unit.WorktreeID})
		if err != nil {
			t.Fatalf("MCP Down(identity): %v", err)
		}
		if !snap.OK {
			t.Fatalf("MCP Down(identity) snapshot not OK: %+v", snap)
		}
		if _, err := os.Stat(markerPath); err != nil {
			t.Fatalf("expected MCP Down(identity) to suspend dedicated state branch (marker missing: %v)", err)
		}
	})
}

func TestCLIDownDestroyStateDestroysUnitThroughExecDown(t *testing.T) {
	dir, cfg, _ := setupStateBranchDownProject(t, "cli-down-destroy")
	t.Chdir(dir)
	resetRouting(t)
	startRuntimeServiceWhereTheCommandLooks(t)

	ctx := context.Background()
	mgr := statebranch.DefaultManager()
	unit, err := mgr.ForkUnit(ctx, dir, cfg, statebranch.ForkOptions{})
	if err != nil {
		t.Fatalf("ForkUnit: %v", err)
	}

	prevDestroy := downDestroyStateFlag
	t.Cleanup(func() { downDestroyStateFlag = prevDestroy })
	withDownFlags(t, func() { downDestroyStateFlag = true })

	var runErr error
	out := captureStdout(t, func() { runErr = downRun(testCommand(), nil) })
	if runErr != nil {
		t.Fatalf("down --destroy-state: %v", runErr)
	}
	if !strings.Contains(out, "destroyed worktree state branches") {
		t.Fatalf("stdout missing destroyed state line:\n%s", out)
	}
	if _, err := os.Stat(mgr.UnitDir(unit.WorktreeID)); !os.IsNotExist(err) {
		t.Fatalf("unit dir still exists after --destroy-state: err=%v", err)
	}
}

func TestDownReportsStateProviderFailure(t *testing.T) {
	dir, cfg, _ := setupStateBranchDownProject(t, "down-error")
	resetRouting(t)
	startRuntimeServiceWhereTheCommandLooks(t)
	mgr := statebranch.DefaultManager()
	unit, err := mgr.ForkUnit(t.Context(), dir, cfg, statebranch.ForkOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "mock-state-provider.sh"), []byte("#!/bin/sh\necho refused >&2\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, destroy := range []bool{false, true} {
		_, err := execDown(t.Context(), downExecOpts{WorktreeDir: dir, DestroyState: destroy})
		if err == nil || !strings.Contains(err.Error(), "refused") {
			t.Fatalf("destroy=%t: lost provider failure: %v", destroy, err)
		}
		if _, err := os.Stat(unit.Branches["db"].BranchDir); err != nil {
			t.Fatalf("lost branch after refusal: %v", err)
		}
	}
}
