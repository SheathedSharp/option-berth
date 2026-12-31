package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	attnengine "github.com/sheathedsharp/option-berth/engine/internal/attn/engine"
	"github.com/sheathedsharp/option-berth/engine/internal/groups"
	"github.com/sheathedsharp/option-berth/engine/internal/runtimecore"
	"github.com/sheathedsharp/option-berth/engine/internal/runtimesvc/rpc"
	"github.com/sheathedsharp/option-berth/engine/internal/state"
)

func initGit(t *testing.T, dir string) {
	t.Helper()
	if out, err := exec.Command("git", "init", "-q", dir).CombinedOutput(); err != nil {
		t.Fatalf("isolated git init: %s %v", out, err)
	}
}

func hookWorld(root, revision string) runtimecore.World {
	return runtimecore.World{
		Schema:   runtimecore.WorldSchema,
		Revision: revision,
		Worktree: runtimecore.WorldIdentity{Group: "demo", Root: root, Branch: "feat/x"},
		Coverage: runtimecore.CoverageObservable,
		Health:   runtimecore.WorldBroken,
		Services: []runtimecore.ServiceRuntime{{Name: "api", State: runtimecore.ServiceCrashed}},
		Diagnosis: runtimecore.CausalDiagnosis{
			Healthy: false,
			RootCauses: []runtimecore.RootCause{{
				ID: "cause-api", Service: "api", Kind: runtimecore.DriftServiceCrashed,
				Severity: runtimecore.SeverityCritical, Summary: "crashed with exit code 1",
				FirstError: "Error: dial tcp token=supersecret at /Users/alice/app.env",
				Command:    "oberth logs api --once",
			}},
		},
	}
}

func publishNotes(t *testing.T, home, root, revision string) {
	t.Helper()
	root = groups.Canonical(root)
	engine := attnengine.New(attnengine.Options{Home: home})
	engine.Observe(hookWorld(root, revision))
}

func hookPostToolJSON(root string) string {
	return `{"session_id":"s1","cwd":"` + root + `","hook_event_name":"PostToolUse","tool_name":"Bash","tool_input":{"command":"npm test"}}`
}

func runHookPostToolWithInput(t *testing.T, home, root, stdin string) string {
	t.Helper()
	t.Setenv("BERTH_HOME", home)
	prev := noRuntimeServiceFlag
	noRuntimeServiceFlag = true
	t.Cleanup(func() { noRuntimeServiceFlag = prev })

	cmd := newHookPostToolCmd()
	cmd.SetIn(strings.NewReader(stdin))
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(io.Discard)
	if err := runHookPostTool(cmd, "", root); err != nil {
		t.Fatalf("runHookPostTool: %v", err)
	}
	return out.String()
}

func TestHookPostToolDeliversOncePerRevision(t *testing.T) {
	home := t.TempDir()
	root := groups.Canonical(t.TempDir())
	initGit(t, root)
	publishNotes(t, home, root, "rev-1")

	first := runHookPostToolWithInput(t, home, root, hookPostToolJSON(root))
	if first == "{}\n" || !strings.Contains(first, "crashed with exit code 1") {
		t.Fatalf("first response = %q", first)
	}
	second := runHookPostToolWithInput(t, home, root, hookPostToolJSON(root))
	if strings.TrimSpace(second) != "{}" {
		t.Fatalf("second response = %q, want deduplicated empty object", second)
	}
}

func TestHookPostToolEditModeReturnsEmpty(t *testing.T) {
	home := t.TempDir()
	root := groups.Canonical(t.TempDir())
	initGit(t, root)
	publishNotes(t, home, root, "rev-1")
	t.Setenv("OBERTH_HOOK_MODE", "edit")
	t.Cleanup(func() { t.Setenv("OBERTH_HOOK_MODE", "") })
	out := runHookPostToolWithInput(t, home, root, hookPostToolJSON(root))
	if strings.TrimSpace(out) != "{}" {
		t.Fatalf("edit mode = %q", out)
	}
}

func TestHookPostToolSkipsOberthCommands(t *testing.T) {
	home := t.TempDir()
	root := groups.Canonical(t.TempDir())
	initGit(t, root)
	if err := os.WriteFile(filepath.Join(root, groups.ConfigName), []byte("name: demo\nservices:\n  - name: api\n    cmd: true\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	publishNotes(t, home, root, "rev-1")
	stdin := `{"session_id":"s1","cwd":"` + root + `","hook_event_name":"PostToolUse","tool_name":"Bash","tool_input":{"command":"oberth status --json"}}`
	out := runHookPostToolWithInput(t, home, root, stdin)
	if strings.TrimSpace(out) != "{}" {
		t.Fatalf("oberth command response = %q", out)
	}
}

func TestHookPostToolWithoutManifestOrNotesIsSilent(t *testing.T) {
	home := t.TempDir()
	root := groups.Canonical(t.TempDir())
	out := runHookPostToolWithInput(t, home, root, hookPostToolJSON(root))
	if strings.TrimSpace(out) != "{}" {
		t.Fatalf("response = %q", out)
	}
}

func TestHookStopBlocksOnUrgentUndeliveredNote(t *testing.T) {
	home := t.TempDir()
	root := groups.Canonical(t.TempDir())
	initGit(t, root)
	publishNotes(t, home, root, "rev-1")
	t.Setenv("BERTH_HOME", home)
	prev := noRuntimeServiceFlag
	noRuntimeServiceFlag = true
	t.Cleanup(func() { noRuntimeServiceFlag = prev })

	cmd := newHookStopCmd()
	cmd.SetIn(strings.NewReader(`{"session_id":"s1","cwd":"` + root + `","stop_hook_active":false,"loop_count":0}`))
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(io.Discard)
	if err := runHookStop(cmd, "", root); err != nil {
		t.Fatal(err)
	}
	raw := strings.TrimSpace(out.String())
	if raw == "{}" {
		t.Fatal("expected a stop decision")
	}
	var doc map[string]any
	if err := json.Unmarshal([]byte(raw), &doc); err != nil {
		t.Fatalf("parse stop JSON: %v\n%s", err, raw)
	}
	if doc["decision"] != "block" || doc["reason"] == nil {
		t.Fatalf("stop decision = %v", doc)
	}
}

func TestHookStopSkipsWhenStopHookActiveOrDelivered(t *testing.T) {
	home := t.TempDir()
	root := groups.Canonical(t.TempDir())
	initGit(t, root)
	publishNotes(t, home, root, "rev-1")
	t.Setenv("BERTH_HOME", home)
	prev := noRuntimeServiceFlag
	noRuntimeServiceFlag = true
	t.Cleanup(func() { noRuntimeServiceFlag = prev })

	for _, stdin := range []string{
		`{"session_id":"s1","cwd":"` + root + `","stop_hook_active":true}`,
		`{"session_id":"s1","cwd":"` + root + `","loop_count":2}`,
	} {
		cmd := newHookStopCmd()
		cmd.SetIn(strings.NewReader(stdin))
		var out bytes.Buffer
		cmd.SetOut(&out)
		if err := runHookStop(cmd, "", root); err != nil {
			t.Fatal(err)
		}
		if strings.TrimSpace(out.String()) != "{}" {
			t.Fatalf("stdin %s produced %q", stdin, out.String())
		}
	}
	_ = runHookPostToolWithInput(t, home, root, hookPostToolJSON(root))
	cmd := newHookStopCmd()
	cmd.SetIn(strings.NewReader(`{"session_id":"s1","cwd":"` + root + `","stop_hook_active":false,"loop_count":0}`))
	var out bytes.Buffer
	cmd.SetOut(&out)
	if err := runHookStop(cmd, "", root); err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(out.String()) != "{}" {
		t.Fatalf("already delivered note still blocked stop: %q", out.String())
	}
}

func TestEnsureHookWorktreeObservedNoOpsWithoutRuntimeService(t *testing.T) {
	noRuntimeServiceReachable(t)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, groups.ConfigName), []byte("name: demo\nservices: []\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ensureHookWorktreeObserved(context.Background(), dir)
}

func TestEnsureHookWorktreeObservedRegistersManifestOnce(t *testing.T) {
	stop := startTestRuntimeService(t, nil)
	defer stop()
	dir := t.TempDir()
	initGit(t, dir)
	manifest := filepath.Join(dir, groups.ConfigName)
	if err := os.WriteFile(manifest, []byte("name: shop\nservices: []\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ensureHookWorktreeObserved(context.Background(), dir)
	conn, err := connectRunning(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	var snap state.Snapshot
	if err := conn.Call(context.Background(), "state.snapshot", rpc.StateSnapshotParams{}, &snap); err != nil {
		t.Fatalf("snapshot after registration: %v", err)
	}
	wantRoot := groups.Canonical(dir)
	found := false
	for _, g := range snap.Groups {
		if g.RootDir != nil && groups.Canonical(*g.RootDir) == wantRoot {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("worktree %q not indexed after ensureHookWorktreeObserved: %+v", wantRoot, snap.Groups)
	}
}

func TestHookPostToolViaRootCommand(t *testing.T) {
	home := t.TempDir()
	root := groups.Canonical(t.TempDir())
	initGit(t, root)
	publishNotes(t, home, root, "rev-1")
	t.Setenv("BERTH_HOME", home)
	prev := noRuntimeServiceFlag
	noRuntimeServiceFlag = true
	t.Cleanup(func() {
		noRuntimeServiceFlag = prev
		rootCmd.SetIn(nil)
		rootCmd.SetArgs(nil)
	})

	rootCmd.SetIn(strings.NewReader(hookPostToolJSON(root)))
	out := captureStdout(t, func() {
		rootCmd.SetArgs([]string{"hook", "post-tool", "--project", root})
		if err := rootCmd.Execute(); err != nil {
			t.Fatal(err)
		}
	})
	if !strings.Contains(out, "crashed with exit code 1") {
		t.Fatalf("root hook post-tool = %q", out)
	}
}

func TestHookPostToolAutoScopesToManifestServices(t *testing.T) {
	home := t.TempDir()
	root := groups.Canonical(t.TempDir())
	initGit(t, root)
	// Manifest declares only "web"; published note is for "api" (out of scope).
	if err := os.WriteFile(filepath.Join(root, groups.ConfigName), []byte("name: demo\nservices:\n  - name: web\n    cmd: true\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	publishNotes(t, home, root, "rev-1")
	out := runHookPostToolWithInput(t, home, root, hookPostToolJSON(root))
	if strings.TrimSpace(out) != "{}" {
		t.Fatalf("out-of-scope note was delivered: %q", out)
	}
}

func TestHookStateBranchDeliveryByImpactedService(t *testing.T) {
	for _, first := range []string{"stop", "post-tool"} {
		t.Run(first, func(t *testing.T) {
			root := groups.Canonical(t.TempDir())
			home := t.TempDir()
			initGit(t, root)
			t.Setenv("BERTH_HOME", home)
			prev := noRuntimeServiceFlag
			noRuntimeServiceFlag = true
			t.Cleanup(func() { noRuntimeServiceFlag = prev })
			manifest := filepath.Join(root, groups.ConfigName)
			scope := func(name string) {
				if err := os.WriteFile(manifest, []byte("name: demo\nservices:\n  - name: "+name+"\n    cmd: true\n"), 0600); err != nil {
					t.Fatal(err)
				}
				if got := autoScopeServices(root); len(got) != 1 || got[0] != name {
					t.Fatalf("wrong scope %v", got)
				}
			}
			port, pid, run := 8081, 42, "r-api"
			input := runtimecore.WorldInput{
				Group: state.Group{Name: "demo", RootDir: &root, Services: []state.Service{
					{Name: "api", Running: true, StateRefs: []string{"db"}, Port: &port, PortActual: &port, PID: &pid, RunID: &run},
					{Name: "web"},
				}},
				Ports:         []state.Port{{Port: port, PID: pid, Run: &state.Run{ID: run, Name: "api", Group: "demo"}}},
				StateBranches: []state.StateBranchFact{{Name: "db", Driver: "postgres", State: "stopped", Detail: "token=private-value"}},
			}
			eng := attnengine.New(attnengine.Options{Home: home})
			eng.Observe(runtimecore.ReduceWorld(input))
			stop := func() string {
				cmd := newHookStopCmd()
				cmd.SetIn(strings.NewReader(`{"session_id":"s1","stop_hook_active":false}`))
				var out bytes.Buffer
				cmd.SetOut(&out)
				if err := runHookStop(cmd, "", root); err != nil {
					t.Fatal(err)
				}
				return strings.TrimSpace(out.String())
			}
			post := func() string {
				return strings.TrimSpace(runHookPostToolWithInput(t, home, root, hookPostToolJSON(root)))
			}
			scope("web")
			if stop() != "{}" || post() != "{}" {
				t.Fatal("unrelated service consumed note")
			}
			scope("api")
			deliver, other := stop, post
			if first == "post-tool" {
				deliver, other = post, stop
			}
			got := deliver()
			if !strings.Contains(got, "state:db") || !strings.Contains(got, "impacts api") || strings.Contains(got, "private-value") {
				t.Fatalf("wrong notice: %s", got)
			}
			if got := other(); got != "{}" {
				t.Fatalf("repeated across hooks: %s", got)
			}
			input.StateBranches[0].State = "running"
			input.StateBranches[0].Detail = ""
			eng.Observe(runtimecore.ReduceWorld(input))
			if got := deliver(); got != "{}" {
				t.Fatalf("reported recovered database: %s", got)
			}
		})
	}
}
