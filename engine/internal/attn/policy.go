package attn

import (
	"path/filepath"
	"strings"
)

// DeliveryPolicy controls Runtime-intrinsic deterministic hygiene shared by
// agent hooks (`oberth hook`) and MCP piggybacked alerts (`oberth mcp`),
// combined with verdicts from the optional semantic `attn` decision model.
//
// Design boundary:
//   - Always-on Runtime hygiene handles what is 100% deterministic without
//     guessing: causal collapse, safety floors (`human_decision`), explicit user
//     rules (`mute_services` / `always_alert`), and mechanical staleness
//     (`code_stale`, `binary_stale`, `manifest_stale`) on unfocused services.
//   - Suppressing a *crashing* isolated leaf service solely because `depends_on`
//     has no edge is OFF by default (`FocusFilter: false`), because real repos
//     have implicit non-DAG coupling (event buses, queues, shared DBs). Semantic
//     leaf triage belongs to the optional `attn` decision model (which sees task
//     intent, touched files, changed symbols, and `first_error`), or an explicit
//     user opt-in (`attention.focus_filter: true`).
//
// Every suppressed note remains stored locally and readable via `oberth attn notes`
// and `oberth status`; filtering only governs whether an alert interrupts an
// active agent turn.
type DeliveryPolicy struct {
	// FocusFilter suppresses isolated leaf findings outside the active worktree
	// focus purely by static DAG topology (default false — opt-in for closed-DAG
	// repos; semantic leaf suppression is handled by the optional decision model).
	FocusFilter bool
	// SuppressStaleUnfocused suppresses mechanical staleness (code_stale,
	// binary_stale, manifest_stale) for services outside the active focus
	// (default true — safe Runtime-intrinsic hygiene).
	SuppressStaleUnfocused bool
	// MuteServices lists service names or filepath.Match globs to silence from
	// mid-turn delivery (e.g. "*-telemetry", "storybook").
	MuteServices []string
	// AlwaysAlert lists service names or globs that never defer regardless of
	// focus, mute patterns, or triage verdicts (e.g. "auth*", "payments").
	AlwaysAlert []string
}

// DefaultDeliveryPolicy returns the safe Runtime-intrinsic defaults: unfocused
// mechanical staleness is suppressed deterministically, while crashing leaf
// services stay visible unless the semantic decision model (or explicit user
// configuration) determines they are unrelated.
func DefaultDeliveryPolicy() DeliveryPolicy {
	return DeliveryPolicy{
		FocusFilter:            false,
		SuppressStaleUnfocused: true,
	}
}

// DeterministicInput is the minimal, model-agnostic view of one note evaluated
// by ShouldDeferDeterministic so hooks (attnengine.Note) and MCP
// (attn.LiveNote) share one single decision function.
type DeterministicInput struct {
	Service             string
	Kind                string
	Severity            string
	Safety              string
	ImpactedCount       int
	FocusRelation       string // "", "direct", "impacted:...", or "unrelated"
	TriageAvailable     bool
	TriageTaskRelevant  *float64
	TriageNeedsHuman    *float64
	TriageAutoReconcile bool
	TriageFocusDigest   string
}

// ShouldDeferDeterministic decides whether a note should be suppressed from
// interrupting an agent turn.
//
// Precedence:
//  1. User AlwaysAlert rule -> never defer.
//  2. Safety human_decision (e.g., foreign port holder) -> never defer.
//  3. User MuteServices rule -> defer.
//  4. Explicit triage escalation (needs_human >= 0.5 or auto_reconcile_eligible) -> never defer.
//  5. Explicit triage low-relevance verdict (< 0.35) on non-cascading notes -> defer.
//  6. Explicit triage high-relevance verdict (>= 0.35) -> never defer.
//  7. Cascading faults (ImpactedCount > 0) -> never defer.
//  8. Deterministic focus filtering (zero LLM): isolated leaf findings or
//     mechanical staleness completely unrelated to the active worktree focus
//     defer cleanly.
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
	if in.TriageAvailable {
		if in.TriageNeedsHuman != nil && *in.TriageNeedsHuman >= 0.5 {
			return false
		}
		if in.TriageAutoReconcile {
			return false
		}
		if in.TriageTaskRelevant != nil {
			if *in.TriageTaskRelevant >= 0.35 {
				return false
			}
			// Explicit low-relevance semantic triage suppresses:
			// - any non-critical (warning/high/info) noise, including optional
			//   warnings inside `depends_on` / focused services;
			// - isolated critical leaf crashes outside focus once focus exists.
			// Cascading critical faults and critical faults before focus is
			// established stay surfaced as a safety floor.
			if in.Severity == "critical" {
				if in.ImpactedCount > 0 {
					return false
				}
				return in.FocusRelation == "unrelated" || in.TriageFocusDigest == "unrelated"
			}
			return true
		}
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
