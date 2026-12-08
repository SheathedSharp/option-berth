package agenthooks

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// InitOptions configures idempotent hook and MCP installation.
type InitOptions struct {
	Agent    AgentKind
	BaseDir  string
	Scope    Scope
	Binary   string
	Worktree string
	NoMCP    bool
	MCPOnly  bool
	DryRun   bool
}

// InitResult reports one install operation.
type InitResult struct {
	Agent       string
	Scope       Scope
	Path        string
	Changed     bool
	HookPath    string
	HookChanged bool
	MCPPath     string
	MCPChanged  bool
}

func installTSExtension(path string) (bool, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return false, err
	}
	if st, err := os.Stat(path); err == nil && st.Mode().IsRegular() {
		existing, err := readFileString(path)
		if err != nil {
			return false, err
		}
		if existing == piOmpExtensionTS {
			return false, nil
		}
	}
	return true, writeAtomically(path, []byte(piOmpExtensionTS), 0o644)
}

// InitHooks installs Oberth hooks and MCP entries for one agent and scope.
func InitHooks(opts InitOptions) (InitResult, error) {
	if opts.NoMCP && opts.MCPOnly {
		return InitResult{}, fmt.Errorf("--no-mcp and --mcp-only cannot be used together")
	}
	binary := opts.Binary
	if binary == "" {
		binary = "oberth"
	}
	worktree := ""
	if opts.Scope == ScopeRepo && opts.Worktree != "" {
		worktree = opts.Worktree
	}
	res := InitResult{
		Agent: opts.Agent.Slug(),
		Scope: opts.Scope,
	}
	hookPath := HookPath(opts.Agent, opts.BaseDir, opts.Scope)
	res.HookPath = hookPath
	mcpPath := MCPConfigPath(opts.Agent, opts.BaseDir, opts.Scope)
	res.MCPPath = mcpPath
	res.Path = hookPath

	if !opts.MCPOnly {
		if opts.DryRun {
			need := !hooksConfiguredInFile(opts.Agent, hookPath)
			res.HookChanged = need
			res.Changed = need
		} else {
			changed, err := installHooksForAgent(opts.Agent, hookPath, binary)
			if err != nil {
				return res, err
			}
			res.HookChanged = changed
			res.Changed = res.Changed || changed
		}
	}
	if !opts.NoMCP {
		if opts.DryRun {
			need := !mcpConfiguredAt(mcpPath, binary, worktree)
			res.MCPChanged = need
			res.Changed = res.Changed || need
		} else {
			_, changed, err := installMCPConfig(opts.Agent, opts.BaseDir, opts.Scope, binary, worktree)
			if err != nil {
				return res, err
			}
			res.MCPChanged = changed
			res.Changed = res.Changed || changed
		}
	}
	if res.Path == "" {
		res.Path = mcpPath
	}
	return res, nil
}

// UninitHooksResult reports removal from one agent.
type UninitHooksResult struct {
	Agent       string
	HookChanged bool
	MCPChanged  bool
	HookPaths   []string
	MCPPaths    []string
}

// UninitHooks removes only Oberth hook and MCP entries under baseDir.
func UninitHooks(agent AgentKind, baseDir string, dryRun bool) (UninitHooksResult, error) {
	res := UninitHooksResult{Agent: agent.Slug()}
	for _, path := range hookPathsForCleanup(agent, baseDir) {
		if path == "" {
			continue
		}
		if dryRun {
			if hooksConfiguredInFile(agent, path) {
				res.HookChanged = true
				res.HookPaths = append(res.HookPaths, path)
			}
			continue
		}
		changed, err := uninitHooksAt(agent, path)
		if err != nil {
			return res, err
		}
		if changed {
			res.HookChanged = true
			res.HookPaths = append(res.HookPaths, path)
		}
	}
	for _, path := range mcpPathsForCleanup(agent, baseDir) {
		if dryRun {
			if mcpConfiguredAt(path, "oberth", "") || fileContainsOberthMCP(path) {
				res.MCPChanged = true
				res.MCPPaths = append(res.MCPPaths, path)
			}
			continue
		}
		changed, err := uninitMCPAt(path)
		if err != nil {
			return res, err
		}
		if changed {
			res.MCPChanged = true
			res.MCPPaths = append(res.MCPPaths, path)
		}
	}
	return res, nil
}

func fileContainsOberthMCP(path string) bool {
	raw, err := readFileString(path)
	if err != nil {
		return false
	}
	return containsOberthMCPSemantic(path, raw)
}

func containsOberthMCPSemantic(path, raw string) bool {
	if len(path) > 5 && path[len(path)-5:] == ".toml" {
		return stringsContainsTomlServer(raw)
	}
	return strings.Contains(raw, `"option-berth"`) || strings.Contains(raw, mcpServerKey)
}

func stringsContainsTomlServer(raw string) bool {
	return strings.Contains(raw, "[mcp_servers."+mcpTomlServerKey+"]")
}