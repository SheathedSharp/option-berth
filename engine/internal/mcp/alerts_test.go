package mcp

import (
	"testing"

	"github.com/sheathedsharp/option-berth/engine/internal/attn"
)

func TestAlertSessionSurfacesFindingsAndDeduplicates(t *testing.T) {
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

	// Substantive content change re-emits once.
	doc.Notes[0].Summary = "crashed with exit code 2"
	second, _ := sess.collect("/repo", doc)
	if len(second) != 1 || second[0].Summary != "crashed with exit code 2" {
		t.Fatalf("changed finding not re-emitted: %+v", second)
	}
	if dup, _ := sess.collect("/repo", doc); len(dup) != 0 {
		t.Fatalf("unchanged updated note re-emitted: %+v", dup)
	}
}

func TestAlertSessionDoesNotRedeliverAcrossWorldRevisions(t *testing.T) {
	sess := newAlertSession()
	doc := attn.LiveNotesDocument{
		WorldRevision: "rev-1",
		Notes: []attn.LiveNote{{
			ID: "cause:7e78e1094447e5b1", WorldRevision: "rev-1",
			Severity: "critical", Service: "svc-webhooks", Kind: "port_occupied",
			Summary:  "port 25473 is held by pid 2047 (/usr/bin/python3)",
			Safety:   "human_decision",
			Command:  "oberth kill 25473 && oberth up --only svc-webhooks --wait",
			Impacted: []string{"bff-admin", "edge-proxy"},
		}},
	}
	first, _ := sess.collect("/repo", doc)
	if len(first) != 1 || !first[0].NeedsHuman {
		t.Fatalf("initial alert = %+v, want 1 with NeedsHuman=true", first)
	}
	for _, rev := range []string{"rev-2", "rev-3", "rev-4", "rev-5"} {
		doc.WorldRevision = rev
		doc.Notes[0].WorldRevision = rev
		if dup, _ := sess.collect("/repo", doc); len(dup) != 0 {
			t.Fatalf("unchanged alert spammed on %s: %+v", rev, dup)
		}
	}
}

func TestAlertSessionSkipsHookDeliveredNotesUntilContentChanges(t *testing.T) {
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

	doc.Notes[0].Summary = "crashed with exit code 137"
	got, marks := sess.collect("/repo", doc)
	if len(got) != 1 || len(marks) != 1 {
		t.Fatalf("changed finding not emitted: alerts=%+v marks=%+v", got, marks)
	}
}

func TestAlertSessionAppliesDeterministicFocusAndSafetyFloors(t *testing.T) {
	sess := newAlertSession()
	doc := attn.LiveNotesDocument{
		WorldRevision: "rev-1",
		Focus:         &attn.LiveWorktreeFocus{Services: []string{"svc-pricing"}},
		Notes: []attn.LiveNote{
			{
				ID: "drift:noise", Severity: "warning", Service: "svc-shipping",
				Kind: "code_stale", Summary: "code stale", Safety: "local_restart",
			},
			{
				ID: "cause:foreign", Severity: "high", Service: "svc-webhooks",
				Kind: "port_occupied", Summary: "port held by foreign pid", Safety: "human_decision",
			},
		},
	}
	alerts, _ := sess.collect("/repo", doc)
	if len(alerts) != 1 || alerts[0].ID != "cause:foreign" || !alerts[0].NeedsHuman {
		t.Fatalf("alerts = %+v, want only human_decision note", alerts)
	}
}
