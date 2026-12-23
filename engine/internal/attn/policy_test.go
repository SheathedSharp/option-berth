package attn

import "testing"

func TestRuntimeIntrinsicHygieneProtectsHiddenCouplingLeavesByDefault(t *testing.T) {
	pol := DefaultDeliveryPolicy()

	// Unrelated isolated leaf crash must NOT be blindly swallowed by default —
	// it could be an implicitly coupled queue/DB consumer.
	leaf := DeterministicInput{
		Service:       "worker-notifier",
		Kind:          "service_crashed",
		Severity:      "critical",
		Safety:        "read_only",
		FocusRelation: "unrelated",
	}
	if ShouldDeferDeterministic(leaf, pol) {
		t.Fatal("default hygiene must not blindly swallow crashing leaf")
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
		t.Fatal("unrelated mechanical staleness must defer under default hygiene")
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
