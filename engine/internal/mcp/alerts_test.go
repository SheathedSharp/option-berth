package mcp

import (
	"testing"

	"github.com/sheathedsharp/option-berth/engine/internal/attn"
)

func TestAlertSessionSurfacesStructuredTriageAndDeduplicates(t *testing.T) {
	sess := newAlertSession()
	doc := attn.LiveNotesDocument{
		WorldRevision: "rev-1",
		Notes: []attn.LiveNote{{
			ID: "cause:api", Severity: "critical", Service: "api",
			Summary: "crashed", FirstError: "bind failed", Impacted: []string{"web"},
			Safety: "read_only", Command: "oberth logs api --once",
		}},
	}
	first := sess.collect("/repo", doc)
	if len(first) != 1 || len(first[0].Impacted) != 1 || first[0].Impacted[0] != "web" {
		t.Fatalf("first alerts = %+v", first)
	}
	if dup := sess.collect("/repo", doc); len(dup) != 0 {
		t.Fatalf("unchanged note re-emitted: %+v", dup)
	}

	// Decisions-protocol triage arrives (no Summary, only structured fields).
	urg, rel, hum := 0.9, 0.95, 0.2
	doc.Notes[0].Triage = &attn.LiveNoteTriage{
		Mode: "reconcile", NextOption: "restart_service",
		Urgency: &urg, TaskRelevant: &rel, NeedsHuman: &hum,
		AutoReconcileEligible: true,
	}
	second := sess.collect("/repo", doc)
	if len(second) != 1 {
		t.Fatalf("structured triage update was not emitted: %+v", second)
	}
	if second[0].NextOption != "restart_service" || !second[0].AutoReconcileEligible {
		t.Fatalf("structured fields missing: %+v", second[0])
	}
	if dup := sess.collect("/repo", doc); len(dup) != 0 {
		t.Fatalf("unchanged triaged note re-emitted: %+v", dup)
	}
}

func TestAlertSessionDefersLowRelevanceNoiseAndRespectsSafetyAndStrictMode(t *testing.T) {
	sess := newAlertSession()
	low, high := 0.1, 0.2
	doc := attn.LiveNotesDocument{
		WorldRevision: "rev-1",
		Notes: []attn.LiveNote{
			{
				ID: "drift:noise", Severity: "warning", Service: "webhooks",
				Summary: "code stale", Safety: "local_restart",
				Triage: &attn.LiveNoteTriage{Mode: "assist", TaskRelevant: &low, NeedsHuman: &high},
			},
			{
				ID: "cause:foreign", Severity: "high", Service: "webhooks",
				Summary: "port held by foreign pid", Safety: "human_decision",
				Triage: &attn.LiveNoteTriage{Mode: "strict", TaskRelevant: &low, NextOption: "ask_user_for_context", Summary: "should be hidden in strict"},
			},
		},
	}
	alerts := sess.collect("/repo", doc)
	if len(alerts) != 1 || alerts[0].ID != "cause:foreign" {
		t.Fatalf("alerts = %+v, want only human_decision note", alerts)
	}
	if !alerts[0].NeedsHuman {
		t.Fatalf("human_decision safety did not set NeedsHuman=true: %+v", alerts[0])
	}
	if alerts[0].NextOption != "" || alerts[0].Assessment != "" {
		t.Fatalf("strict mode leaked recommendations: %+v", alerts[0])
	}
}
