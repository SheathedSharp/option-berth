package agenthooks

import (
	"os"
	"path/filepath"
	"strings"

	"github.com/sheathedsharp/option-berth/engine/internal/skill"
)

// AgentProbeInfo summarizes detection and Oberth wiring for one agent.
type AgentProbeInfo struct {
	Agent                 AgentKind `json:"-"`
	Slug                  string    `json:"slug"`
	DisplayName           string    `json:"display_name"`
	DetectedGlobal        bool      `json:"detected_global"`
	DetectedRepo          bool      `json:"detected_repo"`
	HookConfiguredGlobal  bool      `json:"hook_configured_global"`
	HookConfiguredRepo    bool      `json:"hook_configured_repo"`
	MCPConfigured         bool      `json:"mcp_configured"`
	SkillConfiguredGlobal bool      `json:"skill_configured_global"`
	SkillConfiguredRepo   bool      `json:"skill_configured_repo"`
	HookPathGlobal        string    `json:"hook_path_global"`
	HookPathRepo          string    `json:"hook_path_repo,omitempty"`
	MCPPathGlobal         string    `json:"mcp_path_global"`
	MCPPathRepo           string    `json:"mcp_path_repo,omitempty"`
	SkillPathGlobal       string    `json:"skill_path_global"`
	SkillPathRepo         string    `json:"skill_path_repo,omitempty"`
}

func agentDetected(baseDir string, agent AgentKind, scope Scope) bool {
	if strings.TrimSpace(baseDir) == "" {
		return false
	}
	if st, err := os.Stat(HookPath(agent, baseDir, scope)); err == nil && !st.IsDir() {
		return true
	}
	if st, err := os.Stat(MCPConfigPath(agent, baseDir, scope)); err == nil && !st.IsDir() {
		return true
	}
	switch agent {
	case AgentClaude:
		return dirExists(filepath.Join(baseDir, ".claude"))
	case AgentCodex:
		return dirExists(filepath.Join(baseDir, ".codex"))
	case AgentCursor:
		return dirExists(filepath.Join(baseDir, ".cursor"))
	case AgentGrok:
		return dirExists(filepath.Join(baseDir, ".grok"))
	case AgentPi:
		if scope == ScopeGlobal {
			return dirExists(filepath.Join(baseDir, ".pi", "agent")) || dirExists(filepath.Join(baseDir, ".pi"))
		}
		return dirExists(filepath.Join(baseDir, ".pi"))
	case AgentOmp:
		if scope == ScopeGlobal {
			return dirExists(filepath.Join(baseDir, ".omp", "agent")) || dirExists(filepath.Join(baseDir, ".omp"))
		}
		return dirExists(filepath.Join(baseDir, ".omp"))
	case AgentAgy:
		if scope == ScopeGlobal {
			return dirExists(filepath.Join(baseDir, ".gemini", "config")) ||
				dirExists(filepath.Join(baseDir, ".gemini", "antigravity"))
		}
		return dirExists(filepath.Join(baseDir, ".agents"))
	}
	return false
}

func dirExists(path string) bool {
	st, err := os.Stat(path)
	return err == nil && st.IsDir()
}

func hooksConfigured(baseDir string, agent AgentKind, scope Scope, binary string) bool {
	if strings.TrimSpace(baseDir) == "" {
		return false
	}
	return hooksConfiguredInFile(agent, HookPath(agent, baseDir, scope), binary)
}

func skillConfigured(baseDir string, agent AgentKind, scope Scope) bool {
	if strings.TrimSpace(baseDir) == "" {
		return false
	}
	path := SkillPath(agent, baseDir, scope)
	return path != "" && skill.Installed(path)
}

func mcpConfigured(baseDir string, agent AgentKind, scope Scope, binary string) bool {
	if strings.TrimSpace(baseDir) == "" {
		return false
	}
	for _, p := range mcpProbePaths(agent, baseDir, scope) {
		if mcpConfiguredAt(p, binary, "") {
			return true
		}
	}
	return false
}

func mcpProbePaths(agent AgentKind, baseDir string, scope Scope) []string {
	primary := MCPConfigPath(agent, baseDir, scope)
	out := []string{primary}
	if scope == ScopeGlobal && agent == AgentAgy {
		for _, rel := range []string{".gemini/config/mcp_config.json", ".gemini/antigravity/mcp_config.json"} {
			p := filepath.Join(baseDir, rel)
			if p != primary {
				out = append(out, p)
			}
		}
	}
	return out
}

// ProbeAgents inspects home and repo directories for agent installs and Oberth wiring.
func ProbeAgents(homeDir, repoDir, binary string) []AgentProbeInfo {
	if binary == "" {
		binary = "oberth"
	}
	out := make([]AgentProbeInfo, 0, len(AllAgents))
	for _, agent := range AllAgents {
		hookRepo := ""
		mcpRepo := ""
		skillGlobal := ""
		skillRepo := ""
		if strings.TrimSpace(homeDir) != "" {
			skillGlobal = SkillPath(agent, homeDir, ScopeGlobal)
		}
		if strings.TrimSpace(repoDir) != "" {
			hookRepo = HookPath(agent, repoDir, ScopeRepo)
			mcpRepo = MCPConfigPath(agent, repoDir, ScopeRepo)
			skillRepo = SkillPath(agent, repoDir, ScopeRepo)
		}
		info := AgentProbeInfo{
			Agent:                agent,
			Slug:                 agent.Slug(),
			DisplayName:          agent.DisplayName(),
			DetectedGlobal:       agentDetected(homeDir, agent, ScopeGlobal),
			DetectedRepo:         agentDetected(repoDir, agent, ScopeRepo),
			HookConfiguredGlobal: hooksConfigured(homeDir, agent, ScopeGlobal, binary),
			HookConfiguredRepo:   hooksConfigured(repoDir, agent, ScopeRepo, binary),
			MCPConfigured: mcpConfigured(homeDir, agent, ScopeGlobal, binary) ||
				mcpConfigured(repoDir, agent, ScopeRepo, binary),
			SkillConfiguredGlobal: skillConfigured(homeDir, agent, ScopeGlobal),
			SkillConfiguredRepo:   skillConfigured(repoDir, agent, ScopeRepo),
			HookPathGlobal:        HookPath(agent, homeDir, ScopeGlobal),
			HookPathRepo:          hookRepo,
			MCPPathGlobal:         MCPConfigPath(agent, homeDir, ScopeGlobal),
			MCPPathRepo:           mcpRepo,
			SkillPathGlobal:       skillGlobal,
			SkillPathRepo:         skillRepo,
		}
		out = append(out, info)
	}
	return out
}
