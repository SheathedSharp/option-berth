package agenthooks

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
)

func mcpArgs(worktree string) []string {
	args := []string{"mcp"}
	if worktree != "" {
		args = append(args, "--worktree", worktree)
	}
	return args
}

func fixMcpEntry(binary, worktree string) map[string]any {
	return map[string]any{
		"command": binary,
		"args":    mcpArgs(worktree),
	}
}

func mcpEntriesEqual(a, b map[string]any) bool {
	ab, _ := json.Marshal(a)
	bb, _ := json.Marshal(b)
	return string(ab) == string(bb)
}

func jsonMCPConfigured(path string, binary string, worktree string) bool {
	if _, err := os.Stat(path); err != nil {
		return false
	}
	root, _, err := readJSONObject(path)
	if err != nil {
		return false
	}
	servers := asMap(root["mcpServers"])
	if servers == nil {
		return false
	}
	cur, ok := servers[mcpServerKey].(map[string]any)
	if !ok {
		return false
	}
	if binary == "" {
		return true
	}
	want := fixMcpEntry(binary, worktree)
	return mcpEntriesEqual(cur, want)
}

func installMCPJSON(path string, binary string, worktree string) (bool, error) {
	root, _, err := readJSONObject(path)
	if err != nil {
		return false, err
	}
	servers := asMap(root["mcpServers"])
	if servers == nil {
		servers = map[string]any{}
		root["mcpServers"] = servers
	}
	want := fixMcpEntry(binary, worktree)
	if cur, ok := servers[mcpServerKey].(map[string]any); ok && mcpEntriesEqual(cur, want) {
		return false, nil
	}
	servers[mcpServerKey] = want
	if err := writeJSONObject(path, root); err != nil {
		return false, err
	}
	return true, nil
}

func uninitMCPJSON(path string) (bool, error) {
	if _, err := os.Stat(path); err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	root, _, err := readJSONObject(path)
	if err != nil {
		return false, err
	}
	servers := asMap(root["mcpServers"])
	if servers == nil || servers[mcpServerKey] == nil {
		return false, nil
	}
	delete(servers, mcpServerKey)
	if err := writeJSONObject(path, root); err != nil {
		return false, err
	}
	return true, nil
}

func installMCPForAgent(agent AgentKind, path string, binary string, worktree string) (bool, error) {
	switch agent {
	case AgentCodex, AgentGrok:
		return upsertTomlMCPServer(path, binary, mcpArgs(worktree))
	default:
		return installMCPJSON(path, binary, worktree)
	}
}

func uninitMCPAt(path string) (bool, error) {
	if path == "" {
		return false, nil
	}
	if len(path) > 5 && path[len(path)-5:] == ".toml" {
		return removeTomlMCPServer(path)
	}
	return uninitMCPJSON(path)
}

func mcpConfiguredAt(path string, binary string, worktree string) bool {
	if path == "" {
		return false
	}
	if len(path) > 5 && path[len(path)-5:] == ".toml" {
		return tomlMCPConfigured(path, binary, mcpArgs(worktree))
	}
	return jsonMCPConfigured(path, binary, worktree)
}

func installMCPConfig(agent AgentKind, baseDir string, scope Scope, binary, worktree string) (path string, changed bool, err error) {
	path = MCPConfigPath(agent, baseDir, scope)
	c, err := installMCPForAgent(agent, path, binary, worktree)
	return path, c, err
}

// ResolveInstallBase picks home vs repo scope.
func ResolveInstallBase(dir string, global bool, homeDir string) (base string, scope Scope, err error) {
	if global {
		if homeDir == "" {
			homeDir, err = os.UserHomeDir()
			if err != nil {
				return "", ScopeGlobal, fmt.Errorf("home directory: %w", err)
			}
		}
		return homeDir, ScopeGlobal, nil
	}
	if dir == "" || dir == "." {
		dir, err = os.Getwd()
		if err != nil {
			return "", ScopeRepo, fmt.Errorf("working directory: %w", err)
		}
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", ScopeRepo, err
	}
	return abs, ScopeRepo, nil
}
