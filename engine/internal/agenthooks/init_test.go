package agenthooks

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sheathedsharp/option-berth/engine/internal/skill"
)

func TestAllSevenAgentsInitIdempotentProbeAndUninit(t *testing.T) {
	for _, scope := range []Scope{ScopeGlobal, ScopeRepo} {
		for _, agent := range AllAgents {
			t.Run(agent.Slug()+"-"+scopeName(scope), func(t *testing.T) {
				dir := t.TempDir()
				wt := ""
				if scope == ScopeRepo {
					wt = dir
				}
				r1, err := InitHooks(InitOptions{
					Agent:    agent,
					BaseDir:  dir,
					Scope:    scope,
					Binary:   "oberth",
					Worktree: wt,
				})
				if err != nil {
					t.Fatalf("first init: %v", err)
				}
				if !r1.Changed || !r1.HookChanged || !r1.MCPChanged || !r1.SkillChanged {
					t.Fatalf("first init want all changed: %+v", r1)
				}
				if r1.SkillPath == "" {
					t.Fatalf("first init did not report a skill path: %+v", r1)
				}
				if _, err := os.Stat(filepath.Join(r1.SkillPath, skill.ManagedMarker)); err != nil {
					t.Fatalf("managed skill marker missing: %v", err)
				}
				// Dry-run after install must report no changes needed.
				dry, err := InitHooks(InitOptions{
					Agent:    agent,
					BaseDir:  dir,
					Scope:    scope,
					Binary:   "oberth",
					Worktree: wt,
					DryRun:   true,
				})
				if err != nil || dry.Changed || dry.SkillChanged {
					t.Fatalf("dry-run after install: %+v err=%v", dry, err)
				}
				// Second real install must be byte-identical / no-op.
				hookBefore, _ := os.ReadFile(r1.HookPath)
				mcpBefore, _ := os.ReadFile(r1.MCPPath)
				skillBefore, _ := os.ReadFile(filepath.Join(r1.SkillPath, "SKILL.md"))
				r2, err := InitHooks(InitOptions{
					Agent:    agent,
					BaseDir:  dir,
					Scope:    scope,
					Binary:   "oberth",
					Worktree: wt,
				})
				if err != nil || r2.Changed {
					t.Fatalf("second init should be unchanged: %+v err=%v", r2, err)
				}
				hookAfter, _ := os.ReadFile(r1.HookPath)
				mcpAfter, _ := os.ReadFile(r1.MCPPath)
				skillAfter, _ := os.ReadFile(filepath.Join(r1.SkillPath, "SKILL.md"))
				if string(hookBefore) != string(hookAfter) || string(mcpBefore) != string(mcpAfter) ||
					string(skillBefore) != string(skillAfter) {
					t.Fatal("second init mutated files")
				}

				// Probe must see the installed agent in the matching scope.
				var homeDir, repoDir string
				if scope == ScopeGlobal {
					homeDir = dir
				} else {
					repoDir = dir
				}
				probes := ProbeAgents(homeDir, repoDir, "oberth")
				var found *AgentProbeInfo
				for i := range probes {
					if probes[i].Agent == agent {
						found = &probes[i]
						break
					}
				}
				if found == nil {
					t.Fatalf("probe missing %s", agent.Slug())
				}
				if scope == ScopeGlobal {
					if !found.DetectedGlobal || !found.HookConfiguredGlobal || !found.SkillConfiguredGlobal {
						t.Fatalf("global probe = %+v", found)
					}
					if found.SkillPathGlobal != r1.SkillPath {
						t.Fatalf("global skill path = %q, want %q", found.SkillPathGlobal, r1.SkillPath)
					}
				} else {
					if !found.DetectedRepo || !found.HookConfiguredRepo || !found.SkillConfiguredRepo {
						t.Fatalf("repo probe = %+v", found)
					}
					if found.SkillPathRepo != r1.SkillPath {
						t.Fatalf("repo skill path = %q, want %q", found.SkillPathRepo, r1.SkillPath)
					}
				}
				if scope == ScopeGlobal && !found.MCPConfigured {
					t.Fatalf("global mcp not detected: %+v", found)
				}

				// Dry-run uninit must report changes without modifying disk.
				uDry, err := UninitHooks(agent, dir, true)
				if err != nil || !uDry.HookChanged || !uDry.MCPChanged || !uDry.SkillChanged {
					t.Fatalf("dry-run uninit = %+v err=%v", uDry, err)
				}
				if _, err := os.Stat(r1.SkillPath); err != nil {
					t.Fatalf("dry-run uninit removed the skill: %v", err)
				}
				// Real uninit must remove everything cleanly, and second uninit is no-op.
				u1, err := UninitHooks(agent, dir, false)
				if err != nil || !u1.HookChanged || !u1.MCPChanged || !u1.SkillChanged {
					t.Fatalf("first uninit = %+v err=%v", u1, err)
				}
				if _, err := os.Stat(r1.SkillPath); !os.IsNotExist(err) {
					t.Fatalf("managed skill remains after uninit: %v", err)
				}
				u2, err := UninitHooks(agent, dir, false)
				if err != nil || u2.HookChanged || u2.MCPChanged || u2.SkillChanged {
					t.Fatalf("second uninit should be no-op: %+v err=%v", u2, err)
				}
			})
		}
	}
}

func scopeName(s Scope) string {
	if s == ScopeGlobal {
		return "global"
	}
	return "repo"
}

func TestClaudeInitPreservesUserEntries(t *testing.T) {
	dir := t.TempDir()
	custom := filepath.Join(dir, ".claude", "settings.json")
	if err := os.MkdirAll(filepath.Dir(custom), 0o755); err != nil {
		t.Fatal(err)
	}
	seed := `{"custom_key":1,"hooks":{"Stop":[{"hooks":[{"type":"command","command":"echo hi"}]}]}}`
	if err := os.WriteFile(custom, []byte(seed), 0o644); err != nil {
		t.Fatal(err)
	}
	r1, err := InitHooks(InitOptions{Agent: AgentClaude, BaseDir: dir, Scope: ScopeRepo, Binary: "oberth"})
	if err != nil || !r1.Changed {
		t.Fatalf("first init: %+v err=%v", r1, err)
	}
	before, err := os.ReadFile(custom)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(before), "custom_key") || !strings.Contains(string(before), "echo hi") {
		t.Fatalf("custom content lost: %s", before)
	}
	if _, err := UninitHooks(AgentClaude, dir, false); err != nil {
		t.Fatalf("uninit: %v", err)
	}
	after, _ := os.ReadFile(custom)
	if !strings.Contains(string(after), "custom_key") || !strings.Contains(string(after), "echo hi") {
		t.Fatalf("user entries removed on uninit: %s", after)
	}
	if strings.Contains(string(after), "oberth hook") {
		t.Fatalf("oberth hook remained after uninit: %s", after)
	}
}

func TestCodexTomlRealConfigTopLevelKeysMultilineAndSliceSafety(t *testing.T) {
	dir := t.TempDir()
	tomlPath := filepath.Join(dir, ".codex", "config.toml")
	if err := os.MkdirAll(filepath.Dir(tomlPath), 0o755); err != nil {
		t.Fatal(err)
	}
	// Real Codex config: UTF-8 BOM, top-level keys, multi-line array, [[array_table]],
	// comments, sibling option_berth_staging, and an existing shorter option_berth section.
	seed := "\uFEFF# user top note\n" +
		"model = \"deepseek-v4.1-flash\"\n" +
		"approval_policy = \"never\"\n\n" +
		"[mcp_servers.other]\n" +
		"command = \"other-mcp\"\n" +
		"args = [\n" +
		"  \"--flag\",\n" +
		"  \"value\",\n" +
		"]\n\n" +
		"[mcp_servers.option_berth]\n" +
		"command = \"old-oberth\"\n\n" +
		"[mcp_servers.option_berth_staging]\n" +
		"command = \"staging\"\n\n" +
		"[[profiles]]\n" +
		"name = \"fast\"\n"
	if err := os.WriteFile(tomlPath, []byte(seed), 0o644); err != nil {
		t.Fatal(err)
	}
	_, changed, err := installMCPConfig(AgentCodex, dir, ScopeRepo, "oberth", "/work/proj")
	if err != nil || !changed {
		t.Fatalf("install mcp on real codex toml: changed=%v err=%v", changed, err)
	}
	body, _ := os.ReadFile(tomlPath)
	text := string(body)
	for _, want := range []string{
		"# user top note",
		`model = "deepseek-v4.1-flash"`,
		`approval_policy = "never"`,
		`"--flag"`,
		`[mcp_servers.option_berth]`,
		`command = "oberth"`,
		`args = ["mcp","--worktree","/work/proj"]`,
		`env_vars = ["BERTH_HOME","BERTH_RUNTIME_SERVICE_SOCKET"]`,
		`[mcp_servers.option_berth_staging]`,
		`command = "staging"`,
		`[[profiles]]`,
		`name = "fast"`,
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("missing %q in:\n%s", want, text)
		}
	}
	_, again, err := installMCPConfig(AgentCodex, dir, ScopeRepo, "oberth", "/work/proj")
	if err != nil || again {
		t.Fatalf("idempotent install: changed=%v err=%v", again, err)
	}
	res, err := UninitHooks(AgentCodex, dir, false)
	if err != nil || !res.MCPChanged {
		t.Fatalf("uninit: %+v err=%v", res, err)
	}
	after, _ := os.ReadFile(tomlPath)
	afterText := string(after)
	if strings.Contains(afterText, "[mcp_servers.option_berth]\n") {
		t.Fatalf("oberth section remained:\n%s", afterText)
	}
	for _, want := range []string{`model = "deepseek-v4.1-flash"`, `[mcp_servers.option_berth_staging]`, `[[profiles]]`} {
		if !strings.Contains(afterText, want) {
			t.Fatalf("lost %q after uninit:\n%s", want, afterText)
		}
	}
}

func TestCodexTomlMCPUpgradesMissingEnvVars(t *testing.T) {
	dir := t.TempDir()
	tomlPath := filepath.Join(dir, ".codex", "config.toml")
	if err := os.MkdirAll(filepath.Dir(tomlPath), 0o755); err != nil {
		t.Fatal(err)
	}
	seed := `[mcp_servers.option_berth]
command = "oberth"
args = ["mcp","--worktree","/work/proj"]
`
	if err := os.WriteFile(tomlPath, []byte(seed), 0o644); err != nil {
		t.Fatal(err)
	}
	_, changed, err := installMCPConfig(AgentCodex, dir, ScopeRepo, "oberth", "/work/proj")
	if err != nil || !changed {
		t.Fatalf("upgrade env_vars: changed=%v err=%v", changed, err)
	}
	body, _ := os.ReadFile(tomlPath)
	if !strings.Contains(string(body), `env_vars = ["BERTH_HOME","BERTH_RUNTIME_SERVICE_SOCKET"]`) {
		t.Fatalf("missing env_vars after upgrade:\n%s", body)
	}
	_, again, err := installMCPConfig(AgentCodex, dir, ScopeRepo, "oberth", "/work/proj")
	if err != nil || again {
		t.Fatalf("idempotent after env_vars upgrade: changed=%v err=%v", again, err)
	}
}

func TestMalformedTomlAndDirectoryPathFailClosed(t *testing.T) {
	dir := t.TempDir()
	badToml := filepath.Join(dir, ".codex", "config.toml")
	if err := os.MkdirAll(filepath.Dir(badToml), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(badToml, []byte("[unclosed\nkey = 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := installMCPConfig(AgentCodex, dir, ScopeGlobal, "oberth", ""); err == nil {
		t.Fatal("expected malformed TOML to fail closed")
	}

	// Directory where JSON file is expected must fail closed, never panic.
	dirAsFile := filepath.Join(dir, ".claude", "settings.json")
	if err := os.MkdirAll(dirAsFile, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := InitHooks(InitOptions{Agent: AgentClaude, BaseDir: dir, Scope: ScopeGlobal, Binary: "oberth"}); err == nil {
		t.Fatal("expected directory at settings.json to fail closed")
	}
}

func TestAgyGlobalDetectionDoesNotFalseMatchDotAgents(t *testing.T) {
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, ".agents"), 0o755); err != nil {
		t.Fatal(err)
	}
	probes := ProbeAgents(home, "", "oberth")
	for _, p := range probes {
		if p.Agent == AgentAgy && p.DetectedGlobal {
			t.Fatalf("~/.agents must not trigger global AGY detection: %+v", p)
		}
	}
}

func TestNormalizeFormatAndOberthToolDetection(t *testing.T) {
	for _, ev := range []NormalizedEvent{
		{ToolName: "mcp__cursor__option-berth__oberth_inspect"},
		{ToolName: "mcp__option_berth__oberth_logs"},
		{ToolName: "oberth_up"},
		{Command: "oberth status --json"},
		{Command: "oberth runtime inspect --json"},
	} {
		if !IsOberthToolOrCommand(ev) {
			t.Fatalf("expected Oberth tool/command match for %+v", ev)
		}
	}
	if IsOberthToolOrCommand(NormalizedEvent{ToolName: "bash", Command: "go test ./..."}) {
		t.Fatal("go test must not match Oberth tool filter")
	}

	ev, err := NormalizeHookEvent([]byte(`{"conversation_id":"c1","workspacePaths":["/repo/a"],"hookEventName":"postToolUse","tool_input":{"command":"npm test"}}`), "")
	if err != nil {
		t.Fatalf("normalize: %v", err)
	}
	if ev.Host != HostCursor || ev.Cwd != "/repo/a" || ev.Command != "npm test" {
		t.Fatalf("normalized = %+v", ev)
	}

	for host, wantKey := range map[Host]string{
		HostClaude: "hookSpecificOutput",
		HostCodex:  "hookSpecificOutput",
		HostCursor: "additionalContext",
		HostGrok:   "additionalContext",
		HostAgy:    "additionalContext",
		HostPi:     "additionalContext",
		HostOmp:    "additionalContext",
	} {
		raw, err := FormatPostTool(host, "api crashed")
		if err != nil {
			t.Fatalf("FormatPostTool(%s): %v", host, err)
		}
		var doc map[string]any
		if err := json.Unmarshal(raw, &doc); err != nil || doc[wantKey] == nil {
			t.Fatalf("FormatPostTool(%s) = %s, want key %q", host, raw, wantKey)
		}
	}
	for host, wantKey := range map[Host]string{
		HostClaude: "decision",
		HostCodex:  "decision",
		HostAgy:    "decision",
		HostCursor: "followup_message",
		HostGrok:   "followup_message",
		HostPi:     "followup_message",
		HostOmp:    "followup_message",
	} {
		raw, err := FormatStop(host, "api still crashing")
		if err != nil {
			t.Fatalf("FormatStop(%s): %v", host, err)
		}
		var doc map[string]any
		if err := json.Unmarshal(raw, &doc); err != nil || doc[wantKey] == nil {
			t.Fatalf("FormatStop(%s) = %s, want key %q", host, raw, wantKey)
		}
	}
}

func TestInitHooksNoSkillAndMCPOnlySkipSkill(t *testing.T) {
	t.Run("no-skill", func(t *testing.T) {
		dir := t.TempDir()
		res, err := InitHooks(InitOptions{
			Agent: AgentClaude, BaseDir: dir, Scope: ScopeGlobal, Binary: "oberth", NoSkill: true,
		})
		if err != nil || !res.HookChanged || !res.MCPChanged || res.SkillChanged {
			t.Fatalf("init with NoSkill = %+v err=%v", res, err)
		}
		if _, err := os.Stat(res.SkillPath); !os.IsNotExist(err) {
			t.Fatalf("NoSkill installed the skill at %s (err=%v)", res.SkillPath, err)
		}
	})
	t.Run("mcp-only", func(t *testing.T) {
		dir := t.TempDir()
		res, err := InitHooks(InitOptions{
			Agent: AgentClaude, BaseDir: dir, Scope: ScopeGlobal, Binary: "oberth", MCPOnly: true,
		})
		if err != nil || res.HookChanged || !res.MCPChanged || res.SkillChanged {
			t.Fatalf("init with MCPOnly = %+v err=%v", res, err)
		}
		if _, err := os.Stat(res.SkillPath); !os.IsNotExist(err) {
			t.Fatalf("MCPOnly installed the skill at %s (err=%v)", res.SkillPath, err)
		}
	})
}

func TestInitHooksDryRunDoesNotInstallSkill(t *testing.T) {
	dir := t.TempDir()
	res, err := InitHooks(InitOptions{
		Agent: AgentCodex, BaseDir: dir, Scope: ScopeGlobal, Binary: "oberth",
		NoMCP: true, DryRun: true,
	})
	if err != nil || !res.SkillChanged || !res.Changed {
		t.Fatalf("dry-run init = %+v err=%v", res, err)
	}
	if _, err := os.Stat(res.SkillPath); !os.IsNotExist(err) {
		t.Fatalf("dry-run created the skill at %s (err=%v)", res.SkillPath, err)
	}
	if _, err := InitHooks(InitOptions{
		Agent: AgentCodex, BaseDir: dir, Scope: ScopeGlobal, Binary: "oberth", NoMCP: true,
	}); err != nil {
		t.Fatalf("real init: %v", err)
	}
	again, err := InitHooks(InitOptions{
		Agent: AgentCodex, BaseDir: dir, Scope: ScopeGlobal, Binary: "oberth",
		NoMCP: true, DryRun: true,
	})
	if err != nil || again.SkillChanged {
		t.Fatalf("dry-run after install = %+v err=%v", again, err)
	}
}

func TestInitHooksSkillSymlinkSafety(t *testing.T) {
	t.Run("live symlink is preserved", func(t *testing.T) {
		root := t.TempDir()
		repo := filepath.Join(root, "repo")
		target := filepath.Join(root, "checkout")
		if err := os.MkdirAll(target, 0o755); err != nil {
			t.Fatal(err)
		}
		original := "---\nname: option-berth\nmetadata:\n  version: \"9.9.9\"\n---\n"
		if err := os.WriteFile(filepath.Join(target, "SKILL.md"), []byte(original), 0o644); err != nil {
			t.Fatal(err)
		}
		link := SkillPath(AgentClaude, repo, ScopeRepo)
		if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
		res, err := InitHooks(InitOptions{
			Agent: AgentClaude, BaseDir: repo, Scope: ScopeRepo, Binary: "oberth", NoMCP: true,
		})
		if err != nil || res.SkillChanged || !res.SkillSkippedSymlink {
			t.Fatalf("init over live symlink = %+v err=%v", res, err)
		}
		info, err := os.Lstat(link)
		if err != nil || info.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("live symlink was replaced: info=%v err=%v", info, err)
		}
		got, err := os.ReadFile(filepath.Join(target, "SKILL.md"))
		if err != nil || string(got) != original {
			t.Fatalf("live symlink target changed: %q err=%v", got, err)
		}
	})
	t.Run("dangling symlink is replaced", func(t *testing.T) {
		root := t.TempDir()
		link := SkillPath(AgentClaude, root, ScopeGlobal)
		if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(root, "missing"), link); err != nil {
			t.Fatal(err)
		}
		res, err := InitHooks(InitOptions{
			Agent: AgentClaude, BaseDir: root, Scope: ScopeGlobal, Binary: "oberth", NoMCP: true,
		})
		if err != nil || !res.SkillChanged || res.SkillSkippedSymlink {
			t.Fatalf("init over dangling symlink = %+v err=%v", res, err)
		}
		info, err := os.Lstat(link)
		if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			t.Fatalf("dangling symlink was not replaced with a directory: info=%v err=%v", info, err)
		}
		if _, err := os.Stat(filepath.Join(link, skill.ManagedMarker)); err != nil {
			t.Fatalf("managed marker missing after replacement: %v", err)
		}
	})
}

func TestUninitHooksLeavesUnmanagedSkillAlone(t *testing.T) {
	dir := t.TempDir()
	skillDir := SkillPath(AgentClaude, dir, ScopeRepo)
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("# user managed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	res, err := UninitHooks(AgentClaude, dir, false)
	if err != nil || res.SkillChanged {
		t.Fatalf("uninit with unmanaged skill = %+v err=%v", res, err)
	}
	if _, err := os.Stat(filepath.Join(skillDir, "SKILL.md")); err != nil {
		t.Fatalf("unmanaged skill directory was removed: %v", err)
	}
}
