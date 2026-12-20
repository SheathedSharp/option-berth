package doctor

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func unifiedHooksJSON() string {
	return `{
  "hooks": {
    "PostToolUse": [{"hooks":[{"type":"command","command":"oberth hook post-tool","timeout":5}]}],
    "Stop": [{"hooks":[{"type":"command","command":"oberth hook stop","timeout":5}]}]
  }
}`
}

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
	if !strings.Contains(row.Fix, "oberth hooks install") {
		t.Fatalf("fix = %q", row.Fix)
	}
}

func TestClaudeHooksIgnoresSettingsLocal(t *testing.T) {
	env := integrationProject(t)
	local := filepath.Join(env.Project, ".claude", "settings.local.json")
	if err := os.MkdirAll(filepath.Dir(local), 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, local, `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"oberth hook stop"}]}]}}`)
	row := run(t, env, checkClaudeHooks)
	wantStatus(t, row, StatusWarn)
	if !strings.Contains(row.Summary, "Claude hooks are not enabled") {
		t.Fatalf("summary = %q, local-only hooks must not count", row.Summary)
	}
}

func TestClaudeHooksOKWhenSettingsJSONEnablesUnifiedHooks(t *testing.T) {
	env := integrationProject(t)
	path := filepath.Join(env.Project, ".claude", "settings.json")
	write(t, path, unifiedHooksJSON())
	row := run(t, env, checkClaudeHooks)
	wantStatus(t, row, StatusOK)
	if !strings.Contains(row.Detail, path) {
		t.Fatalf("detail = %q, want the settings.json path", row.Detail)
	}
}

func TestClaudeHooksWarnsWhenOnlyOneUnifiedHookIsPresent(t *testing.T) {
	env := integrationProject(t)
	write(t, filepath.Join(env.Project, ".claude", "settings.json"), `{
  "hooks": {
    "PostToolUse": [{"hooks":[{"type":"command","command":"oberth hook post-tool","timeout":5}]}]
  }
}`)
	row := run(t, env, checkClaudeHooks)
	wantStatus(t, row, StatusWarn)
	if !strings.Contains(row.Summary, "incomplete") {
		t.Fatalf("summary = %q", row.Summary)
	}
	if !strings.Contains(row.Fix, "oberth hooks install") {
		t.Fatalf("fix = %q", row.Fix)
	}
}

func TestClaudeHooksDoesNotCreateSettings(t *testing.T) {
	env := integrationProject(t)
	_ = run(t, env, checkClaudeHooks)
	if _, err := os.Stat(filepath.Join(env.Project, ".claude", "settings.json")); !os.IsNotExist(err) {
		t.Fatal("the check created settings.json")
	}
}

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
	if !strings.Contains(row.Fix, "oberth hooks install") {
		t.Fatalf("fix = %q", row.Fix)
	}
}

func TestCodexHooksIgnoreClaudeSettings(t *testing.T) {
	env := integrationProject(t)
	write(t, filepath.Join(env.Project, ".claude", "settings.json"), unifiedHooksJSON())
	row := run(t, env, checkCodexHooks)
	wantStatus(t, row, StatusWarn)
	if !strings.Contains(row.Summary, "Codex hooks are not enabled") {
		t.Fatalf("summary = %q, Claude settings must not satisfy the Codex row", row.Summary)
	}
}

func TestCodexHooksOKWhenHooksJSONEnablesUnifiedHooks(t *testing.T) {
	env := integrationProject(t)
	path := write(t, filepath.Join(env.Project, ".codex", "hooks.json"), unifiedHooksJSON())
	row := run(t, env, checkCodexHooks)
	wantStatus(t, row, StatusOK)
	if !strings.Contains(row.Detail, path) {
		t.Fatalf("detail = %q, want the hooks.json path", row.Detail)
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
	write(t, filepath.Join(linked, ".codex", "hooks.json"), unifiedHooksJSON())
	env := fakeEnv(t)
	env.Project = linked
	row := run(t, env, checkCodexHooks)
	wantStatus(t, row, StatusWarn)
	if !strings.Contains(row.Summary, "linked git worktree") {
		t.Fatalf("summary = %q", row.Summary)
	}
	if !strings.Contains(row.Fix, "oberth hooks install") {
		t.Fatalf("fix = %q", row.Fix)
	}
}

func TestCodexHooksOKWhenPrimaryHasUnifiedHooks(t *testing.T) {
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
	write(t, filepath.Join(main, ".codex", "hooks.json"), unifiedHooksJSON())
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
	primaryPath := write(t, filepath.Join(main, ".codex", "hooks.json"), unifiedHooksJSON())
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
}

func TestClaudeAndCodexHooksOKWhenGlobalUnifiedHooksInstalled(t *testing.T) {
	env := integrationProject(t)
	env.Home = t.TempDir()
	write(t, filepath.Join(env.Home, ".claude", "settings.json"), unifiedHooksJSON())
	write(t, filepath.Join(env.Home, ".codex", "hooks.json"), unifiedHooksJSON())
	claudeRow := run(t, env, checkClaudeHooks)
	wantStatus(t, claudeRow, StatusOK)
	codexRow := run(t, env, checkCodexHooks)
	wantStatus(t, codexRow, StatusOK)
}

func TestClaudeHooksRejectsPermissionAllowListWithBothCommandsAndAcceptsQuotedBinary(t *testing.T) {
	env := integrationProject(t)
	write(t, filepath.Join(env.Project, ".claude", "settings.json"), `{
  "permissions": {
    "allow": ["Bash(oberth hook post-tool:*)", "Bash(oberth hook stop:*)"]
  }
}`)
	row := run(t, env, checkClaudeHooks)
	wantStatus(t, row, StatusWarn)

	write(t, filepath.Join(env.Project, ".claude", "settings.json"), `{
  "hooks": {
    "PostToolUse": [{"hooks":[{"type":"command","command":"'/Users/alice/my tools/oberth' hook post-tool","timeout":5}]}],
    "Stop": [{"hooks":[{"type":"command","command":"'/Users/alice/my tools/oberth' hook stop","timeout":5}]}]
  }
}`)
	row = run(t, env, checkClaudeHooks)
	wantStatus(t, row, StatusOK)
}
