package agenthooks

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/sheathedsharp/option-berth/engine/internal/skill"
)

// InitOptions configures idempotent hook and MCP installation.
type InitOptions struct {
	Agent    AgentKind
	BaseDir  string
	Scope    Scope
	Binary   string
	Worktree string
	NoHooks  bool
	NoMCP    bool
	MCPOnly  bool
	NoSkill  bool
	DryRun   bool
}

// InitResult reports one install operation.
type InitResult struct {
	Agent               string `json:"agent"`
	Scope               Scope  `json:"scope"`
	Path                string `json:"path"`
	Changed             bool   `json:"changed"`
	HookPath            string `json:"hook_path,omitempty"`
	HookChanged         bool   `json:"hook_changed"`
	MCPPath             string `json:"mcp_path,omitempty"`
	MCPChanged          bool   `json:"mcp_changed"`
	SkillPath           string `json:"skill_path,omitempty"`
	SkillChanged        bool   `json:"skill_changed"`
	SkillSkippedSymlink bool   `json:"skill_skipped_symlink,omitempty"`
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
	skillPath := SkillPath(opts.Agent, opts.BaseDir, opts.Scope)
	res.SkillPath = skillPath
	res.Path = hookPath

	if !opts.MCPOnly && !opts.NoHooks {
		if opts.DryRun {
			need := !hooksConfiguredInFile(opts.Agent, hookPath, binary)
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
	if !opts.NoSkill && !opts.MCPOnly && skillPath != "" {
		changed, skipped, err := skill.Install(skillPath, opts.DryRun)
		if err != nil {
			return res, err
		}
		res.SkillChanged = changed
		res.SkillSkippedSymlink = skipped
		res.Changed = res.Changed || changed
	}
	if res.Path == "" {
		res.Path = mcpPath
	}
	return res, nil
}

// UninitHooksResult reports removal from one agent.
type UninitHooksResult struct {
	Agent        string   `json:"agent"`
	HookChanged  bool     `json:"hook_changed"`
	MCPChanged   bool     `json:"mcp_changed"`
	SkillChanged bool     `json:"skill_changed"`
	HookPaths    []string `json:"hook_paths,omitempty"`
	MCPPaths     []string `json:"mcp_paths,omitempty"`
	SkillPaths   []string `json:"skill_paths,omitempty"`
}

// UninitHooks removes only Oberth hook and MCP entries under baseDir.
func UninitHooks(agent AgentKind, baseDir string, dryRun bool) (UninitHooksResult, error) {
	res := UninitHooksResult{Agent: agent.Slug()}
	for _, path := range hookPathsForCleanup(agent, baseDir) {
		if path == "" {
			continue
		}
		if dryRun {
			if hooksPresentForUninit(agent, path) {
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
			if mcpConfiguredAt(path, "", "") {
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
	for _, path := range skillPathsForCleanup(agent, baseDir) {
		changed, err := skill.Uninstall(path, dryRun)
		if err != nil {
			return res, err
		}
		if changed {
			res.SkillChanged = true
			res.SkillPaths = append(res.SkillPaths, path)
		}
	}
	return res, nil
}
