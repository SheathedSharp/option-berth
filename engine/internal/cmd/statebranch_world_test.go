package cmd

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sheathedsharp/option-berth/engine/internal/groups"
	"github.com/sheathedsharp/option-berth/engine/internal/mcp"
	"github.com/sheathedsharp/option-berth/engine/internal/paths"
	"github.com/sheathedsharp/option-berth/engine/internal/runtimecore"
	"github.com/sheathedsharp/option-berth/engine/internal/statebranch"
)

func TestRuntimeInspectStatusAndMCPExposeBrokenStateBranchRootCause(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv(paths.HomeEnv, filepath.Join(tmp, "berth-home"))

	masterDir := filepath.Join(tmp, "master-data")
	wtDir := filepath.Join(tmp, "wt-state-world")
	for _, d := range []string{masterDir, wtDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(masterDir, "seed.txt"), []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}
	manifest := "name: shop\nstate:\n  - name: store\n    driver: fs\n    mode: branch\n    source:\n      data_dir: " + masterDir + "\nservices:\n  - name: api\n    cmd: echo ${state.store.dir}\n"
	manifestPath := filepath.Join(wtDir, "oberth.yaml")
	if err := os.WriteFile(manifestPath, []byte(manifest), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := groups.Load(manifestPath)
	if err != nil {
		t.Fatalf("load manifest: %v", err)
	}

	ctx := context.Background()
	mgr := statebranch.DefaultManager()
	unit, err := mgr.ForkUnit(ctx, wtDir, cfg, statebranch.ForkOptions{})
	if err != nil {
		t.Fatalf("ForkUnit: %v", err)
	}

	// Simulate broken state branch on disk (branch data dir missing).
	if err := os.RemoveAll(unit.Branches["store"].DataDir); err != nil {
		t.Fatal(err)
	}

	resetRouting(t)
	noRuntimeServiceReachable(t)

	inspected, err := execInspect(ctx, inspectExecOpts{
		WorktreeDir:      wtDir,
		NoRuntimeService: true,
	})
	if err != nil {
		t.Fatalf("execInspect: %v", err)
	}
	if len(inspected.World.StateBranches) != 1 || inspected.World.StateBranches[0].State != "broken" {
		t.Fatalf("World.StateBranches = %+v, want store=broken", inspected.World.StateBranches)
	}
	if len(inspected.World.Diagnosis.RootCauses) != 1 {
		t.Fatalf("World.Diagnosis.RootCauses = %+v, want 1", inspected.World.Diagnosis.RootCauses)
	}
	if rc := inspected.World.Diagnosis.RootCauses[0]; rc.Service != "state:store" || rc.Kind != runtimecore.DriftStateBranchBroken {
		t.Fatalf("root cause = %+v, want state:store / state_branch_broken", rc)
	}
	if inspected.Status.Diagnosis == nil || len(inspected.Status.Diagnosis.RootCauses) != 1 || inspected.Status.Diagnosis.RootCauses[0].Service != "state:store" {
		t.Fatalf("status diagnosis missing state:store root cause: %+v", inspected.Status.Diagnosis)
	}

	// Human runtime inspect view prints the state branches section cleanly.
	humanOut := captureStdout(t, func() { printRuntimeInspect(inspected.World) })
	if !strings.Contains(humanOut, "state branches") || !strings.Contains(humanOut, "store") || !strings.Contains(humanOut, "state:store") {
		t.Fatalf("human runtime inspect output missing state branch details:\n%s", humanOut)
	}

	// MCP oberth_inspect exposes state_branches and diagnosis.root_causes.
	srv := mcp.NewServer(mcp.Options{
		Backend:         newCmdMCPBackend(true),
		DefaultWorktree: wtDir,
	})
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	serveDone := make(chan error, 1)
	go func() {
		err := srv.Serve(ctx, inR, outW)
		_ = outW.Close()
		serveDone <- err
	}()
	scanner := bufio.NewScanner(outR)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)

	initReq := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"test","version":"1"}}}`
	callReq := `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"oberth_inspect","arguments":{"worktree":"` + filepath.ToSlash(wtDir) + `"}}}`
	if _, err := io.WriteString(inW, initReq+"\n"); err != nil {
		t.Fatal(err)
	}
	if !scanner.Scan() {
		t.Fatalf("missing initialize response (err=%v)", scanner.Err())
	}
	if _, err := io.WriteString(inW, callReq+"\n"); err != nil {
		t.Fatal(err)
	}
	if !scanner.Scan() {
		t.Fatalf("missing tools/call response (err=%v)", scanner.Err())
	}
	callRespLine := scanner.Text()
	_ = inW.Close()
	if err := <-serveDone; err != nil {
		t.Fatalf("MCP Serve: %v", err)
	}

	var rpcResp struct {
		Result struct {
			StructuredContent map[string]any `json:"structuredContent"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(callRespLine), &rpcResp); err != nil {
		t.Fatalf("decode MCP response: %v\n%s", err, callRespLine)
	}
	if _, ok := rpcResp.Result.StructuredContent["state_branches"]; !ok {
		t.Fatalf("MCP oberth_inspect missing state_branches field: %+v", rpcResp.Result.StructuredContent)
	}
	if _, ok := rpcResp.Result.StructuredContent["diagnosis"]; !ok {
		t.Fatalf("MCP oberth_inspect missing diagnosis field: %+v", rpcResp.Result.StructuredContent)
	}
}
