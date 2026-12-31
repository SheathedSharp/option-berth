package attnengine

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sheathedsharp/option-berth/engine/internal/attn"
	"github.com/sheathedsharp/option-berth/engine/internal/runtimecore"
)

func brokenWorld(root, revision string) runtimecore.World {
	return runtimecore.World{
		Schema:   runtimecore.WorldSchema,
		Revision: revision,
		Worktree: runtimecore.WorldIdentity{Group: "demo", Root: root, Branch: "main"},
		Coverage: runtimecore.CoverageObservable,
		Health:   runtimecore.WorldBroken,
		Services: []runtimecore.ServiceRuntime{{Name: "api", State: runtimecore.ServiceCrashed}},
		Diagnosis: runtimecore.CausalDiagnosis{
			Healthy: false,
			RootCauses: []runtimecore.RootCause{{
				ID: "cause-api", Service: "api", Kind: runtimecore.DriftServiceCrashed,
				Severity: runtimecore.SeverityCritical, Summary: "crashed with exit code 1",
				Impacted:   []string{"web"},
				FirstError: "Error: token=secret123 at /Users/alice/app.env",
				Command:    "oberth logs api --once",
			}},
		},
	}
}

func healthyWorld(root, revision string) runtimecore.World {
	return runtimecore.World{
		Schema:   runtimecore.WorldSchema,
		Revision: revision,
		Worktree: runtimecore.WorldIdentity{Group: "demo", Root: root, Branch: "main"},
		Coverage: runtimecore.CoverageObservable,
		Health:   runtimecore.WorldHealthy,
		Services: []runtimecore.ServiceRuntime{{Name: "api", State: runtimecore.ServiceReady, Ready: true}},
		Diagnosis: runtimecore.CausalDiagnosis{
			Healthy: true,
		},
	}
}

func TestEngineObserveHealthyWorktreeWritesNothing(t *testing.T) {
	home := t.TempDir()
	root := filepath.Join(t.TempDir(), "repo")
	e := New(Options{Home: home})
	e.Observe(healthyWorld(root, "rev-1"))
	if _, err := os.Stat(NotesPath(home, root)); !os.IsNotExist(err) {
		t.Fatalf("healthy worktree unexpectedly wrote notes file: err=%v", err)
	}
}

func TestEngineObserveLifecycleDerivesRedactsDeliversResolvesAndReopens(t *testing.T) {
	home := t.TempDir()
	root := filepath.Join(t.TempDir(), "repo")
	now := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	e := New(Options{Home: home, Now: func() time.Time { return now }})

	// 1. Broken world creates an open note with redacted first_error.
	e.Observe(brokenWorld(root, "rev-1"))
	doc, err := e.Store().Load(root)
	if err != nil {
		t.Fatal(err)
	}
	active := ActiveNotes(doc)
	if len(active) != 1 || active[0].Status != NoteOpen {
		t.Fatalf("active notes = %+v, want 1 open", active)
	}
	if strings.Contains(active[0].FirstError, "secret123") || strings.Contains(active[0].FirstError, "/Users/alice") {
		t.Fatalf("FirstError leaked secret/path: %q", active[0].FirstError)
	}

	// 2. PostToolUse brief delivers once and deduplicates across unrelated world revisions.
	brief, ok := e.Store().TakeMidTurnBrief(root)
	if !ok || !strings.Contains(brief.Text, "crashed with exit code 1") {
		t.Fatalf("first brief = (%+v, %v)", brief, ok)
	}
	if _, dup := e.Store().TakeMidTurnBrief(root); dup {
		t.Fatal("same revision delivered twice")
	}
	now = now.Add(5 * time.Second)
	e.Observe(brokenWorld(root, "rev-2"))
	if _, dup := e.Store().TakeMidTurnBrief(root); dup {
		t.Fatal("unchanged finding re-delivered after unrelated revision bump")
	}

	// 3. Recovery resolves the note.
	now = now.Add(5 * time.Second)
	e.Observe(healthyWorld(root, "rev-3"))
	doc, err = e.Store().Load(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(ActiveNotes(doc)) != 0 || len(ResolvedNotes(doc)) != 1 {
		t.Fatalf("after recovery: active=%d resolved=%d", len(ActiveNotes(doc)), len(ResolvedNotes(doc)))
	}

	// 4. Same fault recurring reopens with a fresh delivery cursor.
	now = now.Add(5 * time.Second)
	e.Observe(brokenWorld(root, "rev-4"))
	brief, ok = e.Store().TakeMidTurnBrief(root)
	if !ok {
		t.Fatal("reopened fault was not delivered")
	}
}

func TestSharedMCPAndHookDeliveryCursorPreventsDuplicateDelivery(t *testing.T) {
	home := t.TempDir()
	root := filepath.Join(t.TempDir(), "repo")
	now := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	e := New(Options{Home: home, Now: func() time.Time { return now }})
	e.Observe(brokenWorld(root, "rev-1"))

	live := attn.ReadLiveNotes(home, root)
	if len(live.Notes) != 1 {
		t.Fatalf("live notes = %+v", live.Notes)
	}
	mark := attn.DeliveredNoteMark{
		ID:            live.Notes[0].ID,
		WorldRevision: live.WorldRevision,
		ContentSig:    attn.LiveNoteContentSignature(live.Notes[0]),
	}
	if err := e.Store().MarkNotesDelivered(root, []attn.DeliveredNoteMark{mark}, now); err != nil {
		t.Fatal(err)
	}
	if brief, ok := e.Store().TakeMidTurnBrief(root); ok {
		t.Fatalf("hook re-delivered note already delivered by MCP: %+v", brief)
	}
}

func TestFocusPolicySuppressesUnfocusedStalenessAndHonorsMuteAndAlwaysAlert(t *testing.T) {
	home := t.TempDir()
	root := filepath.Join(t.TempDir(), "repo")
	now := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	e := New(Options{Home: home, Now: func() time.Time { return now }})

	world := runtimecore.World{
		Schema:   runtimecore.WorldSchema,
		Revision: "rev-1",
		Worktree: runtimecore.WorldIdentity{Group: "demo", Root: root},
		Health:   runtimecore.WorldDrifted,
		Services: []runtimecore.ServiceRuntime{
			{
				Name: "svc-unrelated",
				Drifts: []runtimecore.Drift{{
					Kind:     runtimecore.DriftCodeStale,
					Severity: runtimecore.SeverityWarning,
					Summary:  "code changed since start",
					Command:  "oberth restart --only svc-unrelated",
				}},
			},
			{
				Name: "metrics-telemetry",
				Drifts: []runtimecore.Drift{{
					Kind:     runtimecore.DriftCodeStale,
					Severity: runtimecore.SeverityWarning,
					Summary:  "code changed since start",
					Command:  "oberth restart --only metrics-telemetry",
				}},
			},
		},
	}
	e.Observe(world)
	if err := e.Store().RecordFocusSignal(root, FocusSignal{
		Services: []string{"svc-pricing"},
		Files:    []string{filepath.Join(root, "services/pricing/main.go"), "/etc/passwd"},
		TaskHint: "Fix pricing token=secret99",
	}, now); err != nil {
		t.Fatal(err)
	}

	doc, err := e.Store().Load(root)
	if err != nil {
		t.Fatal(err)
	}
	if doc.Focus == nil || len(doc.Focus.TouchedFiles) != 1 || doc.Focus.TouchedFiles[0] != "services/pricing/main.go" {
		t.Fatalf("focus files = %+v", doc.Focus)
	}
	if strings.Contains(doc.Focus.TaskHint, "secret99") {
		t.Fatalf("focus task hint leaked secret: %q", doc.Focus.TaskHint)
	}

	// Unfocused mechanical staleness is deferred by default.
	if brief, ok := e.Store().TakeMidTurnBriefWithPolicy(root, nil, attn.DefaultDeliveryPolicy()); ok {
		t.Fatalf("unfocused staleness was not deferred: %+v", brief)
	}

	// always_alert overrides focus deferral.
	pol := attn.DefaultDeliveryPolicy()
	pol.AlwaysAlert = []string{"svc-unrelated"}
	pol.MuteServices = []string{"*-telemetry"}
	brief, ok := e.Store().TakeMidTurnBriefWithPolicy(root, nil, pol)
	if !ok || !strings.Contains(brief.Text, "svc-unrelated") || strings.Contains(brief.Text, "metrics-telemetry") {
		t.Fatalf("brief = (%+v, %v), want only svc-unrelated", brief, ok)
	}
}

func TestBriefTextOverflowPointsToOberthStatus(t *testing.T) {
	notes := make([]Note, 0, 5)
	for i := 0; i < 5; i++ {
		notes = append(notes, Note{
			ID:       "cause:svc-" + string(rune('a'+i)),
			Service:  "svc-" + string(rune('a'+i)),
			Severity: runtimecore.SeverityCritical,
			Summary:  "crashed with exit code 1",
			Command:  "oberth logs svc --once",
		})
	}
	text, shown := briefText(WorktreeNotes{WorldHealth: runtimecore.WorldBroken}, notes)
	if shown <= 0 || shown > 3 {
		t.Fatalf("unexpected delivery count %d", shown)
	}
	if !strings.Contains(text, "`oberth status`") {
		t.Fatalf("overflow brief missing `oberth status`: %q", text)
	}
	if strings.Contains(text, "oberth attn") {
		t.Fatalf("brief must not mention removed oberth attn: %q", text)
	}
}
