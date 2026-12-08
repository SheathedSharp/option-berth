package agenthooks

import (
	"os"
	"path/filepath"
)

// AgentProbeInfo summarizes detection and Oberth wiring for one agent.
type AgentProbeInfo struct {
	Agent                 AgentKind
	Slug                  string
	DisplayName           string
	DetectedGlobal        bool
	DetectedRepo          bool
	HookConfiguredGlobal  bool
	HookConfiguredRepo    bool
	MCPConfigured         bool
	HookPathGlobal        string
	HookPathRepo          string
	MCPPathGlobal         string
	MCPPathRepo           string
}

func agentDetected(baseDir string, agent AgentKind, scope Scope) bool {
	if st, err := os.Stat(HookPath(agent, baseDir, scope)); err == nil && !st.IsDir() {
		return true
	}
	mcp := MCPConfigPath(agent, baseDir, scope)
	if st, err := os.Stat(mcp); err == nil && !st.IsDir() {
		return true
	}
	for _, rel := range agentMCPRelPaths(agent) {
		if st, err := os.Stat(filepath.Join(baseDir, rel)); err == nil && !st.IsDir() {
			return true
		}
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
		return dirExists(filepath.Join(baseDir, ".pi")) || dirExists(filepath.Join(baseDir, ".pi", "agent"))
	case AgentOmp:
		return dirExists(filepath.Join(baseDir, ".omp")) || dirExists(filepath.Join(baseDir, ".omp", "agent"))
	case AgentAgy:
		return dirExists(filepath.Join(baseDir, ".gemini", "config")) ||
			dirExists(filepath.Join(baseDir, ".gemini", "antigravity")) ||
			dirExists(filepath.Join(baseDir, ".agents"))
	}
	return false
}

func dirExists(path string) bool {
	st, err := os.Stat(path)
	return err == nil && st.IsDir()
}

func hooksConfigured(baseDir string, agent AgentKind, scope Scope) bool {
	return hooksConfiguredInFile(agent, HookPath(agent, baseDir, scope))
}

func mcpConfigured(baseDir string, agent AgentKind, scope Scope, binary string) bool {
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
	for _, rel := range agentMCPRelPaths(agent) {
		p := filepath.Join(baseDir, rel)
		if p != primary {
			out = append(out, p)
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
		info := AgentProbeInfo{
			Agent:          agent,
			Slug:           agent.Slug(),
			DisplayName:    agent.DisplayName(),
			DetectedGlobal: agentDetected(homeDir, agent, ScopeGlobal),
			DetectedRepo:   agentDetected(repoDir, agent, ScopeRepo),
			HookConfiguredGlobal: hooksConfigured(homeDir, agent, ScopeGlobal),
			HookConfiguredRepo:   hooksConfigured(repoDir, agent, ScopeRepo),
			MCPConfigured: mcpConfigured(homeDir, agent, ScopeGlobal, binary) ||
				mcpConfigured(repoDir, agent, ScopeRepo, binary),
			HookPathGlobal: HookPath(agent, homeDir, ScopeGlobal),
			HookPathRepo:   HookPath(agent, repoDir, ScopeRepo),
			MCPPathGlobal:  MCPConfigPath(agent, homeDir, ScopeGlobal),
			MCPPathRepo:    MCPConfigPath(agent, repoDir, ScopeRepo),
		}
		out = append(out, info)
	}
	return out
}