package agenthooks

import (
	"os"
	"path/filepath"

	"github.com/sheathedsharp/option-berth/engine/internal/skill"
)

// HookPath returns the hook configuration file for an agent and scope.
func HookPath(agent AgentKind, baseDir string, scope Scope) string {
	switch agent {
	case AgentClaude:
		return filepath.Join(baseDir, ".claude", "settings.json")
	case AgentCodex:
		return filepath.Join(baseDir, ".codex", "hooks.json")
	case AgentCursor:
		return filepath.Join(baseDir, ".cursor", "hooks.json")
	case AgentGrok:
		return filepath.Join(baseDir, ".grok", "hooks.json")
	case AgentPi:
		if scope == ScopeGlobal {
			return filepath.Join(baseDir, ".pi", "agent", "extensions", "oberth-hook.ts")
		}
		return filepath.Join(baseDir, ".pi", "extensions", "oberth-hook.ts")
	case AgentOmp:
		if scope == ScopeGlobal {
			return filepath.Join(baseDir, ".omp", "agent", "extensions", "oberth-hook.ts")
		}
		return filepath.Join(baseDir, ".omp", "extensions", "oberth-hook.ts")
	case AgentAgy:
		if scope == ScopeGlobal {
			return filepath.Join(baseDir, ".gemini", "config", "hooks.json")
		}
		return filepath.Join(baseDir, ".agents", "hooks.json")
	default:
		return ""
	}
}

func hookPathsForCleanup(agent AgentKind, baseDir string) []string {
	global := HookPath(agent, baseDir, ScopeGlobal)
	repo := HookPath(agent, baseDir, ScopeRepo)
	out := []string{global}
	if repo != global {
		out = append(out, repo)
	}
	return out
}

// SkillPath returns the directory where the bundled option-berth skill is
// installed for an agent and scope.
func SkillPath(agent AgentKind, baseDir string, scope Scope) string {
	switch agent {
	case AgentClaude:
		return filepath.Join(baseDir, ".claude", "skills", skill.Name)
	case AgentCodex:
		return filepath.Join(baseDir, ".codex", "skills", skill.Name)
	case AgentCursor:
		return filepath.Join(baseDir, ".cursor", "skills", skill.Name)
	case AgentGrok:
		return filepath.Join(baseDir, ".grok", "skills", skill.Name)
	case AgentPi:
		if scope == ScopeGlobal {
			return filepath.Join(baseDir, ".pi", "agent", "skills", skill.Name)
		}
		return filepath.Join(baseDir, ".pi", "skills", skill.Name)
	case AgentOmp:
		if scope == ScopeGlobal {
			return filepath.Join(baseDir, ".omp", "agent", "skills", skill.Name)
		}
		return filepath.Join(baseDir, ".omp", "skills", skill.Name)
	case AgentAgy:
		return filepath.Join(baseDir, ".agents", "skills", skill.Name)
	default:
		return ""
	}
}

func skillPathsForCleanup(agent AgentKind, baseDir string) []string {
	global := SkillPath(agent, baseDir, ScopeGlobal)
	if global == "" {
		return nil
	}
	repo := SkillPath(agent, baseDir, ScopeRepo)
	out := []string{global}
	if repo != "" && repo != global {
		out = append(out, repo)
	}
	return out
}

// MCPConfigPath returns the MCP configuration file for an agent and scope.
func MCPConfigPath(agent AgentKind, baseDir string, scope Scope) string {
	switch agent {
	case AgentClaude:
		if scope == ScopeGlobal {
			return filepath.Join(baseDir, ".claude.json")
		}
		return filepath.Join(baseDir, ".mcp.json")
	case AgentCodex:
		return filepath.Join(baseDir, ".codex", "config.toml")
	case AgentCursor:
		return filepath.Join(baseDir, ".cursor", "mcp.json")
	case AgentGrok:
		return filepath.Join(baseDir, ".grok", "config.toml")
	case AgentPi:
		if scope == ScopeGlobal {
			return filepath.Join(baseDir, ".pi", "agent", "mcp.json")
		}
		return filepath.Join(baseDir, ".pi", "mcp.json")
	case AgentOmp:
		if scope == ScopeGlobal {
			return filepath.Join(baseDir, ".omp", "agent", "mcp.json")
		}
		return filepath.Join(baseDir, ".omp", "mcp.json")
	case AgentAgy:
		if scope == ScopeGlobal {
			return agyGlobalMCPPath(baseDir)
		}
		return filepath.Join(baseDir, ".agents", "mcp_config.json")
	default:
		return ""
	}
}

func agyGlobalMCPPath(baseDir string) string {
	antigravity := filepath.Join(baseDir, ".gemini", "antigravity", "mcp_config.json")
	config := filepath.Join(baseDir, ".gemini", "config", "mcp_config.json")
	if st, err := os.Stat(antigravity); err == nil && !st.IsDir() {
		if _, err := os.Stat(config); os.IsNotExist(err) {
			return antigravity
		}
	}
	return config
}

func mcpPathsForCleanup(agent AgentKind, baseDir string) []string {
	seen := map[string]bool{}
	var out []string
	add := func(p string) {
		if p == "" || seen[p] {
			return
		}
		seen[p] = true
		out = append(out, p)
	}
	add(MCPConfigPath(agent, baseDir, ScopeGlobal))
	add(MCPConfigPath(agent, baseDir, ScopeRepo))
	// Legacy/extra paths some hosts probe.
	for _, rel := range agentMCPRelPaths(agent) {
		add(filepath.Join(baseDir, rel))
	}
	return out
}

func agentMCPRelPaths(agent AgentKind) []string {
	switch agent {
	case AgentClaude:
		return []string{".claude.json", ".mcp.json", ".claude/mcp.json"}
	case AgentCodex:
		return []string{".codex/config.toml", ".codex/mcp.json"}
	case AgentGrok:
		return []string{".grok/config.toml", ".grok/mcp.json"}
	case AgentCursor:
		return []string{".cursor/mcp.json"}
	case AgentPi:
		return []string{".pi/agent/mcp.json", ".pi/mcp.json"}
	case AgentOmp:
		return []string{".omp/agent/mcp.json", ".omp/mcp.json"}
	case AgentAgy:
		return []string{
			".gemini/config/mcp_config.json",
			".gemini/antigravity/mcp_config.json",
			".agents/mcp_config.json",
		}
	default:
		return nil
	}
}
