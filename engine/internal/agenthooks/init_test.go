package agenthooks

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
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
				if !r1.Changed || !r1.HookChanged || !r1.MCPChanged {
					t.Fatalf("first init want all changed: %+v", r1)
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
				if err != nil || dry.Changed {
					t.Fatalf("dry-run after install: %+v err=%v", dry, err)
				}
				// Second real install must be byte-identical / no-op.
				hookBefore, _ := os.ReadFile(r1.HookPath)
				mcpBefore, _ := os.ReadFile(r1.MCPPath)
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
				if string(hookBefore) != string(hookAfter) || string(mcpBefore) != string(mcpAfter) {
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
					if !found.DetectedGlobal || !found.HookConfiguredGlobal {
						t.Fatalf("global probe = %+v", found)
					}
				} else {
					if !found.DetectedRepo || !found.HookConfiguredRepo {
						t.Fatalf("repo probe = %+v", found)
					}
				}
				if scope == ScopeGlobal && !found.MCPConfigured {
					t.Fatalf("global mcp not detected: %+v", found)
				}

				// Dry-run uninit must report changes without modifying disk.
				uDry, err := UninitHooks(agent, dir, true)
				if err != nil || !uDry.HookChanged || !uDry.MCPChanged {
					t.Fatalf("dry-run uninit = %+v err=%v", uDry, err)
				}
				// Real uninit must remove both cleanly, and second uninit is no-op.
				u1, err := UninitHooks(agent, dir, false)
				if err != nil || !u1.HookChanged || !u1.MCPChanged {
					t.Fatalf("first uninit = %+v err=%v", u1, err)
				}
				u2, err := UninitHooks(agent, dir, false)
				if err != nil || u2.HookChanged || u2.MCPChanged {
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
