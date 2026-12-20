package cmd

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sheathedsharp/option-berth/engine/internal/agenthooks"
	"github.com/sheathedsharp/option-berth/engine/internal/skill"
	"github.com/spf13/cobra"
)

func resetHooksFlags(t *testing.T) {
	t.Helper()
	reset := func() {
		hooksAgent = "detected"
		hooksGlobal = true
		hooksDir = ""
		hooksBinary = "oberth"
		hooksNoMCP = false
		hooksMCPOnly = false
		hooksNoSkill = false
		hooksDryRun = false
		hooksJSON = false

		hooksRemoveAgent = "all"
		hooksRemoveGlobal = true
		hooksRemoveDir = ""
		hooksRemoveDryRun = false
		hooksRemoveJSON = false

		hooksStatusDir = ""
		hooksStatusBinary = "oberth"
		hooksStatusJSON = false

		jsonMode = false
	}
	reset()
	t.Cleanup(reset)
}

func TestHooksCLIInstallsStatusRemovesAndPreservesSymlink(t *testing.T) {
	resetHooksFlags(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	var out, errOut bytes.Buffer
	cmd := &cobra.Command{Use: "install"}
	cmd.SetOut(&out)
	cmd.SetErr(&errOut)
	hooksAgent = "claude"
	hooksGlobal = true

	// 1. Install hooks + MCP + bundled skill for claude.
	if err := runHooksInstall(cmd, nil); err != nil {
		t.Fatalf("runHooksInstall: %v", err)
	}
	skillPath := agenthooks.SkillPath(agenthooks.AgentClaude, home, agenthooks.ScopeGlobal)
	if !strings.Contains(out.String(), ".claude/skills/option-berth") {
		t.Fatalf("expected skill path in stdout, got:\n%s", out.String())
	}
	if !skill.Installed(skillPath) {
		t.Fatalf("expected skill installed at %s", skillPath)
	}

	// 2. `oberth hooks status` shows the aligned status table with synced skill.
	out.Reset()
	statusCmd := &cobra.Command{Use: "status"}
	statusCmd.SetOut(&out)
	if err := runHooksStatus(statusCmd, nil); err != nil {
		t.Fatalf("runHooksStatus: %v", err)
	}
	if !strings.Contains(out.String(), "✔ synced") || !strings.Contains(out.String(), "AGENT") {
		t.Fatalf("expected aligned status table with synced skill, got:\n%s", out.String())
	}

	// 3. `oberth hooks remove` removes managed skill and reports its path.
	out.Reset()
	removeCmd := &cobra.Command{Use: "remove"}
	removeCmd.SetOut(&out)
	hooksRemoveAgent = "claude"
	hooksRemoveGlobal = true
	if err := runHooksRemove(removeCmd, nil); err != nil {
		t.Fatalf("runHooksRemove: %v", err)
	}
	if !strings.Contains(out.String(), ".claude/skills/option-berth") {
		t.Fatalf("expected skill path in remove output, got:\n%s", out.String())
	}
	if skill.Installed(skillPath) {
		t.Fatalf("expected managed skill removed at %s", skillPath)
	}

	// 4. Live symlink at skillPath is preserved and reported explicitly.
	symlinkTarget := filepath.Join(t.TempDir(), "custom-skill")
	if err := os.MkdirAll(symlinkTarget, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(symlinkTarget, "SKILL.md"), []byte("---\nname: option-berth\n---\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(skillPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(symlinkTarget, skillPath); err != nil {
		t.Skipf("symlink unsupported in environment: %v", err)
	}

	out.Reset()
	if err := runHooksInstall(cmd, nil); err != nil {
		t.Fatalf("runHooksInstall with symlink: %v", err)
	}
	if !strings.Contains(out.String(), "(symlink kept)") || !strings.Contains(out.String(), ".claude/skills/option-berth") {
		t.Fatalf("expected preserved symlink notice, got:\n%s", out.String())
	}
}
