package attnengine

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sheathedsharp/option-berth/engine/internal/attn/model"
	"github.com/sheathedsharp/option-berth/engine/internal/runtimecore"
	"github.com/sheathedsharp/option-berth/engine/internal/state"
)

func TestObserveSavesHealthMoveWithoutActiveNotes(t *testing.T) {
	engine, store := newTestEngine(t, Options{})
	prev := WorktreeNotes{WorktreeRoot: testRoot, WorldRevision: "rev-a", WorldHealth: runtimecore.WorldDegraded}
	if err := store.Save(prev); err != nil {
		t.Fatal(err)
	}
	engine.Observe(healthyWorld("rev-b"))
	doc, err := store.Load(testRoot)
	if err != nil {
		t.Fatal(err)
	}
	if doc.WorldHealth != runtimecore.WorldHealthy || doc.WorldRevision != "rev-b" {
		t.Fatalf("doc after recovery = %+v", doc)
	}
}

func TestNoteNeedsDeliveryTracksTriageUpdates(t *testing.T) {
	note := Note{
		DeliveredRev: "rev-1",
		Triage:       &TriageResult{NextOption: "inspect_logs", Mode: string(model.ModeAssist)},
	}
	note.DeliveredSig = NoteDeliverySignature(note)
	note.DeliveredTriageSig = NoteTriageDeliverySignature(note)
	if NoteNeedsDelivery(note, "rev-1") {
		t.Fatal("fact and triage already delivered")
	}
	note.Triage.NextOption = "continue_without_action"
	if !NoteNeedsDelivery(note, "rev-1") {
		t.Fatal("triage change must require delivery")
	}
}

func TestTakeMidTurnBriefFollowsUpOnceAfterAsyncTriageArrives(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		// Decisions-protocol answer: no free-text Summary, only structured fields.
		_, _ = w.Write([]byte(`{"model":"jev-test","answers":{"task_relevant":{"type":"noul","noul":0.95},"needs_human":{"type":"noul","noul":0.85},"urgency":{"type":"score","score":0.9},"next_option":{"type":"choice","choice":"inspect_logs","confidence":0.9,"probabilities":{"inspect_logs":0.9,"continue_without_action":0.1}}}}`))
	}))
	defer server.Close()

	clock := newFakeClock()
	engine, store := newTestEngine(t, Options{Now: clock.now})
	// Deliver raw note BEFORE triage runs (simulates PostToolUse beating async triage).
	world := runtimecore.World{
		Schema:   runtimecore.WorldSchema,
		Revision: "rev-1",
		Worktree: runtimecore.WorldIdentity{Group: "repo", Root: testRoot, Branch: "main"},
		Coverage: runtimecore.CoverageObservable,
		Health:   runtimecore.WorldBroken,
		Services: []runtimecore.ServiceRuntime{{Name: "api", State: runtimecore.ServiceCrashed}},
		Diagnosis: runtimecore.CausalDiagnosis{
			Healthy: false,
			RootCauses: []runtimecore.RootCause{{
				ID: "cause-api", Service: "api", Kind: runtimecore.DriftServiceCrashed,
				Severity: runtimecore.SeverityCritical, Summary: "crashed with exit code 1",
				Impacted: []string{"web", "gateway"}, FirstError: "Error: ECONNREFUSED 127.0.0.1:5432",
				Command: "oberth logs api --once",
			}},
		},
	}
	engine.Observe(world)

	first, ok := store.TakeMidTurnBrief(testRoot)
	if !ok {
		t.Fatal("expected initial fact brief")
	}
	if !strings.Contains(first.Text, "impacts web, gateway") {
		t.Fatalf("impacted services missing from brief: %q", first.Text)
	}
	if _, dup := store.TakeMidTurnBrief(testRoot); dup {
		t.Fatal("untriaged note delivered twice")
	}

	// Now start triage with decisions protocol (no Summary!).
	resolved := model.Resolved{
		Enabled: true, Endpoint: server.URL, Model: "jev-test", Key: "k",
		Protocol: string(model.ProtocolDecisions), Mode: string(model.ModeAssist),
		Timeout: 5 * time.Second, IncludeErrorLine: true,
	}
	engine2 := New(Options{
		Home: store.Home, Resolve: func() model.Resolved { return resolved },
		HTTPClient: server.Client(), Workers: 1, Now: clock.now,
	})
	defer engine2.Stop()
	engine2.Start(context.Background())
	engine2.Observe(world)

	waitFor(t, "async decisions triage attached", func() bool {
		doc, err := store.Load(testRoot)
		return err == nil && len(ActiveNotes(doc)) == 1 && ActiveNotes(doc)[0].Triage != nil
	})

	second, ok := store.TakeMidTurnBrief(testRoot)
	if !ok {
		t.Fatal("expected one follow-up brief after decisions triage arrived")
	}
	if !strings.Contains(second.Text, "[HUMAN_DECISION]") || !strings.Contains(second.Text, "Triage: inspect_logs") {
		t.Fatalf("structured decisions triage missing from follow-up brief: %q", second.Text)
	}
	if !strings.Contains(second.Text, "ECONNREFUSED") {
		t.Fatalf("first error lost from follow-up brief: %q", second.Text)
	}
	if _, third := store.TakeMidTurnBrief(testRoot); third {
		t.Fatal("triaged note delivered a third time")
	}
}

func TestBriefTextNeverWipesFirstErrorWhileRenderingStructuredTags(t *testing.T) {
	longErr := "FATAL_MARKER_" + strings.Repeat("x", 220)
	urg, hum := 0.92, 0.10
	doc := WorktreeNotes{WorldHealth: runtimecore.WorldBroken}
	notes := []Note{{
		Service: "orders", Summary: "manifest changed since this run started",
		Impacted: []string{"gateway"}, FirstError: longErr,
		Command: "oberth restart --only orders", Safety: runtimecore.SafetyLocalRestart,
		Triage: &TriageResult{
			Mode: string(model.ModeReconcile), NextOption: "restart_service",
			Urgency: &urg, NeedsHuman: &hum, AutoReconcileEligible: true,
			Summary: strings.Repeat("assessment detail ", 10),
		},
	}}
	text := briefText(doc, notes)
	if briefRuneLen(text) > maxBriefRunes {
		t.Fatalf("brief = %d runes > %d: %q", briefRuneLen(text), maxBriefRunes, text)
	}
	if !strings.Contains(text, "[reconcile-eligible]") {
		t.Fatalf("reconcile tag missing: %q", text)
	}
	if !strings.Contains(text, "FATAL_MARKER_") {
		t.Fatalf("first error wiped out: %q", text)
	}
	if !strings.Contains(text, "Triage: restart_service") {
		t.Fatalf("structured next_option missing: %q", text)
	}
}

func TestShouldDeferMidTurnRespectsCriticalAndHuman(t *testing.T) {
	low := 0.1
	note := Note{
		Severity: runtimecore.SeverityWarning,
		Triage:   &TriageResult{TaskRelevant: &low},
	}
	if !ShouldDeferMidTurn(note) {
		t.Fatal("low relevance warning should defer")
	}
	if NoteEligibleForStopDelivery(note) {
		t.Fatal("deferred low relevance warning must not block stop")
	}
	note.Severity = runtimecore.SeverityCritical
	if ShouldDeferMidTurn(note) {
		t.Fatal("critical must not defer")
	}
	note.Severity = runtimecore.SeverityWarning
	note.Safety = runtimecore.SafetyHumanDecision
	if ShouldDeferMidTurn(note) {
		t.Fatal("human decision must not defer")
	}
	if !NoteEligibleForStopDelivery(note) {
		t.Fatal("human decision must be eligible for stop delivery")
	}
}

func TestRecordFocusMergesPreservesAndExpires(t *testing.T) {
	store := NoteStore{Home: t.TempDir()}
	now := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	if err := store.RecordFocus(testRoot, []string{"api"}, now); err != nil {
		t.Fatal(err)
	}
	// Touching a second service merges with existing focus, most recent first.
	if err := store.RecordFocus(testRoot, []string{"web"}, now.Add(10*time.Second)); err != nil {
		t.Fatal(err)
	}
	doc, err := store.Load(testRoot)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(doc.Focus.Services, []string{"web", "api"}) {
		t.Fatalf("merged focus = %v, want [web api]", doc.Focus.Services)
	}
	// After FocusTTL, old services expire when new focus is recorded.
	if err := store.RecordFocus(testRoot, []string{"worker"}, now.Add(FocusTTL+time.Minute)); err != nil {
		t.Fatal(err)
	}
	doc, _ = store.Load(testRoot)
	if !reflect.DeepEqual(doc.Focus.Services, []string{"worker"}) {
		t.Fatalf("focus after expiry = %v, want [worker]", doc.Focus.Services)
	}
}

func TestHeterogeneousNotesGetIndependentTriageAndSafetyFloor(t *testing.T) {
	var seenTargets []string
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var req map[string]any
		_ = json.Unmarshal(raw, &req)
		stateObj, _ := req["state"].(map[string]any)
		targetObj, _ := stateObj["target"].(map[string]any)
		svc, _ := targetObj["service"].(string)
		seenTargets = append(seenTargets, svc)

		if svc == "webhooks" {
			// Model erroneously under-estimates needs_human on foreign port conflict.
			_, _ = w.Write([]byte(`{"model":"jev-test","answers":{"task_relevant":{"type":"noul","noul":0.2},"needs_human":{"type":"noul","noul":0.25},"urgency":{"type":"score","score":0.4},"next_option":{"type":"choice","choice":"ask_user_for_context","confidence":0.9,"probabilities":{"ask_user_for_context":0.9,"continue_without_action":0.1}}}}`))
			return
		}
		_, _ = w.Write([]byte(`{"model":"jev-test","answers":{"task_relevant":{"type":"noul","noul":0.95},"needs_human":{"type":"noul","noul":0.1},"urgency":{"type":"score","score":0.8},"next_option":{"type":"choice","choice":"restart_service","confidence":0.9,"probabilities":{"restart_service":0.9,"inspect_logs":0.05,"continue_without_action":0.05}}}}`))
	}))
	defer server.Close()

	resolved := model.Resolved{
		Enabled: true, Endpoint: server.URL, Model: "jev-test", Key: "k",
		Protocol: string(model.ProtocolDecisions), Mode: string(model.ModeReconcile),
		Timeout: 5 * time.Second, IncludeErrorLine: true,
	}
	engine, store := newTestEngine(t, Options{
		Resolve: func() model.Resolved { return resolved }, HTTPClient: server.Client(), Workers: 1,
	})
	engine.Start(context.Background())

	mixed := runtimecore.World{
		Schema:   runtimecore.WorldSchema,
		Revision: "rev-mixed",
		Worktree: runtimecore.WorldIdentity{Group: "repo", Root: testRoot, Branch: "feat/orders"},
		Coverage: runtimecore.CoverageObservable,
		Health:   runtimecore.WorldBroken,
		Services: []runtimecore.ServiceRuntime{
			{Name: "webhooks", State: runtimecore.ServicePortConflict, PortHolder: &state.PortHolder{Kind: state.PortHolderUnknown}},
			{Name: "orders", State: runtimecore.ServiceReady, Drifts: []runtimecore.Drift{{
				Kind: runtimecore.DriftManifestStale, Severity: runtimecore.SeverityWarning,
				Summary: "manifest changed", Command: "oberth restart --only orders",
			}}},
		},
		Diagnosis: runtimecore.CausalDiagnosis{
			Healthy: false,
			RootCauses: []runtimecore.RootCause{{
				ID: "port-webhooks", Service: "webhooks", Kind: runtimecore.DriftPortOccupied,
				Severity: runtimecore.SeverityCritical, Summary: "port held by foreign python",
				Command: "oberth status --json",
			}},
		},
	}
	engine.Observe(mixed)

	waitFor(t, "both heterogeneous notes triaged", func() bool {
		doc, err := store.Load(testRoot)
		if err != nil || len(ActiveNotes(doc)) != 2 {
			return false
		}
		for _, n := range ActiveNotes(doc) {
			if n.Triage == nil {
				return false
			}
		}
		return true
	})

	doc, _ := store.Load(testRoot)
	byService := map[string]Note{}
	for _, n := range ActiveNotes(doc) {
		byService[n.Service] = n
	}
	wh := byService["webhooks"]
	if wh.Triage.NeedsHuman == nil || *wh.Triage.NeedsHuman < 0.85 {
		t.Fatalf("human_decision safety floor not enforced: %+v", wh.Triage)
	}
	if wh.Triage.AutoReconcileEligible {
		t.Fatal("foreign port conflict marked reconcile-eligible")
	}
	ord := byService["orders"]
	if !ord.Triage.AutoReconcileEligible || ord.Triage.NextOption != "restart_service" {
		t.Fatalf("local manifest_stale note should be reconcile-eligible: %+v", ord.Triage)
	}
	if len(seenTargets) != 2 {
		t.Fatalf("seenTargets = %v, want 2 independent calls", seenTargets)
	}
}

func TestStrictModeStripsActionRecommendations(t *testing.T) {
	server := triageServer(t, new(atomic.Int32), func(int32) string {
		return standardReadOnlyTriageJSON
	})
	defer server.Close()

	engine, store := newTestEngine(t, Options{
		Resolve: func() model.Resolved { return resolvedAt(server.URL, model.ModeStrict) }, HTTPClient: server.Client(), Workers: 1,
	})
	engine.Start(context.Background())
	engine.Observe(healthFailingOnlyWorld("rev-strict"))
	waitFor(t, "strict triage", func() bool {
		doc, err := store.Load(testRoot)
		return err == nil && len(ActiveNotes(doc)) == 1 && ActiveNotes(doc)[0].Triage != nil
	})
	doc, _ := store.Load(testRoot)
	tr := ActiveNotes(doc)[0].Triage
	if tr.NextOption != "" || tr.Summary != "" || tr.AutoReconcileEligible {
		t.Fatalf("strict mode leaked recommendations: %+v", tr)
	}
}

func TestFocusChangeInvalidatesTriageCache(t *testing.T) {
	var calls atomic.Int32
	server := triageServer(t, &calls, func(int32) string { return standardReadOnlyTriageJSON })
	defer server.Close()

	clock := newFakeClock()
	engine, store := newTestEngine(t, Options{
		Resolve:        func() model.Resolved { return assistResolved(server.URL) },
		HTTPClient:     server.Client(),
		TriageCacheTTL: time.Hour,
		Now:            clock.now,
		Workers:        1,
	})
	engine.Start(context.Background())
	engine.Observe(healthFailingOnlyWorld("rev-1"))
	waitFor(t, "initial triage", func() bool {
		doc, err := store.Load(testRoot)
		return err == nil && len(ActiveNotes(doc)) == 1 && ActiveNotes(doc)[0].Triage != nil
	})
	if calls.Load() != 1 {
		t.Fatalf("initial calls = %d, want 1", calls.Load())
	}

	// Change focus, resolve and reopen same finding -> cache miss, must retriage!
	if err := store.RecordFocus(testRoot, []string{"api"}, clock.now()); err != nil {
		t.Fatal(err)
	}
	engine.Observe(healthyWorld("rev-2"))
	engine.Observe(healthFailingOnlyWorld("rev-3"))
	waitFor(t, "retriage under new focus", func() bool { return calls.Load() == 2 })
}

func TestCoveragePartialAllowsAuthoritativeRunFailure(t *testing.T) {
	note := Note{Kind: runtimecore.DriftServiceCrashed}
	if !noteEligibleForCoverage(note, runtimecore.CoveragePartial) {
		t.Fatal("crash should triage under partial coverage")
	}
	note = Note{Kind: runtimecore.DriftHealthFailing}
	if noteEligibleForCoverage(note, runtimecore.CoveragePartial) {
		t.Fatal("health failing should not triage under partial coverage")
	}
}
