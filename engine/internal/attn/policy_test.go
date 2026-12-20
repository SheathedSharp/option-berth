package attn

import "testing"

func TestDeterministicFocusFilterSuppressesUnrelatedLeafWithoutLLM(t *testing.T) {
	pol := DefaultDeliveryPolicy()

	// Unrelated isolated leaf crash with NO LLM triage -> suppressed deterministically!
	leaf := DeterministicInput{
		Service:       "worker-telemetry",
		Kind:          "service_crashed",
		Severity:      "critical",
		Safety:        "read_only",
		FocusRelation: "unrelated",
	}
	if !ShouldDeferDeterministic(leaf, pol) {
		t.Fatal("unrelated isolated leaf must defer deterministically with zero LLM")
	}

	// Unrelated mechanical staleness -> suppressed deterministically!
	stale := DeterministicInput{
		Service:       "svc-shipping",
		Kind:          "code_stale",
		Severity:      "warning",
		Safety:        "local_restart",
		FocusRelation: "unrelated",
	}
	if !ShouldDeferDeterministic(stale, pol) {
		t.Fatal("unrelated staleness must defer deterministically")
	}

	// Cascading critical fault with impacted dependents NEVER defers.
	cascading := leaf
	cascading.Service = "svc-identity"
	cascading.ImpactedCount = 3
	if ShouldDeferDeterministic(cascading, pol) {
		t.Fatal("cascading fault must never defer")
	}

	// Safety human_decision (foreign port holder) NEVER defers even outside focus.
	foreign := leaf
	foreign.Service = "svc-webhooks"
	foreign.Safety = "human_decision"
	if ShouldDeferDeterministic(foreign, pol) {
		t.Fatal("human_decision must never defer")
	}

	// Directly focused service NEVER defers.
	focused := leaf
	focused.Service = "svc-catalog"
	focused.FocusRelation = "direct"
	if ShouldDeferDeterministic(focused, pol) {
		t.Fatal("focused service must never defer")
	}

	// No focus established yet -> deliver normally.
	noFocus := leaf
	noFocus.FocusRelation = ""
	if ShouldDeferDeterministic(noFocus, pol) {
		t.Fatal("note without established focus must not defer")
	}
}

func TestDIYMuteAndAlwaysAlertRules(t *testing.T) {
	pol := DeliveryPolicy{
		FocusFilter:            true,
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

	// AlwaysAlert wins over both MuteServices and FocusFilter.
	pinned := DeterministicInput{
		Service:       "worker-telemetry",
		Severity:      "high",
		Safety:        "read_only",
		FocusRelation: "unrelated",
	}
	if ShouldDeferDeterministic(pinned, pol) {
		t.Fatal("service matching always_alert must never defer")
	}

	// Disabling focus_filter lets unrelated leaves through.
	offPol := DeliveryPolicy{FocusFilter: false, SuppressStaleUnfocused: false}
	if ShouldDeferDeterministic(DeterministicInput{
		Service:       "worker-bg",
		Severity:      "high",
		Safety:        "read_only",
		FocusRelation: "unrelated",
	}, offPol) {
		t.Fatal("focus_filter=false should not defer unrelated leaf")
	}
}
