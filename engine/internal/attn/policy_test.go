package attn

import "testing"

func TestRuntimeIntrinsicHygieneProtectsHiddenCouplingLeavesByDefault(t *testing.T) {
	pol := DefaultDeliveryPolicy()

	// Unrelated isolated leaf CRASH with NO semantic model must NOT be blindly
	// swallowed by default — it could be an implicitly coupled queue/DB consumer.
	leaf := DeterministicInput{
		Service:       "worker-notifier",
		Kind:          "service_crashed",
		Severity:      "critical",
		Safety:        "read_only",
		FocusRelation: "unrelated",
	}
	if ShouldDeferDeterministic(leaf, pol) {
		t.Fatal("default Runtime hygiene must not blindly swallow crashing leaf without semantic triage")
	}

	// Unrelated mechanical staleness IS safe to suppress deterministically.
	stale := DeterministicInput{
		Service:       "svc-shipping",
		Kind:          "code_stale",
		Severity:      "warning",
		Safety:        "local_restart",
		FocusRelation: "unrelated",
	}
	if !ShouldDeferDeterministic(stale, pol) {
		t.Fatal("unrelated mechanical staleness must defer under default Runtime hygiene")
	}

	// Opt-in closed-DAG focus_filter=true suppresses unrelated leaves when explicitly chosen.
	optIn := pol
	optIn.FocusFilter = true
	if !ShouldDeferDeterministic(leaf, optIn) {
		t.Fatal("opt-in focus_filter=true should defer unrelated isolated leaf")
	}

	// Cascading critical fault with impacted dependents NEVER defers.
	cascading := leaf
	cascading.Service = "svc-identity"
	cascading.ImpactedCount = 3
	if ShouldDeferDeterministic(cascading, optIn) {
		t.Fatal("cascading fault must never defer")
	}

	// Safety human_decision (foreign port holder) NEVER defers even outside focus.
	foreign := leaf
	foreign.Service = "svc-webhooks"
	foreign.Safety = "human_decision"
	if ShouldDeferDeterministic(foreign, optIn) {
		t.Fatal("human_decision must never defer")
	}

	// Directly focused service NEVER defers deterministically.
	focused := leaf
	focused.Service = "svc-catalog"
	focused.FocusRelation = "direct"
	if ShouldDeferDeterministic(focused, optIn) {
		t.Fatal("focused service must never defer deterministically")
	}
}

func TestSemanticDecisionModelOverridesBothHiddenCouplingAndNoisyInGraph(t *testing.T) {
	highRel := 0.92
	lowRel := 0.10
	lowHuman := 0.05

	// Case 1: Hidden-coupling leaf (outside depends_on, FocusRelation=unrelated)
	// judged relevant by semantic decision model MUST surface even with FocusFilter=true!
	hiddenCouplingLeaf := DeterministicInput{
		Service:            "worker-notifier",
		Kind:               "service_crashed",
		Severity:           "critical",
		Safety:             "read_only",
		FocusRelation:      "unrelated",
		TriageAvailable:    true,
		TriageTaskRelevant: &highRel,
		TriageNeedsHuman:   &lowHuman,
	}
	if ShouldDeferDeterministic(hiddenCouplingLeaf, DeliveryPolicy{FocusFilter: true, SuppressStaleUnfocused: true}) {
		t.Fatal("semantic model high relevance must surface hidden-coupling leaf even if focus_filter=true")
	}

	// Case 2: Noisy non-cascading dependency INSIDE focus/depends_on judged
	// low-relevance by semantic decision model MUST defer!
	noisyInGraph := DeterministicInput{
		Service:            "svc-cms",
		Kind:               "health_failing",
		Severity:           "high",
		Safety:             "read_only",
		FocusRelation:      "direct",
		ImpactedCount:      0,
		TriageAvailable:    true,
		TriageTaskRelevant: &lowRel,
		TriageNeedsHuman:   &lowHuman,
	}
	if !ShouldDeferDeterministic(noisyInGraph, DefaultDeliveryPolicy()) {
		t.Fatal("semantic model low relevance must suppress noisy non-cascading in-graph warning")
	}

	// Case 3: Cascading critical outage NEVER suppressed even if model returns low relevance.
	cascadingCritical := noisyInGraph
	cascadingCritical.Severity = "critical"
	cascadingCritical.ImpactedCount = 3
	if ShouldDeferDeterministic(cascadingCritical, DefaultDeliveryPolicy()) {
		t.Fatal("cascading critical outage must never be suppressed")
	}
}

func TestDIYMuteAndAlwaysAlertRules(t *testing.T) {
	pol := DeliveryPolicy{
		FocusFilter:            false,
		SuppressStaleUnfocused: true,
		MuteServices:           []string{"*-telemetry", "storybook"},
		AlwaysAlert:            []string{"auth*", "worker-telemetry"},
	}

	// Muted service defers even without focus.
	muted := DeterministicInput{
		Service:  "metrics-telemetry",
		Severity: "high",
		Safety:   "read_only",
	}
	if !ShouldDeferDeterministic(muted, pol) {
		t.Fatal("service matching mute_services glob should defer")
	}

	// AlwaysAlert wins over MuteServices.
	pinned := DeterministicInput{
		Service:       "worker-telemetry",
		Severity:      "high",
		Safety:        "read_only",
		FocusRelation: "unrelated",
	}
	if ShouldDeferDeterministic(pinned, pol) {
		t.Fatal("service matching always_alert must never defer")
	}
}
