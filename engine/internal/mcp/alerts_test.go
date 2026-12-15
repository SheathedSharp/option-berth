package mcp

import (
	"testing"
	"time"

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

func TestDeferMCPAlertHoldsPendingNotesOnlyUntilDeadlineAndNeverCritical(t *testing.T) {
	now := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	future := now.Add(8 * time.Second).Format(time.RFC3339Nano)
	note := attn.LiveNote{ID: "n1", Severity: "warning", Summary: "health failing", TriagePendingUntil: future}
	if !deferMCPAlertAt(note, now) {
		t.Fatal("pending note should be held back before its deadline")
	}
	if deferMCPAlertAt(note, now.Add(8*time.Second)) {
		t.Fatal("pending note must fail open at its deadline")
	}
	if deferMCPAlertAt(note, now.Add(9*time.Second)) {
		t.Fatal("pending note must fail open past its deadline")
	}

	critical := note
	critical.Severity = "critical"
	if deferMCPAlertAt(critical, now) {
		t.Fatal("critical note must never defer on the pending holdback")
	}

	human := note
	human.Safety = "human_decision"
	if deferMCPAlertAt(human, now) {
		t.Fatal("human_decision note must never defer on the pending holdback")
	}

	malformed := note
	malformed.TriagePendingUntil = "not-a-time"
	if deferMCPAlertAt(malformed, now) {
		t.Fatal("unparseable pending deadline must fail open")
	}

	low, needs := 0.1, 0.2
	triaged := attn.LiveNote{
		ID: "n2", Severity: "warning", TriagePendingUntil: future,
		Triage: &attn.LiveNoteTriage{Mode: "assist", TaskRelevant: &low, NeedsHuman: &needs},
	}
	if !deferMCPAlertAt(triaged, now) {
		t.Fatal("low relevance triage should still defer")
	}
	triaged.Safety = "human_decision"
	if deferMCPAlertAt(triaged, now) {
		t.Fatal("human_decision must bypass low relevance deferral")
	}
}

func TestAlertSessionHoldsPendingNoteUntilDeadline(t *testing.T) {
	sess := newAlertSession()
	future := time.Now().UTC().Add(time.Hour).Format(time.RFC3339Nano)
	doc := attn.LiveNotesDocument{
		WorldRevision: "rev-1",
		Notes: []attn.LiveNote{{
			ID: "n-pending", Severity: "warning", Service: "web",
			Summary: "health check failing", TriagePendingUntil: future,
		}},
	}
	if got := sess.collect("/repo", doc); len(got) != 0 {
		t.Fatalf("pending note emitted before triage settled: %+v", got)
	}

	past := time.Now().UTC().Add(-time.Second).Format(time.RFC3339Nano)
	doc.Notes[0].TriagePendingUntil = past
	if got := sess.collect("/repo", doc); len(got) != 1 || got[0].ID != "n-pending" {
		t.Fatalf("past-deadline note did not fail open: %+v", got)
	}
}

func TestAlertSessionDedupeIgnoresSummaryOnlyTriageChange(t *testing.T) {
	sess := newAlertSession()
	relevant, needs := 0.9, 0.2
	doc := attn.LiveNotesDocument{
		WorldRevision: "rev-1",
		Notes: []attn.LiveNote{{
			ID: "n1", Severity: "high", Service: "api", Summary: "api crashed",
			Triage: &attn.LiveNoteTriage{
				Mode: "assist", TaskRelevant: &relevant, NeedsHuman: &needs,
				NextOption: "inspect_logs", Summary: "first wording",
			},
		}},
	}
	if got := sess.collect("/repo", doc); len(got) != 1 {
		t.Fatalf("initial alert not emitted: %+v", got)
	}
	doc.Notes[0].Triage.Summary = "entirely reworded assessment"
	if got := sess.collect("/repo", doc); len(got) != 0 {
		t.Fatalf("summary-only triage change re-delivered the alert: %+v", got)
	}
	doc.Notes[0].Triage.NextOption = "ask_user_for_context"
	if got := sess.collect("/repo", doc); len(got) != 1 {
		t.Fatalf("structured triage change was not delivered: %+v", got)
	}
}
