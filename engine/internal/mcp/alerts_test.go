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
	first, marks := sess.collect("/repo", doc)
	if len(first) != 1 || len(marks) != 1 || len(first[0].Impacted) != 1 || first[0].Impacted[0] != "web" {
		t.Fatalf("first alerts = %+v marks = %+v", first, marks)
	}
	if dup, _ := sess.collect("/repo", doc); len(dup) != 0 {
		t.Fatalf("unchanged note re-emitted: %+v", dup)
	}

	// Decisions-protocol triage arrives (no Summary, only structured fields).
	urg, rel, hum := 0.9, 0.95, 0.2
	doc.Notes[0].Triage = &attn.LiveNoteTriage{
		Mode: "reconcile", NextOption: "restart_service",
		Urgency: &urg, TaskRelevant: &rel, NeedsHuman: &hum,
		AutoReconcileEligible: true,
	}
	second, _ := sess.collect("/repo", doc)
	if len(second) != 1 {
		t.Fatalf("structured triage update was not emitted: %+v", second)
	}
	if second[0].NextOption != "restart_service" || !second[0].AutoReconcileEligible {
		t.Fatalf("structured fields missing: %+v", second[0])
	}
	if dup, _ := sess.collect("/repo", doc); len(dup) != 0 {
		t.Fatalf("unchanged triaged note re-emitted: %+v", dup)
	}
}

func TestAlertSessionDoesNotRedeliverAcrossWorldRevisions(t *testing.T) {
	sess := newAlertSession()
	doc := attn.LiveNotesDocument{
		WorldRevision: "rev-1",
		Notes: []attn.LiveNote{{
			ID: "cause:7e78e1094447e5b1", WorldRevision: "rev-1",
			Severity: "critical", Service: "svc-webhooks", Kind: "port_occupied",
			Summary: "port 25473 is held by pid 2047 (/usr/bin/python3)",
			Safety:  "human_decision", Command: "oberth kill 25473 && oberth up --only svc-webhooks --wait",
			Impacted: []string{"bff-admin", "edge-proxy"},
		}},
	}
	first, _ := sess.collect("/repo", doc)
	if len(first) != 1 {
		t.Fatalf("initial alert = %+v, want 1", first)
	}
	// WorldRevision advances on unrelated service changes -> must NOT spam the same alert.
	for _, rev := range []string{"rev-2", "rev-3", "rev-4", "rev-5", "rev-6"} {
		doc.WorldRevision = rev
		doc.Notes[0].WorldRevision = rev
		if dup, _ := sess.collect("/repo", doc); len(dup) != 0 {
			t.Fatalf("unchanged alert spammed on %s: %+v", rev, dup)
		}
	}
	// Redundant human_decision triage confirmation must NOT re-emit either.
	high, rel := 0.93, 0.49
	doc.Notes[0].Triage = &attn.LiveNoteTriage{
		Mode: "assist", NeedsHuman: &high, TaskRelevant: &rel, NextOption: "ask_user_for_context",
	}
	if dup, _ := sess.collect("/repo", doc); len(dup) != 0 {
		t.Fatalf("redundant human_decision triage re-emitted alert: %+v", dup)
	}
}

func TestAlertSessionSkipsHookDeliveredNotesUntilRealEscalation(t *testing.T) {
	sess := newAlertSession()
	note := attn.LiveNote{
		ID: "cause:api", WorldRevision: "rev-1", Severity: "critical", Service: "api",
		Kind: "service_crashed", Summary: "crashed with exit code 1",
		Safety: "read_only", Command: "oberth logs api --once",
	}
	note.DeliveredSig = attn.LiveNoteContentSignature(note)
	doc := attn.LiveNotesDocument{WorldRevision: "rev-1", Notes: []attn.LiveNote{note}}

	if got, _ := sess.collect("/repo", doc); len(got) != 0 {
		t.Fatalf("hook-delivered note re-emitted by MCP: %+v", got)
	}

	// Genuine triage escalation (needs_human >= 0.5 on read_only note) IS emitted once.
	high := 0.85
	doc.Notes[0].Triage = &attn.LiveNoteTriage{
		Mode: "assist", NeedsHuman: &high, NextOption: "ask_user_for_context",
	}
	got, marks := sess.collect("/repo", doc)
	if len(got) != 1 || len(marks) != 1 || marks[0].TriageSig == "" {
		t.Fatalf("escalation not emitted/marked: alerts=%+v marks=%+v", got, marks)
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
	alerts, _ := sess.collect("/repo", doc)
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
		t.Fatal("critical note without unrelated focus must never defer on the pending holdback")
	}

	// Isolated leaf critical outside active focus MAY defer for triage and on low relevance.
	focus := &attn.LiveWorktreeFocus{Services: []string{"svc-pricing"}}
	leaf := attn.LiveNote{
		ID: "n-leaf", Severity: "critical", Service: "worker-telemetry",
		Safety: "read_only", TriagePendingUntil: future,
	}
	if !deferMCPAlertWithFocusAt(leaf, focus, now) {
		t.Fatal("isolated leaf critical outside focus should defer while triage is pending")
	}
	low, lowHum := 0.1, 0.1
	leaf.Triage = &attn.LiveNoteTriage{Mode: "assist", TaskRelevant: &low, NeedsHuman: &lowHum, FocusDigest: "unrelated"}
	if !deferMCPAlertWithFocusAt(leaf, focus, now) {
		t.Fatal("low-relevance isolated leaf critical outside focus should stay deferred")
	}
	cascading := leaf
	cascading.Impacted = []string{"svc-pricing"}
	if deferMCPAlertWithFocusAt(cascading, focus, now) {
		t.Fatal("cascading critical fault must never defer")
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
	if got, _ := sess.collect("/repo", doc); len(got) != 0 {
		t.Fatalf("pending note emitted before triage settled: %+v", got)
	}

	past := time.Now().UTC().Add(-time.Second).Format(time.RFC3339Nano)
	doc.Notes[0].TriagePendingUntil = past
	if got, _ := sess.collect("/repo", doc); len(got) != 1 || got[0].ID != "n-pending" {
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
			Safety: "read_only", Command: "oberth logs api --once",
			Triage: &attn.LiveNoteTriage{
				Mode: "assist", TaskRelevant: &relevant, NeedsHuman: &needs,
				NextOption: "inspect_logs", Summary: "first wording",
			},
		}},
	}
	if got, _ := sess.collect("/repo", doc); len(got) != 1 {
		t.Fatalf("initial alert not emitted: %+v", got)
	}
	doc.Notes[0].Triage.Summary = "entirely reworded assessment"
	if got, _ := sess.collect("/repo", doc); len(got) != 0 {
		t.Fatalf("summary-only triage change re-delivered the alert: %+v", got)
	}
	doc.Notes[0].Triage.NextOption = "ask_user_for_context"
	if got, _ := sess.collect("/repo", doc); len(got) != 1 {
		t.Fatalf("structured triage change was not delivered: %+v", got)
	}
}
