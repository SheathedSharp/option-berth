package doctor

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func validMCPJSON(command string, args []string) string {
	body := map[string]any{
		"mcpServers": map[string]any{
			"option-berth": map[string]any{"command": command, "args": args},
		},
	}
	raw, _ := json.MarshalIndent(body, "", "  ")
	return string(raw) + "\n"
}

func TestMCPConfigSkipsWithoutManifest(t *testing.T) {
	env := fakeEnv(t)
	env.Project = t.TempDir()
	row := run(t, env, checkMCPConfig)
	wantStatus(t, row, StatusSkip)
}

func TestMCPConfigSkipsWhenNoRegistration(t *testing.T) {
	env := integrationProject(t)
	row := run(t, env, checkMCPConfig)
	wantStatus(t, row, StatusSkip)
	if !strings.Contains(row.Fix, "oberth hooks") || !strings.Contains(row.Fix, "print-config") {
		t.Fatalf("fix = %q", row.Fix)
	}
}

func TestMCPConfigIgnoresUnrelatedServerMentioningOberthInArgs(t *testing.T) {
	env := integrationProject(t)
	body := map[string]any{
		"mcpServers": map[string]any{
			"filesystem": map[string]any{
				"command": "npx",
				"args":    []string{"@modelcontextprotocol/server-filesystem", "/workspace/oberth-demo"},
			},
		},
	}
	raw, _ := json.MarshalIndent(body, "", "  ")
	path := filepath.Join(env.Project, ".mcp.json")
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	row := run(t, env, checkMCPConfig)
	wantStatus(t, row, StatusSkip)
}

func TestMCPConfigWarnsOnInvalidProjectMCPJSON(t *testing.T) {
	env := integrationProject(t)
	path := filepath.Join(env.Project, ".mcp.json")
	if err := os.WriteFile(path, []byte("{"), 0o644); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(path)
	row := run(t, env, checkMCPConfig)
	wantStatus(t, row, StatusWarn)
	after, _ := os.ReadFile(path)
	if string(before) != string(after) {
		t.Fatal("check modified .mcp.json")
	}
}

func TestMCPConfigWarnsOnMissingAbsoluteCommand(t *testing.T) {
	env := integrationProject(t)
	missingBin := filepath.Join(t.TempDir(), "does-not-exist", "oberth")
	path := filepath.Join(env.Project, ".mcp.json")
	if err := os.WriteFile(path, []byte(validMCPJSON(missingBin, []string{"mcp"})), 0o644); err != nil {
		t.Fatal(err)
	}
	row := run(t, env, checkMCPConfig)
	wantStatus(t, row, StatusWarn)
	if !strings.Contains(row.Detail, "does not exist") {
		t.Fatalf("detail = %q", row.Detail)
	}
}

func TestMCPConfigWarnsOnMissingMCPSubcommand(t *testing.T) {
	env := integrationProject(t)
	path := filepath.Join(env.Project, ".mcp.json")
	if err := os.WriteFile(path, []byte(validMCPJSON("oberth", []string{"status"})), 0o644); err != nil {
		t.Fatal(err)
	}
	row := run(t, env, checkMCPConfig)
	wantStatus(t, row, StatusWarn)
	if !strings.Contains(row.Detail, "mcp") {
		t.Fatalf("detail = %q", row.Detail)
	}
}

func TestMCPConfigWarnsOnBadWorktreePin(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"relative separate", []string{"mcp", "--worktree", "relative"}, "absolute"},
		{"relative equals", []string{"mcp", "--worktree=relative"}, "absolute"},
		{"missing dir equals", []string{"mcp", "--worktree=" + filepath.Join(t.TempDir(), "nope")}, "existing directory"},
		{"empty equals", []string{"mcp", "--worktree="}, "empty"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := integrationProject(t)
			path := filepath.Join(env.Project, ".cursor", "mcp.json")
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(validMCPJSON("oberth", tc.args)), 0o644); err != nil {
				t.Fatal(err)
			}
			row := run(t, env, checkMCPConfig)
			wantStatus(t, row, StatusWarn)
			if !strings.Contains(row.Detail, tc.want) {
				t.Fatalf("detail = %q, want %q", row.Detail, tc.want)
			}
		})
	}
}

func TestMCPConfigOKOnValidProjectJSON(t *testing.T) {
	env := integrationProject(t)
	bin := filepath.Join(t.TempDir(), "oberth")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(env.Project, ".mcp.json")
	if err := os.WriteFile(path, []byte(validMCPJSON(bin, []string{"mcp", "--worktree=" + env.Project})), 0o644); err != nil {
		t.Fatal(err)
	}
	row := run(t, env, checkMCPConfig)
	wantStatus(t, row, StatusOK)
	if !strings.Contains(row.Detail, path) {
		t.Fatalf("detail = %q", row.Detail)
	}
}

func TestMCPConfigWarnsOnCodexPitfalls(t *testing.T) {
	missingBin := filepath.Join(t.TempDir(), "missing", "oberth")
	for _, tc := range []struct {
		name string
		body string
		want string
	}{
		{
			name: "missing env_vars",
			body: "[mcp_servers.option_berth]\ncommand = \"oberth\"\nargs = [\"mcp\"]\n",
			want: "BERTH_HOME",
		},
		{
			name: "missing mcp arg",
			body: "[mcp_servers.option_berth]\ncommand = \"oberth\"\nargs = [\"status\"]\nenv_vars = [\"BERTH_HOME\", \"BERTH_RUNTIME_SERVICE_SOCKET\"]\n",
			want: `"mcp" subcommand`,
		},
		{
			name: "missing absolute command",
			body: "[mcp_servers.option_berth]\ncommand = \"" + filepath.ToSlash(missingBin) + "\"\nargs = [\"mcp\"]\nenv_vars = [\"BERTH_HOME\", \"BERTH_RUNTIME_SERVICE_SOCKET\"]\n",
			want: "does not exist",
		},
		{
			name: "relative worktree pin",
			body: "[mcp_servers.option_berth]\ncommand = \"oberth\"\nargs = [\"mcp\", \"--worktree\", \"rel\"]\nenv_vars = [\"BERTH_HOME\", \"BERTH_RUNTIME_SERVICE_SOCKET\"]\n",
			want: "absolute",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := integrationProject(t)
			path := filepath.Join(env.Project, ".codex", "config.toml")
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(tc.body), 0o644); err != nil {
				t.Fatal(err)
			}
			row := run(t, env, checkMCPConfig)
			wantStatus(t, row, StatusWarn)
			if !strings.Contains(row.Detail, tc.want) {
				t.Fatalf("detail = %q, want %q", row.Detail, tc.want)
			}
		})
	}
}

func TestMCPConfigOKOnValidCodexToml(t *testing.T) {
	env := integrationProject(t)
	path := filepath.Join(env.Project, ".codex", "config.toml")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	body := "[mcp_servers.option_berth]\ncommand = \"oberth\"\nargs = [\"mcp\"]\nenv_vars = [\"BERTH_HOME\", \"BERTH_RUNTIME_SERVICE_SOCKET\"]\n"
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	row := run(t, env, checkMCPConfig)
	wantStatus(t, row, StatusOK)
}

func TestMCPConfigReadsGlobalAndLargeClaudeJSONWhenProjectSilent(t *testing.T) {
	env := integrationProject(t)
	home := t.TempDir()
	env.Home = home
	global := filepath.Join(home, ".claude.json")
	bin := filepath.Join(home, "oberth")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	// Exceed projectSettingsLimit (256 KiB) to verify real-world ~/.claude.json files are still read.
	body := map[string]any{
		"projects": strings.Repeat("x", 300*1024),
		"mcpServers": map[string]any{
			"option-berth": map[string]any{"command": bin, "args": []string{"mcp"}},
		},
	}
	raw, _ := json.Marshal(body)
	if err := os.WriteFile(global, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	row := run(t, env, checkMCPConfig)
	wantStatus(t, row, StatusOK)
	if !strings.Contains(row.Detail, global) {
		t.Fatalf("detail = %q", row.Detail)
	}
}
