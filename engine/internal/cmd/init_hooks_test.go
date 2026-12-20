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

func resetInitHooksFlags(t *testing.T) {
	t.Helper()
	reset := func() {
		initHooksAgent = "detected"
		initHooksGlobal = true
		initHooksDir = ""
		initHooksBinary = "oberth"
		initHooksNoMCP = false
		initHooksMCPOnly = false
		initHooksNoSkill = false
		initHooksDryRun = false
		initHooksStatus = false
		initHooksJSON = false

		uninitHooksAgent = "all"
		uninitHooksGlobal = true
		uninitHooksDir = ""
		uninitHooksDryRun = false
		uninitHooksJSON = false
		jsonMode = false
	}
	reset()
	t.Cleanup(reset)
}

func TestInitHooksCLIInstallsAndReportsSkillAndSymlink(t *testing.T) {
	resetInitHooksFlags(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	// 1. Install hooks + MCP + bundled skill for claude.
	var out, errOut bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&out)
	cmd.SetErr(&errOut)
	initHooksAgent = "claude"
	initHooksGlobal = true
	initHooksDir = ""
	initHooksNoSkill = false
	initHooksMCPOnly = false
	initHooksNoMCP = false
	initHooksDryRun = false
	initHooksStatus = false
	initHooksJSON = false

	if err := runInitHooks(cmd, nil); err != nil {
		t.Fatalf("runInitHooks: %v", err)
	}
	skillPath := agenthooks.SkillPath(agenthooks.AgentClaude, home, agenthooks.ScopeGlobal)
	if !strings.Contains(out.String(), ".claude/skills/option-berth") {
		t.Fatalf("expected skill path in stdout, got:\n%s", out.String())
	}
	if !skill.Installed(skillPath) {
		t.Fatalf("expected skill installed at %s", skillPath)
	}

	// 2. Status output shows the readable table with synced skill.
	out.Reset()
	initHooksStatus = true
	if err := runInitHooks(cmd, nil); err != nil {
		t.Fatalf("runInitHooks --status: %v", err)
	}
	if !strings.Contains(out.String(), "✔ synced") || !strings.Contains(out.String(), "AGENT") {
		t.Fatalf("expected aligned status table with synced skill, got:\n%s", out.String())
	}
	initHooksStatus = false

	// 3. Uninit removes managed skill and reports its path.
	out.Reset()
	uninitHooksAgent = "claude"
	uninitHooksGlobal = true
	uninitHooksDir = ""
	uninitHooksDryRun = false
	uninitHooksJSON = false
	if err := runUninitHooks(cmd, nil); err != nil {
		t.Fatalf("runUninitHooks: %v", err)
	}
	if !strings.Contains(out.String(), ".claude/skills/option-berth") {
		t.Fatalf("expected skill path in uninit output, got:\n%s", out.String())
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
	if err := runInitHooks(cmd, nil); err != nil {
		t.Fatalf("runInitHooks with symlink: %v", err)
	}
	if !strings.Contains(out.String(), "(symlink kept)") || !strings.Contains(out.String(), ".claude/skills/option-berth") {
		t.Fatalf("expected preserved symlink notice, got:\n%s", out.String())
	}
}
