package attn

import (
	"path/filepath"
	"strings"
)

// DeliveryPolicy controls built-in deterministic alert hygiene shared by
// agent hooks (`oberth hook`) and MCP piggybacked alerts (`oberth mcp`).
//
// Design boundary:
//   - Always-on deterministic hygiene handles what is 100% decidable without
//     guessing: causal collapse, safety floors (`human_decision`), explicit user
//     rules (`mute_services` / `always_alert`), and mechanical staleness
//     (`code_stale`, `binary_stale`, `manifest_stale`) on unfocused services.
//   - Suppressing a *crashing* isolated leaf service solely because `depends_on`
//     has no edge is OFF by default (`FocusFilter: false`), because real repos
//     have implicit non-DAG coupling (event buses, queues, shared DBs). Users
//     can opt in (`attention.focus_filter: true`) for strict closed-DAG repos.
//
// Every suppressed note remains stored locally and visible in `oberth status`;
// filtering only governs whether an alert interrupts an active agent turn.
type DeliveryPolicy struct {
	// FocusFilter suppresses isolated leaf findings outside the active worktree
	// focus purely by static DAG topology (default false — opt-in for closed-DAG
	// repos).
	FocusFilter bool
	// SuppressStaleUnfocused suppresses mechanical staleness (code_stale,
	// binary_stale, manifest_stale) for services outside the active focus
	// (default true — safe built-in hygiene).
	SuppressStaleUnfocused bool
	// MuteServices lists service names or filepath.Match globs to silence from
	// mid-turn delivery (e.g. "*-telemetry", "storybook").
	MuteServices []string
	// AlwaysAlert lists service names or globs that never defer regardless of
	// focus or mute patterns (e.g. "auth*", "payments").
	AlwaysAlert []string
}

// DefaultDeliveryPolicy returns the safe built-in defaults: unfocused
// mechanical staleness is suppressed deterministically, while crashing leaf
// services stay visible unless muted or explicitly filtered by focus_filter.
func DefaultDeliveryPolicy() DeliveryPolicy {
	return DeliveryPolicy{
		FocusFilter:            false,
		SuppressStaleUnfocused: true,
	}
}

// DeterministicInput is the minimal view of one note evaluated by
// ShouldDeferDeterministic so hooks (attnengine.Note) and MCP (attn.LiveNote)
// share one single decision function.
type DeterministicInput struct {
	Service       string
	Kind          string
	Severity      string
	Safety        string
	ImpactedCount int
	FocusRelation string // "", "direct", "impacted:...", or "unrelated"
}

// ShouldDeferDeterministic decides whether a note should be suppressed from
// interrupting an agent turn.
//
// Precedence:
//  1. User AlwaysAlert rule -> never defer.
//  2. Safety human_decision (e.g., foreign port holder) -> never defer.
//  3. User MuteServices rule -> defer.
//  4. Cascading faults (ImpactedCount > 0) -> never defer.
//  5. Deterministic focus filtering (zero LLM): mechanical staleness or
//     opt-in isolated leaf findings completely unrelated to the active
//     worktree focus defer cleanly.
func ShouldDeferDeterministic(in DeterministicInput, policy DeliveryPolicy) bool {
	if matchesServicePattern(in.Service, policy.AlwaysAlert) {
		return false
	}
	if in.Safety == "human_decision" {
		return false
	}
	if matchesServicePattern(in.Service, policy.MuteServices) {
		return true
	}
	if in.ImpactedCount > 0 {
		return false
	}
	if in.FocusRelation != "unrelated" {
		return false
	}
	if policy.SuppressStaleUnfocused && isMechanicalStalenessKind(in.Kind) {
		return true
	}
	return policy.FocusFilter
}

func isMechanicalStalenessKind(kind string) bool {
	switch strings.TrimSpace(kind) {
	case "code_stale", "binary_stale", "manifest_stale":
		return true
	default:
		return false
	}
}

func matchesServicePattern(service string, patterns []string) bool {
	service = strings.TrimSpace(service)
	if service == "" || len(patterns) == 0 {
		return false
	}
	for _, pat := range patterns {
		pat = strings.TrimSpace(pat)
		if pat == "" {
			continue
		}
		if pat == service {
			return true
		}
		if matched, err := filepath.Match(pat, service); err == nil && matched {
			return true
		}
	}
	return false
}
