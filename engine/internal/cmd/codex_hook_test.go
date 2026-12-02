package cmd

// Codex shares Claude Code's hook wire format but not its lifecycle names or
// its project file. These tests pin the parts that are Codex's own: the
// generated .codex/hooks.json, Interrupt as a clean stop, the pure-edit
// variable, and leases under attention/codex so the two hosts never read each
// other's sessions.

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sheathedsharp/option-berth/engine/internal/attn"
	"github.com/sheathedsharp/option-berth/engine/internal/attn/model"
	"github.com/sheathedsharp/option-berth/engine/internal/attn/runner"
	"github.com/sheathedsharp/option-berth/engine/internal/claudehook"
	"github.com/sheathedsharp/option-berth/engine/internal/groups"
)

// codexFixture is the same lease lifecycle claude-hook runs, with Provider set
// to Codex and callbacks substituted so the test needs no runtime service.
func codexFixture(t *testing.T) (*claudehook.Adapter, *atomic.Int32) {
	t.Helper()
	n := new(atomic.Int32)
	a := &claudehook.Adapter{
		Provider: "codex",
		Home:     t.TempDir(),
		Root:     t.TempDir(),
		Identity: "codex-config-one",
		Task: model.TaskContext{
			Task:              claudehook.Summary,
			RunIDs:            []string{"worker-1"},
			AuthorizedOptions: []string{"inspect_logs"},
		},
		Duration: time.Second,
	}
	a.Consent = func() error { return nil }
	a.Prepare = func(context.Context, model.TaskContext) (string, error) {
		return `{"runs":[{"run_id":"worker-1"}]}`, nil
	}
	a.Fresh = func(context.Context, model.TaskContext, claudehook.Feedback) bool { return true }
	a.Observe = func(ctx context.Context, _ model.TaskContext, emit func(runner.Output) error) error {
		n.Add(1)
		defer n.Add(-1)
		relevance := .9
		err := emit(runner.Output{
			Status:       "continue",
			EventID:      "event-1",
			AttnRevision: "revision-1",
			FreshUntil:   time.Now().Add(time.Minute).Format(time.RFC3339Nano),
			Assessment:   &attn.Assessment{TaskRelevant: &relevance},
			Decision:     &runner.HILDecision{NextOption: "inspect_logs", Reason: "confident_read_only_step"},
			Request:      &runner.HILRequest{Events: []attn.Event{{Kind: attn.EventServiceFailed, Service: "worker", RunID: "worker-1"}}},
		})
		if err != nil {
			return err
		}
		<-ctx.Done()
		return ctx.Err()
	}
	a.Spawn = func(key, generation string) error {
		clone := *a
		go func() { _ = clone.Run(context.Background(), key, generation) }()
		return nil
	}
	return a, n
}

func codexInput(a *claudehook.Adapter, event string) claudehook.Input {
	return claudehook.Input{Event: event, Session: "s1", Cwd: a.Root}
}

func codexLeasePath(home, root, session string) string {
	return filepath.Join(home, attn.AttentionDir, "codex", claudehook.Key(root, session), "lease.json")
}

func submitCodex(t *testing.T, a *claudehook.Adapter) claudehook.Response {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	out, err := a.Handle(ctx, codexInput(a, "UserPromptSubmit"))
	if err != nil {
		t.Fatalf("UserPromptSubmit: %v", err)
	}
	if !strings.Contains(out.Message, "observing") || out.Specific == nil || !strings.Contains(out.Specific.Text, "worker-1") {
		t.Fatalf("not attached: %+v", out)
	}
	// Handle returns once the observer reports "observing", which happens before
	// Observe runs. Wait for the finding so a later Stop consumes a real one.
	deadline := time.Now().Add(3 * time.Second)
	for {
		var lease claudehook.Lease
		if raw, err := os.ReadFile(codexLeasePath(a.Home, a.Root, "s1")); err == nil && json.Unmarshal(raw, &lease) == nil && lease.Pending != nil {
			return out
		}
		if time.Now().After(deadline) {
			t.Fatal("observer never recorded a finding")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestCodexHookUserPromptSubmitStoresTheLeaseUnderItsOwnProvider(t *testing.T) {
	a, _ := codexFixture(t)
	out := submitCodex(t, a)
	if out.Decision != "" {
		t.Fatalf("task boundary blocked the prompt: %+v", out)
	}
	if _, err := os.Stat(codexLeasePath(a.Home, a.Root, "s1")); err != nil {
		t.Fatalf("codex lease missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(a.Home, attn.AttentionDir, "claude", claudehook.Key(a.Root, "s1"))); !os.IsNotExist(err) {
		t.Fatal("the Codex hook wrote into the Claude lease directory")
	}
	// Leave the observer stopped so the test's temporary home is quiescent.
	if _, err := a.Handle(context.Background(), codexInput(a, "SessionEnd")); err != nil {
		t.Fatal(err)
	}
}

func TestCodexHookStopDeliversAndReclaimsTheLease(t *testing.T) {
	a, n := codexFixture(t)
	submitCodex(t, a)
	out, err := a.Handle(context.Background(), codexInput(a, "Stop"))
	if err != nil {
		t.Fatal(err)
	}
	if out.Decision != "block" || !strings.Contains(out.Reason, "worker-1") {
		t.Fatalf("finding not delivered: %+v", out)
	}
	if n.Load() != 0 {
		t.Fatal("observer not joined before feedback")
	}
	var lease claudehook.Lease
	raw, err := os.ReadFile(codexLeasePath(a.Home, a.Root, "s1"))
	if err != nil || json.Unmarshal(raw, &lease) != nil {
		t.Fatalf("read lease: %v", err)
	}
	if lease.Active || !lease.Consumed || lease.Pending != nil {
		t.Fatalf("lease retained delivery: %+v", lease)
	}
	if again, err := a.Handle(context.Background(), codexInput(a, "Stop")); err != nil || again.Decision != "" {
		t.Fatalf("duplicate delivery: %+v %v", again, err)
	}
}

// Codex has no StopFailure. A turn that ended without a decision arrives as
// Interrupt, and it must close the lease without returning a continuation.
func TestCodexHookInterruptAndSessionEndCloseWithoutContinuation(t *testing.T) {
	for _, event := range []string{"Interrupt", "SessionEnd"} {
		t.Run(event, func(t *testing.T) {
			a, _ := codexFixture(t)
			submitCodex(t, a)
			out, err := a.Handle(context.Background(), codexInput(a, event))
			if err != nil {
				t.Fatal(err)
			}
			if out.Decision != "" {
				t.Fatalf("%s returned a continuation: %+v", event, out)
			}
			if !strings.Contains(out.Message, event) {
				t.Fatalf("%s message = %q", event, out.Message)
			}
			var lease claudehook.Lease
			raw, err := os.ReadFile(codexLeasePath(a.Home, a.Root, "s1"))
			if err != nil || json.Unmarshal(raw, &lease) != nil {
				t.Fatalf("read lease: %v", err)
			}
			if lease.Active || !lease.Consumed || lease.Pending != nil {
				t.Fatalf("%s left a deliverable lease: %+v", event, lease)
			}
		})
	}
}

func TestCodexHookPostToolUseDeliversOneMidTurnNote(t *testing.T) {
	home := t.TempDir()
	t.Setenv("BERTH_HOME", home)
	root := groups.Canonical(t.TempDir())
	publishNotes(t, home, root, "rev-1")

	a := claudehook.Adapter{Provider: "codex", Home: home, Root: root, MidTurn: claudeMidTurn(root, nil)}
	in := claudehook.Input{Event: "PostToolUse", Session: "s1", Cwd: root}
	out, err := a.Handle(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	if out.Specific == nil || out.Specific.Event != "PostToolUse" || strings.TrimSpace(out.Specific.Text) == "" {
		t.Fatalf("no mid-turn context: %+v", out)
	}
	if out.Decision != "" {
		t.Fatalf("the mid-turn note blocked the turn: %+v", out)
	}
	second, err := a.Handle(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	if second.Specific != nil || second.Decision != "" {
		t.Fatalf("duplicate delivery: %+v", second)
	}
}

func TestCodexHookEditModeSkipsObservation(t *testing.T) {
	a, n := codexFixture(t)
	var spawns atomic.Int32
	a.Spawn = func(string, string) error { spawns.Add(1); return nil }
	a.EditOnly = true
	out, err := a.Handle(context.Background(), codexInput(a, "UserPromptSubmit"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.Message, "pure_edit") || out.Decision != "" {
		t.Fatalf("pure-edit response = %+v", out)
	}
	if spawns.Load() != 0 || n.Load() != 0 {
		t.Fatal("pure-edit mode started an observer")
	}
	var lease claudehook.Lease
	raw, err := os.ReadFile(codexLeasePath(a.Home, a.Root, "s1"))
	if err != nil || json.Unmarshal(raw, &lease) != nil {
		t.Fatalf("read lease: %v", err)
	}
	if lease.Reason != "pure_edit" || lease.Active {
		t.Fatalf("lease = %+v, want an inactive pure_edit lease", lease)
	}
}

// runCodexHookCommand drives the real command boundary for one prompt. The
// environment is isolated: no runtime service, no model consent, no user HOME.
func runCodexHookCommand(t *testing.T, project string) string {
	t.Helper()
	base := t.TempDir()
	t.Setenv("HOME", filepath.Join(base, "home"))
	t.Setenv("BERTH_HOME", filepath.Join(base, "state"))
	t.Setenv("BERTH_RUNTIME_SERVICE_NO_AUTOSTART", "1")
	t.Setenv("BERTH_RUNTIME_SERVICE_SOCKET", filepath.Join(base, "runtime.sock"))
	t.Setenv("BERTH_ATTN", "")
	t.Setenv("BERTH_ATTN_KEY", "")
	t.Setenv("BERTH_ATTN_ENDPOINT", "")
	t.Setenv("BERTH_ATTN_MODEL", "")

	payload := `{"hook_event_name":"UserPromptSubmit","session_id":"s1","cwd":` + strconvQuote(project) + `}`
	rootCmd.SetIn(strings.NewReader(payload))
	rootCmd.SetArgs([]string{"agent", "codex-hook", "--project", project,
		"--authorize", "inspect_logs", "--lease", "30s"})
	t.Cleanup(func() {
		rootCmd.SetArgs(nil)
		rootCmd.SetIn(nil)
	})
	var err error
	out := captureStdout(t, func() { err = rootCmd.Execute() })
	if err != nil {
		t.Fatalf("codex-hook: %v\n%s", err, out)
	}
	return out
}

func TestCodexHookCommandHonorsItsOwnEditVariable(t *testing.T) {
	project := t.TempDir()
	initGit(t, project)
	t.Setenv("OBERTH_CODEX_TASK_MODE", "")
	// Claude's variable must not put a Codex hook in pure-edit mode.
	t.Setenv("OBERTH_CLAUDE_TASK_MODE", "edit")
	if out := runCodexHookCommand(t, project); strings.Contains(out, "pure_edit") {
		t.Fatalf("OBERTH_CLAUDE_TASK_MODE drove the Codex hook: %s", out)
	}
	t.Setenv("OBERTH_CLAUDE_TASK_MODE", "")
	t.Setenv("OBERTH_CODEX_TASK_MODE", "edit")
	if out := runCodexHookCommand(t, project); !strings.Contains(out, "pure_edit") {
		t.Fatalf("OBERTH_CODEX_TASK_MODE=edit was ignored: %s", out)
	}
}

type codexHookEntry struct {
	Type      string `json:"type"`
	Command   string `json:"command"`
	Timeout   int    `json:"timeout"`
	OnFailure string `json:"onFailure"`
}

func TestCodexHookPrintConfigEmitsOnlyTheCodexLifecycle(t *testing.T) {
	dir := t.TempDir()
	initGit(t, dir)
	rootCmd.SetArgs([]string{"agent", "codex-hook", "--project", dir, "--print-config"})
	t.Cleanup(func() { rootCmd.SetArgs(nil) })
	var err error
	out := captureStdout(t, func() { err = rootCmd.Execute() })
	if err != nil {
		t.Fatalf("print-config: %v\n%s", err, out)
	}
	var doc struct {
		Hooks map[string][]struct {
			Hooks []codexHookEntry `json:"hooks"`
		} `json:"hooks"`
	}
	if e := json.Unmarshal([]byte(out), &doc); e != nil {
		t.Fatalf("parse print-config: %v\n%s", e, out)
	}
	want := []string{"UserPromptSubmit", "PostToolUse", "Stop", "Interrupt", "SessionEnd"}
	if len(doc.Hooks) != len(want) {
		t.Fatalf("events = %v, want exactly %v", doc.Hooks, want)
	}
	if _, ok := doc.Hooks["StopFailure"]; ok {
		t.Fatal("Codex has no StopFailure; print-config emitted one")
	}
	for _, event := range want {
		groups, ok := doc.Hooks[event]
		if !ok || len(groups) == 0 || len(groups[0].Hooks) == 0 {
			t.Fatalf("event %s missing hook entry: %s", event, out)
		}
		entry := groups[0].Hooks[0]
		if entry.Type != "command" {
			t.Fatalf("%s type = %q", event, entry.Type)
		}
		if entry.Timeout != int(claudehook.HookCommandTimeout/time.Second) {
			t.Fatalf("%s timeout = %d, want the command budget %d", event, entry.Timeout, int(claudehook.HookCommandTimeout/time.Second))
		}
		if !strings.Contains(entry.Command, "'codex-hook'") {
			t.Fatalf("%s command does not invoke the quoted codex-hook verb: %q", event, entry.Command)
		}
		wantFailure := ""
		if event == "UserPromptSubmit" {
			wantFailure = "block"
		}
		if entry.OnFailure != wantFailure {
			t.Fatalf("%s onFailure = %q, want %q", event, entry.OnFailure, wantFailure)
		}
	}
}

func TestCodexHookPrintConfigRequiresProject(t *testing.T) {
	rootCmd.SetArgs([]string{"agent", "codex-hook", "--print-config"})
	t.Cleanup(func() { rootCmd.SetArgs(nil) })
	var err error
	out := captureStdout(t, func() { err = rootCmd.Execute() })
	if err == nil || !strings.Contains(err.Error(), "print-config requires --project") {
		t.Fatalf("missing --project was accepted: %v %s", err, out)
	}
}

func TestAgentRegistersCodexHookAndObserver(t *testing.T) {
	found, _, err := rootCmd.Find([]string{"agent", "codex-hook"})
	if err != nil || found.Name() != "codex-hook" {
		t.Fatalf("agent codex-hook not registered: %v %v", found, err)
	}
	for _, name := range []string{"project", "service", "run", "authorize", "lease", "print-config", "allow-linked-worktrees"} {
		if found.Flags().Lookup(name) == nil {
			t.Fatalf("codex-hook is missing the --%s flag", name)
		}
	}
	if lease := found.Flags().Lookup("lease"); lease.DefValue != claudehook.MaxLease.String() {
		t.Fatalf("default --lease = %q, want %q", lease.DefValue, claudehook.MaxLease)
	}
	worker, _, err := rootCmd.Find([]string{"agent", "codex-observe"})
	if err != nil || worker.Name() != "codex-observe" || !worker.Hidden {
		t.Fatalf("hidden codex-observe not registered: %v %v", worker, err)
	}
}

func resetCodexHookCLIFlags(t *testing.T) {
	t.Helper()
	cmd, _, err := rootCmd.Find([]string{"agent", "codex-hook"})
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Flags().Set("print-config", "false"); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Flags().Set("allow-linked-worktrees", "false"); err != nil {
		t.Fatal(err)
	}
}

func runCodexHookAtCwd(t *testing.T, project, cwd string, extra ...string) (string, error) {
	t.Helper()
	resetCodexHookCLIFlags(t)
	base := t.TempDir()
	t.Setenv("HOME", filepath.Join(base, "home"))
	t.Setenv("BERTH_HOME", filepath.Join(base, "state"))
	t.Setenv("BERTH_RUNTIME_SERVICE_NO_AUTOSTART", "1")
	t.Setenv("BERTH_RUNTIME_SERVICE_SOCKET", filepath.Join(base, "runtime.sock"))
	t.Setenv("BERTH_ATTN", "")
	t.Setenv("BERTH_ATTN_KEY", "")
	t.Setenv("BERTH_ATTN_ENDPOINT", "")
	t.Setenv("BERTH_ATTN_MODEL", "")

	payload := `{"hook_event_name":"UserPromptSubmit","session_id":"s1","cwd":` + strconvQuote(groups.Canonical(cwd)) + `}`
	rootCmd.SetIn(strings.NewReader(payload))
	args := append([]string{"agent", "codex-hook", "--project", groups.Canonical(project), "--lease", "30s"}, extra...)
	rootCmd.SetArgs(args)
	t.Cleanup(func() {
		rootCmd.SetArgs(nil)
		rootCmd.SetIn(nil)
	})
	var err error
	out := captureStdout(t, func() { err = rootCmd.Execute() })
	return out, err
}

func gitWorktreeAdd(t *testing.T, main, branch, path string) {
	t.Helper()
	if out, err := exec.Command("git", "-C", main,
		"-c", "user.name=test", "-c", "user.email=test@example.invalid",
		"commit", "--allow-empty", "-qm", "init").CombinedOutput(); err != nil {
		t.Fatalf("git commit: %s %v", out, err)
	}
	if out, err := exec.Command("git", "-C", main, "worktree", "add", "-b", branch, path).CombinedOutput(); err != nil {
		t.Fatalf("git worktree add: %s %v", out, err)
	}
}

func TestCodexHookRejectsLinkedWorktreeWithoutAllowFlag(t *testing.T) {
	main := t.TempDir()
	initGit(t, main)
	linked := filepath.Join(t.TempDir(), "linked")
	gitWorktreeAdd(t, main, "feat", linked)
	_, err := runCodexHookAtCwd(t, main, linked)
	if err == nil || !strings.Contains(err.Error(), "hook_worktree_mismatch") {
		t.Fatalf("want hook_worktree_mismatch without --allow-linked-worktrees: %v", err)
	}
}

func TestCodexHookAcceptsLinkedWorktreeWithAllowFlag(t *testing.T) {
	main := t.TempDir()
	initGit(t, main)
	linked := filepath.Join(t.TempDir(), "linked")
	gitWorktreeAdd(t, main, "feat", linked)
	t.Setenv("OBERTH_CODEX_TASK_MODE", "edit")
	resetCodexHookCLIFlags(t)

	base := t.TempDir()
	t.Setenv("HOME", filepath.Join(base, "home"))
	home := filepath.Join(base, "state")
	t.Setenv("BERTH_HOME", home)

	payload := `{"hook_event_name":"UserPromptSubmit","session_id":"s1","cwd":` + strconvQuote(groups.Canonical(linked)) + `}`
	rootCmd.SetIn(strings.NewReader(payload))
	rootCmd.SetArgs([]string{"agent", "codex-hook", "--project", groups.Canonical(main),
		"--allow-linked-worktrees", "--lease", "30s"})
	t.Cleanup(func() {
		rootCmd.SetArgs(nil)
		rootCmd.SetIn(nil)
	})
	var err error
	out := captureStdout(t, func() { err = rootCmd.Execute() })
	if err != nil {
		t.Fatalf("codex-hook: %v\n%s", err, out)
	}
	if !strings.Contains(out, "pure_edit") {
		t.Fatalf("expected pure_edit response scoped to linked worktree: %s", out)
	}
	lease := codexLeasePath(home, groups.Canonical(linked), "s1")
	if _, statErr := os.Stat(lease); statErr != nil {
		t.Fatalf("lease missing at linked worktree scope: %v", statErr)
	}
	mainLease := codexLeasePath(home, groups.Canonical(main), "s1")
	if _, statErr := os.Stat(mainLease); !os.IsNotExist(statErr) {
		t.Fatalf("lease must not be stored under the primary checkout: %v", statErr)
	}
}

func TestCodexHookAllowLinkedStillRejectsUnrelatedRepository(t *testing.T) {
	main := t.TempDir()
	initGit(t, main)
	other := t.TempDir()
	initGit(t, other)
	t.Setenv("OBERTH_CODEX_TASK_MODE", "edit")
	_, err := runCodexHookAtCwd(t, main, other, "--allow-linked-worktrees")
	if err == nil || !strings.Contains(err.Error(), "hook_worktree_mismatch") {
		t.Fatalf("unrelated repository must stay rejected: %v", err)
	}
}

func TestCodexHookPrintConfigIncludesAllowLinkedWorktrees(t *testing.T) {
	dir := t.TempDir()
	initGit(t, dir)
	resetCodexHookCLIFlags(t)
	rootCmd.SetArgs([]string{"agent", "codex-hook", "--project", dir, "--print-config", "--allow-linked-worktrees"})
	t.Cleanup(func() { rootCmd.SetArgs(nil) })
	var err error
	out := captureStdout(t, func() { err = rootCmd.Execute() })
	if err != nil {
		t.Fatalf("print-config: %v\n%s", err, out)
	}
	if !strings.Contains(out, "'--allow-linked-worktrees'") {
		t.Fatalf("print-config missing --allow-linked-worktrees flag: %s", out)
	}
}

func TestCodexAdapterUsesItsOwnConfigurationDomain(t *testing.T) {
	base := t.TempDir()
	t.Setenv("HOME", filepath.Join(base, "home"))
	t.Setenv("BERTH_HOME", filepath.Join(base, "state"))
	t.Setenv("BERTH_ATTN", "1")
	t.Setenv("BERTH_ATTN_ENDPOINT", "http://127.0.0.1:1/decisions")
	t.Setenv("BERTH_ATTN_MODEL", "synthetic")
	t.Setenv("BERTH_ATTN_KEY", "synthetic-local-only")
	a := codexAdapter("/synthetic/worktree")
	if a.Provider != "codex" {
		t.Fatalf("provider = %q, want codex", a.Provider)
	}
	if err := a.Consent(); err != nil {
		t.Fatal(err)
	}
	if codexAdapter("/synthetic/worktree").Identity != a.Identity {
		t.Fatal("same configuration is not stable across hook invocations")
	}
	if codexAdapter("/synthetic/other-worktree").Identity == a.Identity {
		t.Fatal("Codex configuration identity crossed worktrees")
	}
	if claudeAdapter("/synthetic/worktree").Identity == a.Identity {
		t.Fatal("Codex and Claude shared one configuration domain")
	}
}
