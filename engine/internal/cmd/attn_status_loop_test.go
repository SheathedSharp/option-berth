package cmd

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sheathedsharp/option-berth/engine/internal/agenthooks"
	"github.com/sheathedsharp/option-berth/engine/internal/attn"
	"github.com/sheathedsharp/option-berth/engine/internal/attn/model"
	"github.com/sheathedsharp/option-berth/engine/internal/groups"
)

func attnStatusText(t *testing.T, home, project string, args ...string) string {
	t.Helper()
	resetAttnStatusFlags(t)
	t.Setenv("BERTH_HOME", home)
	t.Setenv("BERTH_ATTN", "")
	t.Setenv("BERTH_ATTN_KEY", "")
	t.Setenv("BERTH_ATTN_ENDPOINT", "")
	t.Setenv("BERTH_ATTN_MODEL", "")
	argv := []string{"attn", "status", "--project", project}
	argv = append(argv, args...)
	rootCmd.SetArgs(argv)
	var err error
	out := captureStdout(t, func() { err = rootCmd.Execute() })
	if err != nil {
		t.Fatalf("attn status %v: %v\n%s", argv[2:], err, out)
	}
	return out
}

func writeEnabledAttnSettings(t *testing.T, home string) {
	t.Helper()
	body := `{"schema":"oberth.attn-settings/v1","enabled":true,"endpoint":"https://assess.example/decisions","model":"test/model","api_key":"k"}`
	if err := os.WriteFile(filepath.Join(home, "attn.json"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func initFakeCheckout(t *testing.T, root string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(root, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
}

func unifiedProjectClaudeHooks(project string) string {
	return `{"hooks":{"PostToolUse":[{"hooks":[{"type":"command","command":"oberth hook post-tool --project ` + project + `","timeout":5}]}],"Stop":[{"hooks":[{"type":"command","command":"oberth hook stop --project ` + project + `","timeout":5}]}]}}`
}

func TestAttnStatusOmitsProjectLoopWhenNotAGitWorktree(t *testing.T) {
	home := t.TempDir()
	project := t.TempDir()
	writeEnabledAttnSettings(t, home)
	out := attnStatusText(t, home, project)
	if strings.Contains(out, "hooks") || strings.Contains(out, "delivery") || strings.Contains(out, "artifact") {
		t.Fatalf("non-git directory still reported a project loop:\n%s", out)
	}
}

func TestAttnStatusReportsUndeliveredNotes(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", t.TempDir())
	project := t.TempDir()
	initFakeCheckout(t, project)
	checkout, inRepo := groups.Locate(project)
	if !inRepo {
		t.Fatal("expected a fake checkout")
	}
	project = checkout.Root
	writeEnabledAttnSettings(t, home)
	publishNotes(t, home, project, "rev-1")

	now := time.Now().UTC().Add(-2 * time.Hour).Truncate(time.Second)
	artifactAt := now.Add(time.Hour)
	if _, err := model.AppendTelemetry(home, model.TelemetryRecord{
		Kind: "assessment", Project: "example", SessionID: "session-one",
		Status: "human_required", EventID: "event-one", StateRevision: "rev-one",
		ModelCalls: 1, RecordedAt: now.Format(time.RFC3339Nano),
	}); err != nil {
		t.Fatal(err)
	}
	artifact := `{
		"schema":"oberth.attn/v1",
		"event_id":"event-one",
		"state_revision":"rev-one",
		"worktree_root":"` + project + `",
		"generated_at":"` + artifactAt.Format(time.RFC3339Nano) + `",
		"fresh_until":"` + artifactAt.Add(10*time.Minute).Format(time.RFC3339Nano) + `",
		"event":{"kind":"ready_timeout","service":"secret-service","at":"` + artifactAt.Add(-15*time.Minute).Format(time.RFC3339) + `"}
	}`
	if err := os.WriteFile(attn.Path(home, project), []byte(artifact), 0o600); err != nil {
		t.Fatal(err)
	}

	out := attnStatusText(t, home, project)
	for _, want := range []string{
		"last status human_required",
		"no committed .claude/settings.json enabling oberth hooks",
		"0 note(s) delivered; 1 still undelivered",
		"published ready_timeout",
		"oberth hooks",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in:\n%s", want, out)
		}
	}
}

func TestAttnStatusReportsEnabledProjectHooks(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", t.TempDir())
	project := t.TempDir()
	initFakeCheckout(t, project)
	checkout, inRepo := groups.Locate(project)
	if !inRepo {
		t.Fatal("expected a fake checkout")
	}
	project = checkout.Root
	writeEnabledAttnSettings(t, home)
	if err := os.MkdirAll(filepath.Join(project, ".claude"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(project, ".claude", "settings.json"), []byte(unifiedProjectClaudeHooks(project)), 0o600); err != nil {
		t.Fatal(err)
	}
	out := attnStatusText(t, home, project)
	if !strings.Contains(out, "project .claude/settings.json enables oberth hooks") {
		t.Fatalf("enabled hooks not reported:\n%s", out)
	}
	if strings.Contains(out, "hooks install --agent detected") {
		t.Fatalf("suggested hooks install even though hooks are enabled:\n%s", out)
	}
}

func TestAttnStatusReportsEnabledCodexProjectHooks(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", t.TempDir())
	project := t.TempDir()
	initFakeCheckout(t, project)
	checkout, inRepo := groups.Locate(project)
	if !inRepo {
		t.Fatal("expected a fake checkout")
	}
	project = checkout.Root
	writeEnabledAttnSettings(t, home)
	hooks := `{"hooks":{"PostToolUse":[{"hooks":[{"type":"command","command":"oberth hook post-tool","timeout":5}]}],"Stop":[{"hooks":[{"type":"command","command":"oberth hook stop","timeout":5}]}]}}`
	if err := os.MkdirAll(filepath.Join(project, ".codex"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(project, ".codex", "hooks.json"), []byte(hooks), 0o600); err != nil {
		t.Fatal(err)
	}
	out := attnStatusText(t, home, project)
	if !strings.Contains(out, "project .codex/hooks.json enables oberth hooks") {
		t.Fatalf("enabled Codex hooks not reported:\n%s", out)
	}
}

func TestAttnStatusDoesNotTreatPermissionAllowListAsHookOptIn(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", t.TempDir())
	project := t.TempDir()
	initFakeCheckout(t, project)
	checkout, inRepo := groups.Locate(project)
	if !inRepo {
		t.Fatal("expected a fake checkout")
	}
	project = checkout.Root
	writeEnabledAttnSettings(t, home)
	settings := `{"permissions":{"allow":["Bash(oberth hook post-tool:*)","Bash(oberth hook stop:*)"]}}`
	if err := os.MkdirAll(filepath.Join(project, ".claude"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(project, ".claude", "settings.json"), []byte(settings), 0o600); err != nil {
		t.Fatal(err)
	}
	out := attnStatusText(t, home, project)
	if strings.Contains(out, "enables oberth hooks") {
		t.Fatalf("permissions allow-list was treated as hook opt-in:\n%s", out)
	}
	if !strings.Contains(out, "does not enable oberth hooks") {
		t.Fatalf("missing not-enabled diagnosis:\n%s", out)
	}
}

func TestAttnLoopPipelineNamesEachLink(t *testing.T) {
	noColor(t)
	wired := attnLoopFacts{
		inRepo:   true,
		hooks:    hookSettingsView{Present: true, Enabled: true},
		delivery: noteDeliveryView{Delivered: 1, Undelivered: 2},
	}
	cases := []struct {
		name    string
		facts   attnLoopFacts
		consent model.Resolved
		notes   map[string]any
		want    string
	}{
		{
			name:    "everything carrying",
			facts:   wired,
			consent: model.Resolved{Enabled: true},
			notes:   map[string]any{"active": 2, "resolved": 1},
			want:    "▲ Notes 2 open ──▶ ● Triage on ──▶ ▲ Hooks 2 not consumed",
		},
		{
			name:  "nothing configured",
			facts: attnLoopFacts{},
			want:  "○ Notes none ──▶ ○ Triage off ──▶ ○ Hooks no worktree",
		},
		{
			name:    "wired and idle",
			facts:   attnLoopFacts{inRepo: true, hooks: hookSettingsView{Present: true, Enabled: true}},
			consent: model.Resolved{},
			want:    "○ Notes none ──▶ ○ Triage off ──▶ ● Hooks wired",
		},
		{
			name: "delivered findings",
			facts: attnLoopFacts{inRepo: true, hooks: hookSettingsView{Present: true, Enabled: true},
				delivery: noteDeliveryView{Delivered: 4}},
			want: "○ Notes none ──▶ ○ Triage off ──▶ ● Hooks 4 delivered",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := attnLoopPipeline(tc.facts, tc.consent, tc.notes); got != tc.want {
				t.Fatalf("pipeline = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestAttnStatusReportsGlobalInitHooksWired(t *testing.T) {
	home := t.TempDir()
	userHome := t.TempDir()
	t.Setenv("HOME", userHome)
	project := t.TempDir()
	initFakeCheckout(t, project)
	checkout, inRepo := groups.Locate(project)
	if !inRepo {
		t.Fatal("expected a fake checkout")
	}
	project = checkout.Root
	writeEnabledAttnSettings(t, home)
	if _, err := agenthooks.InitHooks(agenthooks.InitOptions{
		Agent: agenthooks.AgentClaude, BaseDir: userHome, Scope: agenthooks.ScopeGlobal, Binary: "oberth",
	}); err != nil {
		t.Fatalf("hooks install: %v", err)
	}
	out := attnStatusText(t, home, project)
	if !strings.Contains(out, "oberth hooks enabled (claude)") {
		t.Fatalf("missing hooks line in:\n%s", out)
	}
	if strings.Contains(out, "hooks install --agent detected") {
		t.Fatalf("must not suggest hooks install when already wired:\n%s", out)
	}
}

func TestAttnStatusDeliveryJSONUsesNoteCounts(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", t.TempDir())
	project := t.TempDir()
	initFakeCheckout(t, project)
	checkout, inRepo := groups.Locate(project)
	if !inRepo {
		t.Fatal("expected a fake checkout")
	}
	project = checkout.Root
	writeEnabledAttnSettings(t, home)
	publishNotes(t, home, project, "rev-1")

	resetAttnStatusFlags(t)
	t.Setenv("BERTH_HOME", home)
	rootCmd.SetArgs([]string{"attn", "status", "--json", "--project", project})
	var err error
	raw := captureStdout(t, func() { err = rootCmd.Execute() })
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal([]byte(raw), &doc); err != nil {
		t.Fatal(err)
	}
	delivery, _ := doc["delivery"].(map[string]any)
	if delivery["delivered"] != float64(0) || delivery["undelivered"] != float64(1) {
		t.Fatalf("delivery = %v", delivery)
	}
}
