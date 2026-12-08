package agenthooks

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestClaudeInitIdempotent(t *testing.T) {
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
	r2, err := InitHooks(InitOptions{Agent: AgentClaude, BaseDir: dir, Scope: ScopeRepo, Binary: "oberth"})
	if err != nil || r2.Changed {
		t.Fatalf("second init should be unchanged: %+v err=%v", r2, err)
	}
	after, err := os.ReadFile(custom)
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) {
		t.Fatal("second init mutated file bytes")
	}
}

func TestCodexTomlPreservesSimilarPrefix(t *testing.T) {
	dir := t.TempDir()
	tomlPath := filepath.Join(dir, ".codex", "config.toml")
	if err := os.MkdirAll(filepath.Dir(tomlPath), 0o755); err != nil {
		t.Fatal(err)
	}
	seed := "# user note\n[mcp_servers.other]\ncommand = \"other-mcp\"\n# keep this\n[mcp_servers.option_berth_staging]\ncommand = \"staging\"\n"
	if err := os.WriteFile(tomlPath, []byte(seed), 0o644); err != nil {
		t.Fatal(err)
	}
	_, changed, err := installMCPConfig(AgentCodex, dir, ScopeRepo, "oberth", "")
	if err != nil || !changed {
		t.Fatalf("install mcp: changed=%v err=%v", changed, err)
	}
	body, _ := os.ReadFile(tomlPath)
	text := string(body)
	for _, want := range []string{"# user note", "# keep this", "other-mcp", "[mcp_servers.option_berth_staging]", "[mcp_servers.option_berth]"} {
		if !strings.Contains(text, want) {
			t.Fatalf("missing %q in:\n%s", want, text)
		}
	}
	_, again, err := installMCPConfig(AgentCodex, dir, ScopeRepo, "oberth", "")
	if err != nil || again {
		t.Fatalf("idempotent install: changed=%v err=%v", again, err)
	}
	res, err := UninitHooks(AgentCodex, dir, false)
	if err != nil || !res.MCPChanged {
		t.Fatalf("uninit: %+v err=%v", res, err)
	}
	after, _ := os.ReadFile(tomlPath)
	if strings.Contains(string(after), "[mcp_servers.option_berth]\n") || strings.Contains(string(after), "[mcp_servers.option_berth]") {
		t.Fatalf("oberth section remained: %s", after)
	}
	if !strings.Contains(string(after), "option_berth_staging") {
		t.Fatal("staging section removed")
	}
}

func TestIsOberthToolOrCommand(t *testing.T) {
	ev := NormalizedEvent{ToolName: "mcp__cursor__option-berth__oberth_inspect"}
	if !IsOberthToolOrCommand(ev) {
		t.Fatal("expected mcp tool match")
	}
	ev = NormalizedEvent{Command: "oberth status --json"}
	if !IsOberthToolOrCommand(ev) {
		t.Fatal("expected status command match")
	}
}