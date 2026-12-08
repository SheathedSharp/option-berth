package doctor

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestClaudeHooksSkipsWhenNoManifestApplies(t *testing.T) {
	env := fakeEnv(t)
	env.Project = t.TempDir()
	row := run(t, env, checkClaudeHooks)
	wantStatus(t, row, StatusSkip)
	if !strings.Contains(row.Summary, "no oberth.yaml") {
		t.Fatalf("summary = %q", row.Summary)
	}
}

func TestClaudeHooksWarnsWhenSettingsJSONIsMissing(t *testing.T) {
	env := integrationProject(t)
	row := run(t, env, checkClaudeHooks)
	wantStatus(t, row, StatusWarn)
	if !strings.Contains(row.Summary, "Claude hooks are not enabled") {
		t.Fatalf("summary = %q", row.Summary)
	}
	if !strings.Contains(row.Detail, "settings.json") {
		t.Fatalf("detail = %q", row.Detail)
	}
	if strings.Contains(row.Detail, "settings.local.json") {
		t.Fatalf("detail mentioned settings.local.json: %q", row.Detail)
	}
	if !strings.Contains(row.Fix, "init-hooks") {
		t.Fatalf("fix = %q", row.Fix)
	}
}

func TestClaudeHooksIgnoresSettingsLocal(t *testing.T) {
	env := integrationProject(t)
	local := filepath.Join(env.Project, ".claude", "settings.local.json")
	if err := os.MkdirAll(filepath.Dir(local), 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, local, `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"oberth agent claude-hook --project ."}]}]}}`)
	row := run(t, env, checkClaudeHooks)
	wantStatus(t, row, StatusWarn)
	if !strings.Contains(row.Summary, "Claude hooks are not enabled") {
		t.Fatalf("summary = %q, local-only hooks must not count", row.Summary)
	}
}

func TestClaudeHooksOKWhenSettingsJSONEnablesTheCommand(t *testing.T) {
	env := integrationProject(t)
	path := filepath.Join(env.Project, ".claude", "settings.json")
	write(t, path, `{
  "hooks": {
    "UserPromptSubmit": [{"hooks":[{"type":"command","command":"oberth agent claude-hook --project /tmp/demo","timeout":20}]}]
  }
}`)
	row := run(t, env, checkClaudeHooks)
	wantStatus(t, row, StatusOK)
	if !strings.Contains(row.Detail, path) {
		t.Fatalf("detail = %q, want the settings.json path", row.Detail)
	}
}

func TestClaudeHooksDoesNotCreateSettings(t *testing.T) {
	env := integrationProject(t)
	_ = run(t, env, checkClaudeHooks)
	if _, err := os.Stat(filepath.Join(env.Project, ".claude", "settings.json")); !os.IsNotExist(err) {
		t.Fatal("the check created settings.json")
	}
	if _, err := os.Stat(filepath.Join(env.Project, ".claude", "settings.local.json")); !os.IsNotExist(err) {
		t.Fatal("the check created settings.local.json")
	}
}

func TestClaudeHooksWarnsWhenHookTimeoutIsShorterThanTheCommandBudget(t *testing.T) {
	env := integrationProject(t)
	path := filepath.Join(env.Project, ".claude", "settings.json")
	write(t, path, `{
  "hooks": {
    "Stop": [{"hooks":[{"type":"command","command":"oberth agent claude-hook --project /tmp/demo --lease 10m","timeout":10}]}]
  }
}`)
	row := run(t, env, checkClaudeHooks)
	wantStatus(t, row, StatusWarn)
	if !strings.Contains(row.Summary, "hook budget is too short") {
		t.Fatalf("summary = %q", row.Summary)
	}
	if !strings.Contains(row.Detail, path) || !strings.Contains(row.Detail, "Stop timeout is 10s") {
		t.Fatalf("detail = %q", row.Detail)
	}
	if !strings.Contains(row.Fix, "init-hooks") || !strings.Contains(row.Fix, "timeout at 20") {
		t.Fatalf("fix = %q", row.Fix)
	}
}

func TestClaudeHooksWarnsWhenLeaseIsShorterThanTheCommandBudget(t *testing.T) {
	env := integrationProject(t)
	write(t, filepath.Join(env.Project, ".claude", "settings.json"), `{
  "hooks": {
    "Stop": [{"hooks":[{"type":"command","command":"'/usr/bin/oberth' 'agent' 'claude-hook' '--project' '/tmp/demo' '--lease' '10s'","timeout":20}]}]
  }
}`)
	row := run(t, env, checkClaudeHooks)
	wantStatus(t, row, StatusWarn)
	if !strings.Contains(row.Detail, "Stop --lease is 10s") {
		t.Fatalf("detail = %q", row.Detail)
	}
	if strings.Contains(row.Detail, "timeout is") {
		t.Fatalf("timeout 20 should not be reported as short: %q", row.Detail)
	}
}

func TestClaudeHooksOKWhenTimeoutIsOmitted(t *testing.T) {
	env := integrationProject(t)
	write(t, filepath.Join(env.Project, ".claude", "settings.json"), `{
  "hooks": {
    "UserPromptSubmit": [{"hooks":[{"type":"command","command":"oberth agent claude-hook --project /tmp/demo --lease 10m0s"}]}],
    "Stop": [{"hooks":[{"type":"command","command":"oberth agent claude-hook --project /tmp/demo --lease 10m0s"}]}]
  }
}`)
	row := run(t, env, checkClaudeHooks)
	wantStatus(t, row, StatusOK)
	if strings.Contains(row.Summary, "too short") || strings.Contains(row.Detail, "no timeout") {
		t.Fatalf("omitted timeout must not be treated as a short budget: summary=%q detail=%q", row.Summary, row.Detail)
	}
}

func TestClaudeHooksWarnsForShortLeaseEvenWhenTimeoutIsOmitted(t *testing.T) {
	env := integrationProject(t)
	write(t, filepath.Join(env.Project, ".claude", "settings.json"), `{
  "hooks": {
    "Stop": [{"hooks":[{"type":"command","command":"oberth agent claude-hook --project /tmp/demo --lease 10s"}]}]
  }
}`)
	row := run(t, env, checkClaudeHooks)
	wantStatus(t, row, StatusWarn)
	if !strings.Contains(row.Detail, "Stop --lease is 10s") {
		t.Fatalf("detail = %q", row.Detail)
	}
	if strings.Contains(row.Detail, "no timeout") {
		t.Fatalf("omitted timeout must not be reported as a short budget: %q", row.Detail)
	}
}

func TestClaudeHooksStillOKWithSufficientTimeoutAndDefaultLease(t *testing.T) {
	env := integrationProject(t)
	write(t, filepath.Join(env.Project, ".claude", "settings.json"), `{
  "hooks": {
    "Stop": [{"hooks":[{"type":"command","command":"oberth agent claude-hook --project /tmp/demo --lease 10m0s","timeout":20}]}]
  }
}`)
	row := run(t, env, checkClaudeHooks)
	wantStatus(t, row, StatusOK)
}

// -------------------------------------------------------------- Codex hooks ---

func TestCodexHooksSkipsWhenNoManifestApplies(t *testing.T) {
	env := fakeEnv(t)
	env.Project = t.TempDir()
	row := run(t, env, checkCodexHooks)
	wantStatus(t, row, StatusSkip)
	if !strings.Contains(row.Summary, "no oberth.yaml") {
		t.Fatalf("summary = %q", row.Summary)
	}
}

func TestCodexHooksWarnsWhenHooksJSONIsMissing(t *testing.T) {
	env := integrationProject(t)
	row := run(t, env, checkCodexHooks)
	wantStatus(t, row, StatusWarn)
	if !strings.Contains(row.Summary, "Codex hooks are not enabled") {
		t.Fatalf("summary = %q", row.Summary)
	}
	if !strings.Contains(row.Detail, ".codex") || !strings.Contains(row.Detail, "hooks.json") {
		t.Fatalf("detail = %q", row.Detail)
	}
	if !strings.Contains(row.Fix, "init-hooks") {
		t.Fatalf("fix = %q", row.Fix)
	}
}

func TestCodexHooksIgnoreClaudeSettings(t *testing.T) {
	env := integrationProject(t)
	write(t, filepath.Join(env.Project, ".claude", "settings.json"), `{
  "hooks": {
    "Stop": [{"hooks":[{"type":"command","command":"oberth agent claude-hook --project /tmp/demo","timeout":20}]}]
  }
}`)
	row := run(t, env, checkCodexHooks)
	wantStatus(t, row, StatusWarn)
	if !strings.Contains(row.Summary, "Codex hooks are not enabled") {
		t.Fatalf("summary = %q, Claude settings must not satisfy the Codex row", row.Summary)
	}
}

func TestCodexHooksOKWhenHooksJSONEnablesTheCommand(t *testing.T) {
	env := integrationProject(t)
	path := write(t, filepath.Join(env.Project, ".codex", "hooks.json"), codexHooksPrintConfigFixture())
	row := run(t, env, checkCodexHooks)
	wantStatus(t, row, StatusOK)
	if !strings.Contains(row.Detail, path) {
		t.Fatalf("detail = %q, want the hooks.json path", row.Detail)
	}
}

func codexHooksPrintConfigFixture() string {
	return `{
  "hooks": {
    "UserPromptSubmit": [{"hooks":[{"type":"command","command":"oberth agent codex-hook --project /tmp/demo","timeout":20,"onFailure":"block"}]}],
    "PostToolUse": [{"hooks":[{"type":"command","command":"oberth agent codex-hook --project /tmp/demo","timeout":20}]}],
    "Stop": [{"hooks":[{"type":"command","command":"oberth agent codex-hook --project /tmp/demo","timeout":20}]}],
    "Interrupt": [{"hooks":[{"type":"command","command":"oberth agent codex-hook --project /tmp/demo","timeout":3}]}],
    "SessionEnd": [{"hooks":[{"type":"command","command":"oberth agent codex-hook --project /tmp/demo","timeout":3}]}]
  }
}`
}

func TestCodexHooksDoNotCreateTheFile(t *testing.T) {
	env := integrationProject(t)
	_ = run(t, env, checkCodexHooks)
	if _, err := os.Stat(filepath.Join(env.Project, ".codex", "hooks.json")); !os.IsNotExist(err) {
		t.Fatal("the check created .codex/hooks.json")
	}
}

func TestCodexHooksWarnWhenTheHookBudgetIsTooShort(t *testing.T) {
	cases := []struct {
		name  string
		event string
		entry string
		want  string
	}{
		{name: "stop timeout", event: "Stop", entry: `"command":"oberth agent codex-hook --project /tmp/demo --lease 10m","timeout":10`, want: "Stop timeout is 10s"},
		{name: "interrupt timeout", event: "Interrupt", entry: `"command":"oberth agent codex-hook --project /tmp/demo","timeout":2`, want: "Interrupt timeout is 2s"},
		{name: "lease", event: "Stop", entry: `"command":"'/usr/bin/oberth' 'agent' 'codex-hook' '--project' '/tmp/demo' '--lease' '10s'","timeout":20`, want: "Stop --lease is 10s"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := integrationProject(t)
			path := write(t, filepath.Join(env.Project, ".codex", "hooks.json"), `{
  "hooks": {
    "`+tc.event+`": [{"hooks":[{"type":"command",`+tc.entry+`}]}]
  }
}`)
			row := run(t, env, checkCodexHooks)
			wantStatus(t, row, StatusWarn)
			if !strings.Contains(row.Summary, "hook budget is too short") {
				t.Fatalf("summary = %q", row.Summary)
			}
			if !strings.Contains(row.Detail, path) || !strings.Contains(row.Detail, tc.want) {
				t.Fatalf("detail = %q, want %q", row.Detail, tc.want)
			}
		})
	}
}

func initGitRepo(t *testing.T, dir string) {
	t.Helper()
	if out, err := exec.Command("git", "init", "-q", dir).CombinedOutput(); err != nil {
		t.Fatalf("git init: %s %v", out, err)
	}
	if out, err := exec.Command("git", "-C", dir,
		"-c", "user.name=test", "-c", "user.email=test@example.invalid",
		"commit", "--allow-empty", "-qm", "init").CombinedOutput(); err != nil {
		t.Fatalf("git commit: %s %v", out, err)
	}
}

func TestCodexHooksWarnWhenHooksOnlyInLinkedWorktree(t *testing.T) {
	main := t.TempDir()
	initGitRepo(t, main)
	linked := filepath.Join(t.TempDir(), "linked")
	if out, err := exec.Command("git", "-C", main, "worktree", "add", "-b", "feat", linked).CombinedOutput(); err != nil {
		t.Fatalf("worktree add: %s %v", out, err)
	}
	write(t, filepath.Join(linked, "oberth.yaml"), "name: demo\nservices: []\n")
	write(t, filepath.Join(linked, ".codex", "hooks.json"), `{
  "hooks": {
    "UserPromptSubmit": [{"hooks":[{"type":"command","command":"oberth agent codex-hook --project /tmp/demo","timeout":20,"onFailure":"block"}]}]
  }
}`)
	env := fakeEnv(t)
	env.Project = linked
	row := run(t, env, checkCodexHooks)
	wantStatus(t, row, StatusWarn)
	if !strings.Contains(row.Summary, "linked git worktree") {
		t.Fatalf("summary = %q", row.Summary)
	}
	if !strings.Contains(row.Fix, "--allow-linked-worktrees") {
		t.Fatalf("fix = %q", row.Fix)
	}
}

func TestCodexHooksOKWhenPrimaryEnablesAllowLinked(t *testing.T) {
	main := t.TempDir()
	initGitRepo(t, main)
	linked := filepath.Join(t.TempDir(), "linked")
	if out, err := exec.Command("git", "-C", main, "worktree", "add", "-b", "feat", linked).CombinedOutput(); err != nil {
		t.Fatalf("worktree add: %s %v", out, err)
	}
	write(t, filepath.Join(linked, "oberth.yaml"), "name: demo\nservices: []\n")
	if err := os.Mkdir(filepath.Join(linked, ".codex"), 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(main, ".codex", "hooks.json"), `{
  "hooks": {
    "UserPromptSubmit": [{"hooks":[{"type":"command","command":"oberth agent codex-hook --project /tmp/main --allow-linked-worktrees --lease 10m","timeout":20,"onFailure":"block"}]}]
  }
}`)
	env := fakeEnv(t)
	env.Project = linked
	row := run(t, env, checkCodexHooks)
	wantStatus(t, row, StatusOK)
	if !strings.Contains(row.Summary, "primary checkout") {
		t.Fatalf("summary = %q", row.Summary)
	}
}

func TestCodexHooksWarnWhenLinkedWorktreeMissingDotCodexDir(t *testing.T) {
	main := t.TempDir()
	initGitRepo(t, main)
	linked := filepath.Join(t.TempDir(), "linked")
	if out, err := exec.Command("git", "-C", main, "worktree", "add", "-b", "feat", linked).CombinedOutput(); err != nil {
		t.Fatalf("worktree add: %s %v", out, err)
	}
	write(t, filepath.Join(linked, "oberth.yaml"), "name: demo\nservices: []\n")
	primaryPath := write(t, filepath.Join(main, ".codex", "hooks.json"), `{
  "hooks": {
    "UserPromptSubmit": [{"hooks":[{"type":"command","command":"oberth agent codex-hook --project /tmp/main --allow-linked-worktrees --lease 10m","timeout":20,"onFailure":"block"}]}]
  }
}`)
	env := fakeEnv(t)
	env.Project = linked
	row := run(t, env, checkCodexHooks)
	wantStatus(t, row, StatusWarn)
	if !strings.Contains(row.Summary, ".codex directory in this linked worktree") {
		t.Fatalf("summary = %q", row.Summary)
	}
	if !strings.Contains(row.Detail, filepath.Join(linked, ".codex")) || !strings.Contains(row.Detail, primaryPath) {
		t.Fatalf("detail = %q", row.Detail)
	}
	if !strings.Contains(row.Fix, "mkdir -p") {
		t.Fatalf("fix = %q", row.Fix)
	}
	if _, err := os.Stat(filepath.Join(linked, ".codex")); !os.IsNotExist(err) {
		t.Fatal("the check created .codex in the linked worktree")
	}
}

func TestSplitHookCommandReadsQuotedLease(t *testing.T) {
	tokens := splitHookCommand("'/usr/bin/oberth' 'agent' 'claude-hook' '--lease' '10s'")
	lease, ok := hookCommandLease(strings.Join([]string{
		"'/usr/bin/oberth'", "'agent'", "'claude-hook'", "'--lease'", "'10s'",
	}, " "))
	if !ok || lease != 10*time.Second {
		t.Fatalf("quoted lease = %v %v, tokens=%v", lease, ok, tokens)
	}
	lease, ok = hookCommandLease("oberth agent claude-hook --lease=15s")
	if !ok || lease != 15*time.Second {
		t.Fatalf("--lease= form = %v %v", lease, ok)
	}
}

func TestClaudeAndCodexHooksOKWhenGlobalInitHooksInstalled(t *testing.T) {
	env := integrationProject(t)
	env.Home = t.TempDir()
	write(t, filepath.Join(env.Home, ".claude", "settings.json"), `{
  "hooks": {"PostToolUse": [{"hooks": [{"type": "command", "command": "oberth hook post-tool", "timeout": 5}]}]}
}`)
	write(t, filepath.Join(env.Home, ".codex", "hooks.json"), `{
  "hooks": {"PostToolUse": [{"hooks": [{"type": "command", "command": "oberth hook post-tool", "timeout": 5}]}]}
}`)
	claudeRow := run(t, env, checkClaudeHooks)
	wantStatus(t, claudeRow, StatusOK)
	codexRow := run(t, env, checkCodexHooks)
	wantStatus(t, codexRow, StatusOK)
}
