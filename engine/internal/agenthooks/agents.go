package agenthooks

import (
	"fmt"
	"strings"
)

// AgentKind names a supported coding agent host.
type AgentKind int

const (
	AgentClaude AgentKind = iota
	AgentCodex
	AgentCursor
	AgentGrok
	AgentPi
	AgentOmp
	AgentAgy
)

// ScopeGlobal installs under the user home; ScopeRepo under a repository root.
type Scope int

const (
	ScopeGlobal Scope = iota
	ScopeRepo
)

func (s Scope) String() string {
	if s == ScopeRepo {
		return "repo"
	}
	return "global"
}

func (s Scope) MarshalJSON() ([]byte, error) {
	return []byte(`"` + s.String() + `"`), nil
}

// AllAgents is the supported agent set in a stable order.
var AllAgents = []AgentKind{
	AgentClaude, AgentCodex, AgentCursor, AgentGrok, AgentPi, AgentOmp, AgentAgy,
}

func (k AgentKind) Slug() string {
	switch k {
	case AgentClaude:
		return "claude"
	case AgentCodex:
		return "codex"
	case AgentCursor:
		return "cursor"
	case AgentGrok:
		return "grok"
	case AgentPi:
		return "pi"
	case AgentOmp:
		return "omp"
	case AgentAgy:
		return "agy"
	default:
		return "unknown"
	}
}

func (k AgentKind) DisplayName() string {
	switch k {
	case AgentClaude:
		return "Claude"
	case AgentCodex:
		return "Codex"
	case AgentCursor:
		return "Cursor"
	case AgentGrok:
		return "Grok"
	case AgentPi:
		return "Pi"
	case AgentOmp:
		return "OMP"
	case AgentAgy:
		return "AGY"
	default:
		return "Unknown"
	}
}

// ParseAgentKind parses a slug or "all"/"detected" is handled by the CLI.
func ParseAgentKind(s string) (AgentKind, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "claude":
		return AgentClaude, nil
	case "codex":
		return AgentCodex, nil
	case "cursor":
		return AgentCursor, nil
	case "grok":
		return AgentGrok, nil
	case "pi":
		return AgentPi, nil
	case "omp":
		return AgentOmp, nil
	case "agy":
		return AgentAgy, nil
	default:
		return AgentClaude, fmt.Errorf("unknown agent %q", s)
	}
}

const mcpServerKey = "option-berth"
const mcpTomlServerKey = "option_berth"
