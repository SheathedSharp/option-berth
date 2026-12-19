package attnengine

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sheathedsharp/option-berth/engine/internal/attn"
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
		Safety:       runtimecore.SafetyReadOnly,
		Command:      "oberth logs api --once",
		DeliveredRev: "rev-1",
		Triage:       &TriageResult{NextOption: "inspect_logs", Mode: string(model.ModeAssist)},
	}
	note.DeliveredSig = NoteDeliverySignature(note)
	note.DeliveredTriageSig = NoteTriageDeliverySignature(note)
	if NoteNeedsDelivery(note, "rev-1") {
		t.Fatal("fact and redundant triage confirmation must not require delivery")
	}
	// Downgrading to continue_without_action must not re-interrupt the agent.
	note.Triage.NextOption = "continue_without_action"
	if NoteNeedsDelivery(note, "rev-1") {
		t.Fatal("downgrade to continue_without_action must not require re-delivery")
	}
	// Escalating to an actionable recommendation MUST trigger follow-up delivery.
	note.Triage.NextOption = "ask_user_for_context"
	if !NoteNeedsDelivery(note, "rev-1") {
		t.Fatal("triage escalation must require delivery")
	}
}

func TestRedundantTriageConfirmationDoesNotRedeliver(t *testing.T) {
	low, high := 0.15, 0.93
	// Read-only log note already carries `oberth logs`; confirming inspect_logs is redundant.
	readOnly := Note{
		Service: "svc-catalog", Safety: runtimecore.SafetyReadOnly,
		Command: "oberth logs svc-catalog --once", DeliveredRev: "rev-1",
	}
	readOnly.DeliveredSig = NoteDeliverySignature(readOnly)
	readOnly.Triage = &TriageResult{
		Mode: string(model.ModeAssist), NextOption: "inspect_logs", NeedsHuman: &low,
	}
	if NoteNeedsDelivery(readOnly, "rev-1") {
		t.Fatal("redundant inspect_logs confirmation re-delivered read-only log note")
	}

	// human_decision note already renders [HUMAN_DECISION]; confirming ask_user_for_context is redundant.
	humanNote := Note{
		Service: "svc-webhooks", Safety: runtimecore.SafetyHumanDecision,
		Command: "oberth kill 22850 && oberth up --only svc-webhooks --wait", DeliveredRev: "rev-1",
	}
	humanNote.DeliveredSig = NoteDeliverySignature(humanNote)
	humanNote.Triage = &TriageResult{
		Mode: string(model.ModeAssist), NextOption: "ask_user_for_context", NeedsHuman: &high,
	}
	if NoteNeedsDelivery(humanNote, "rev-1") {
		t.Fatal("redundant human_decision confirmation re-delivered port conflict note")
	}

	// Escalating a read-only note to needs_human >= 0.5 MUST still deliver.
	readOnly.Triage.NeedsHuman = &high
	if !NoteNeedsDelivery(readOnly, "rev-1") {
		t.Fatal("needs_human escalation on read-only note was not delivered")
	}
}

func TestIsolatedLeafCriticalOutsideFocusDefersWhileCascadingAndFocusedDoNot(t *testing.T) {
	now := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	future := now.Add(8 * time.Second).Format(time.RFC3339Nano)
	low, lowHuman := 0.12, 0.10
	focus := &WorktreeFocus{Services: []string{"svc-pricing"}}

	leaf := Note{
		Service: "worker-telemetry", Severity: runtimecore.SeverityCritical,
		Kind: runtimecore.DriftServiceCrashed, Safety: runtimecore.SafetyReadOnly,
		TriagePendingUntil: future,
	}
	if !ShouldDeferMidTurnWithFocus(leaf, focus, now) {
		t.Fatal("untriaged isolated leaf outside focus should wait briefly for triage")
	}
	// Once triaged low-relevance, isolated leaf outside focus stays deferred mid-turn and at Stop.
	leaf.Triage = &TriageResult{
		Mode: string(model.ModeAssist), TaskRelevant: &low, NeedsHuman: &lowHuman,
		NextOption: "continue_without_action", FocusDigest: "unrelated",
	}
	if !ShouldDeferMidTurnWithFocus(leaf, focus, now) {
		t.Fatal("low-relevance isolated leaf outside focus must defer mid-turn")
	}
	if NoteEligibleForStopDeliveryWithFocus(leaf, focus) {
		t.Fatal("low-relevance isolated leaf outside focus must not block Stop")
	}

	// Cascading critical fault (has impacted downstream services) NEVER defers.
	cascading := leaf
	cascading.Service = "svc-identity"
	cascading.Impacted = []string{"svc-catalog", "svc-pricing"}
	if ShouldDeferMidTurnWithFocus(cascading, focus, now) {
		t.Fatal("cascading critical fault must never defer")
	}

	// Focused critical leaf NEVER defers.
	focusedLeaf := leaf
	focusedLeaf.Service = "svc-pricing"
	focusedLeaf.Triage = nil
	if ShouldDeferMidTurnWithFocus(focusedLeaf, focus, now) {
		t.Fatal("focused critical service must never defer")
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

// gatedTriageServer blocks every answer until release is called, so a test can
// observe a note while asynchronous triage is still in flight.
func gatedTriageServer(t *testing.T, calls *atomic.Int32) (server *httptest.Server, release func()) {
	t.Helper()
	gate := make(chan struct{})
	var once sync.Once
	release = func() { once.Do(func() { close(gate) }) }
	server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		<-gate
		_, _ = io.Copy(io.Discard, r.Body)
		body, _ := json.Marshal(standardReadOnlyTriageJSON)
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":` + string(body) + `}}]}`))
	}))
	t.Cleanup(func() {
		release()
		server.Close()
	})
	return server, release
}

func TestTriagePendingHoldbackHoldsUntriagedNoteAndNeverExtends(t *testing.T) {
	var calls atomic.Int32
	server, release := gatedTriageServer(t, &calls)

	clock := newFakeClock()
	engine, store := newTestEngine(t, Options{
		Now:                clock.now,
		Resolve:            func() model.Resolved { return assistResolved(server.URL) },
		HTTPClient:         server.Client(),
		Workers:            1,
		TriagePendingGrace: 8 * time.Second,
	})
	engine.Start(context.Background())
	world := healthFailingOnlyWorld("rev-1")
	engine.Observe(world)

	doc, err := store.Load(testRoot)
	if err != nil {
		t.Fatal(err)
	}
	if len(ActiveNotes(doc)) != 1 {
		t.Fatalf("active notes = %+v, want 1", ActiveNotes(doc))
	}
	note := ActiveNotes(doc)[0]
	if note.Triage != nil {
		t.Fatalf("triage attached while provider is gated: %+v", note.Triage)
	}
	wantDeadline := clock.now().Add(8 * time.Second).Format(time.RFC3339Nano)
	if note.TriagePendingUntil != wantDeadline {
		t.Fatalf("pending deadline = %q, want %q", note.TriagePendingUntil, wantDeadline)
	}
	if !ShouldDeferMidTurnAt(note, clock.now().Add(7*time.Second)) {
		t.Fatal("pending note must be held back before its deadline")
	}
	if ShouldDeferMidTurnAt(note, clock.now().Add(8*time.Second)) {
		t.Fatal("pending note must fail open at its deadline")
	}
	if ShouldDeferMidTurnAt(note, clock.now().Add(9*time.Second)) {
		t.Fatal("pending note must fail open past its deadline")
	}
	critical := note
	critical.Severity = runtimecore.SeverityCritical
	if ShouldDeferMidTurnAt(critical, clock.now()) {
		t.Fatal("critical note must never defer on the pending holdback")
	}
	human := note
	human.Safety = runtimecore.SafetyHumanDecision
	if ShouldDeferMidTurnAt(human, clock.now()) {
		t.Fatal("human_decision note must never defer on the pending holdback")
	}

	// A rolling observation keeps the original deadline instead of extending it.
	clock.advance(3 * time.Second)
	engine.Observe(world)
	doc, err = store.Load(testRoot)
	if err != nil {
		t.Fatal(err)
	}
	again := ActiveNotes(doc)[0]
	if again.TriagePendingUntil != wantDeadline {
		t.Fatalf("rolling observe extended pending deadline: %q -> %q", wantDeadline, again.TriagePendingUntil)
	}

	release()
	waitFor(t, "triage attached after holdback", func() bool {
		doc, err := store.Load(testRoot)
		return err == nil && len(ActiveNotes(doc)) == 1 && ActiveNotes(doc)[0].Triage != nil
	})
	doc, err = store.Load(testRoot)
	if err != nil {
		t.Fatal(err)
	}
	triaged := ActiveNotes(doc)[0]
	if triaged.TriagePendingUntil != "" {
		t.Fatalf("pending deadline survived triage attach: %q", triaged.TriagePendingUntil)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("provider calls = %d, want 1 after coalesced follow-up saw nothing left to triage", got)
	}
}

func TestTriagePendingSkipsCriticalAndHumanDecisionNotes(t *testing.T) {
	var calls atomic.Int32
	server, _ := gatedTriageServer(t, &calls)

	clock := newFakeClock()
	engine, store := newTestEngine(t, Options{
		Now:                clock.now,
		Resolve:            func() model.Resolved { return assistResolved(server.URL) },
		HTTPClient:         server.Client(),
		Workers:            1,
		TriagePendingGrace: 8 * time.Second,
	})
	engine.Start(context.Background())
	world := runtimecore.World{
		Schema:   runtimecore.WorldSchema,
		Revision: "rev-pending-mixed",
		Worktree: runtimecore.WorldIdentity{Group: "repo", Root: testRoot, Branch: "feat/attention"},
		Coverage: runtimecore.CoverageObservable,
		Health:   runtimecore.WorldBroken,
		Services: []runtimecore.ServiceRuntime{
			{Name: "api", State: runtimecore.ServiceCrashed},
			{Name: "webhooks", State: runtimecore.ServicePortConflict},
			{Name: "worker", State: runtimecore.ServiceReady},
		},
		Diagnosis: runtimecore.CausalDiagnosis{
			Healthy: false,
			RootCauses: []runtimecore.RootCause{
				{
					ID: "crash-api", Service: "api", Kind: runtimecore.DriftServiceCrashed,
					Severity: runtimecore.SeverityCritical, Summary: "api crashed",
					Command: "oberth logs api --once",
				},
				{
					ID: "port-webhooks", Service: "webhooks", Kind: runtimecore.DriftPortOccupied,
					Severity: runtimecore.SeverityHigh, Summary: "port held by foreign process",
					Command: "oberth status --json",
				},
				{
					ID: "health-worker", Service: "worker", Kind: runtimecore.DriftHealthFailing,
					Severity: runtimecore.SeverityHigh, Summary: "health check failing",
					Command: "oberth logs worker --once",
				},
			},
		},
	}
	engine.Observe(world)

	doc, err := store.Load(testRoot)
	if err != nil {
		t.Fatal(err)
	}
	byID := map[string]Note{}
	for _, note := range ActiveNotes(doc) {
		byID[note.ID] = note
	}
	if byID["cause:crash-api"].TriagePendingUntil != "" {
		t.Fatalf("critical note marked pending: %+v", byID["cause:crash-api"])
	}
	if byID["cause:port-webhooks"].TriagePendingUntil != "" {
		t.Fatalf("human_decision note marked pending: %+v", byID["cause:port-webhooks"])
	}
	if byID["cause:health-worker"].TriagePendingUntil == "" {
		t.Fatalf("ordinary untriaged note was not marked pending: %+v", byID["cause:health-worker"])
	}
}

func TestTriagePendingClearsWhenAttentionTurnsOff(t *testing.T) {
	var calls atomic.Int32
	server, _ := gatedTriageServer(t, &calls)
	var disabled atomic.Bool

	clock := newFakeClock()
	engine, store := newTestEngine(t, Options{
		Now: clock.now,
		Resolve: func() model.Resolved {
			r := assistResolved(server.URL)
			if disabled.Load() {
				r.Enabled = false
			}
			return r
		},
		HTTPClient:         server.Client(),
		Workers:            1,
		TriagePendingGrace: 8 * time.Second,
	})
	engine.Start(context.Background())
	world := healthFailingOnlyWorld("rev-1")
	engine.Observe(world)

	doc, err := store.Load(testRoot)
	if err != nil {
		t.Fatal(err)
	}
	if ActiveNotes(doc)[0].TriagePendingUntil == "" {
		t.Fatal("pending deadline was not set while Attention was enabled")
	}

	disabled.Store(true)
	engine.Observe(world)
	doc, err = store.Load(testRoot)
	if err != nil {
		t.Fatal(err)
	}
	if got := ActiveNotes(doc)[0].TriagePendingUntil; got != "" {
		t.Fatalf("pending deadline = %q after Attention turned off, want cleared", got)
	}
}

func TestTriagePendingClearsWhenTransportFails(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()

	clock := newFakeClock()
	engine, store := newTestEngine(t, Options{
		Now:                clock.now,
		Resolve:            func() model.Resolved { return assistResolved(server.URL) },
		HTTPClient:         server.Client(),
		Workers:            1,
		TriagePendingGrace: 8 * time.Second,
	})
	engine.Start(context.Background())
	engine.Observe(healthFailingOnlyWorld("rev-1"))

	waitFor(t, "pending deadline released after transport failure", func() bool {
		doc, err := store.Load(testRoot)
		if err != nil || len(ActiveNotes(doc)) != 1 {
			return false
		}
		note := ActiveNotes(doc)[0]
		return note.Triage == nil && note.TriagePendingUntil == ""
	})
}

func TestTakeMidTurnBriefHoldsPendingNoteOnlyUntilDeadline(t *testing.T) {
	store := NoteStore{Home: t.TempDir()}
	future := time.Now().UTC().Add(time.Minute).Format(time.RFC3339Nano)
	doc := WorktreeNotes{
		Schema: NotesSchema, WorktreeID: WorktreeID(testRoot), WorktreeRoot: testRoot,
		WorldRevision: "rev-1", WorldHealth: runtimecore.WorldBroken,
		Notes: []Note{{
			ID: "cause:health-worker", WorktreeID: WorktreeID(testRoot), WorktreeRoot: testRoot,
			Status: NoteOpen, Severity: runtimecore.SeverityHigh, Service: "worker",
			Kind: runtimecore.DriftHealthFailing, Summary: "health check failing",
			Safety: runtimecore.SafetyReadOnly, Command: "oberth logs worker --once",
			FirstSeen: future, LastSeen: future, TriagePendingUntil: future,
		}},
	}
	if err := store.Save(doc); err != nil {
		t.Fatal(err)
	}
	if _, ok := store.TakeMidTurnBrief(testRoot); ok {
		t.Fatal("pending note was delivered before its deadline")
	}

	doc.Notes[0].TriagePendingUntil = time.Now().UTC().Add(-time.Second).Format(time.RFC3339Nano)
	if err := store.Save(doc); err != nil {
		t.Fatal(err)
	}
	brief, ok := store.TakeMidTurnBrief(testRoot)
	if !ok || !strings.Contains(brief.Text, "health check failing") {
		t.Fatalf("past-deadline note did not fail open: ok=%v text=%q", ok, brief.Text)
	}
}

func TestNoteTriageDeliverySignatureIgnoresSummaryProse(t *testing.T) {
	relevant, needs := 0.9, 0.2
	note := Note{
		Severity: runtimecore.SeverityWarning, Service: "api", Status: NoteDelivered,
		Summary: "health check failing",
		Triage: &TriageResult{
			Mode: string(model.ModeAssist), NeedsHuman: &needs,
			TaskRelevant: &relevant, NextOption: "inspect_logs",
			Summary: "first wording of the assessment",
		},
	}
	note.DeliveredRev = "rev-1"
	note.DeliveredSig = NoteDeliverySignature(note)
	note.DeliveredTriageSig = NoteTriageDeliverySignature(note)

	note.Triage.Summary = "entirely reworded assessment"
	if NoteNeedsDelivery(note, "rev-1") {
		t.Fatal("summary-only triage change must not re-deliver the note")
	}
	if got := NoteTriageDeliverySignature(note); got != note.DeliveredTriageSig {
		t.Fatalf("triage signature changed on prose edit: %q -> %q", note.DeliveredTriageSig, got)
	}

	note.Triage.NextOption = "ask_user_for_context"
	if !NoteNeedsDelivery(note, "rev-1") {
		t.Fatal("structured decision change must still re-deliver the note")
	}
}

func TestNoteWantsTriageFollowsFocusDigest(t *testing.T) {
	now := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	triaged := Note{Triage: &TriageResult{FocusDigest: "api"}}
	if noteWantsTriage(triaged, "api", now) {
		t.Fatal("note triaged under the current focus should not re-triage")
	}
	if !noteWantsTriage(triaged, "web", now) {
		t.Fatal("focus change must request triage again")
	}
	if !noteWantsTriage(triaged, "api,web", now) {
		t.Fatal("added focus must request triage again")
	}
	if noteWantsTriage(triaged, "", now) {
		t.Fatal("an untargeted observation must not invalidate a targeted answer")
	}
	if !noteWantsTriage(Note{}, "", now) {
		t.Fatal("untriaged note must always want triage")
	}

	unavailable := Note{Triage: &TriageResult{
		UnavailableReason: model.ReasonProvider,
		TriagedAt:         now.Add(-10 * time.Second).Format(time.RFC3339Nano),
		FocusDigest:       "api",
	}}
	if noteWantsTriage(unavailable, "web", now) {
		t.Fatal("unavailable answer retried before the failure backoff elapsed")
	}
	if !noteWantsTriage(unavailable, "web", now.Add(retriageAfterFailure)) {
		t.Fatal("unavailable answer was not retried after the failure backoff")
	}
}

func TestFocusChangeRetriggersAttachedTriage(t *testing.T) {
	var calls atomic.Int32
	server := triageServer(t, &calls, func(int32) string { return standardReadOnlyTriageJSON })
	defer server.Close()

	clock := newFakeClock()
	engine, store := newTestEngine(t, Options{
		Now:        clock.now,
		Resolve:    func() model.Resolved { return assistResolved(server.URL) },
		HTTPClient: server.Client(),
		Workers:    1,
	})
	engine.Start(context.Background())
	world := healthFailingOnlyWorld("rev-1")
	engine.Observe(world)

	waitFor(t, "initial untargeted triage", func() bool {
		doc, err := store.Load(testRoot)
		return err == nil && len(ActiveNotes(doc)) == 1 && ActiveNotes(doc)[0].Triage != nil
	})
	doc, err := store.Load(testRoot)
	if err != nil {
		t.Fatal(err)
	}
	if got := ActiveNotes(doc)[0].Triage.FocusDigest; got != "" {
		t.Fatalf("initial triage focus digest = %q, want empty", got)
	}
	if calls.Load() != 1 {
		t.Fatalf("initial provider calls = %d, want 1", calls.Load())
	}

	if err := store.RecordFocus(testRoot, []string{"api"}, clock.now()); err != nil {
		t.Fatal(err)
	}
	engine.Observe(world)
	waitFor(t, "retriage under the new focus", func() bool {
		doc, err := store.Load(testRoot)
		if err != nil || len(ActiveNotes(doc)) != 1 {
			return false
		}
		triage := ActiveNotes(doc)[0].Triage
		return triage != nil && triage.FocusDigest == "direct"
	})
	if calls.Load() != 2 {
		t.Fatalf("provider calls = %d, want 2 after focus change", calls.Load())
	}

	// Adding an unrelated service to focus keeps api's relationship "direct" -> no extra triage call!
	if err := store.RecordFocus(testRoot, []string{"worker"}, clock.now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	engine.Observe(world)
	time.Sleep(50 * time.Millisecond)
	if calls.Load() != 2 {
		t.Fatalf("provider calls = %d after unrelated focus addition, want 2 (no triage storm)", calls.Load())
	}
}

func TestNoteEligibleForLLMTriageScopesStalenessToFocusInAssist(t *testing.T) {
	now := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	focused := &WorktreeFocus{Services: []string{"web"}}
	empty := &WorktreeFocus{}
	for _, kind := range []runtimecore.DriftKind{
		runtimecore.DriftCodeStale, runtimecore.DriftBinaryStale, runtimecore.DriftManifestStale,
	} {
		note := Note{Kind: kind, Service: "web"}
		if noteEligibleForLLMTriage(note, nil, now, string(model.ModeAssist)) {
			t.Fatalf("%s eligible in assist without focus", kind)
		}
		if noteEligibleForLLMTriage(note, empty, now, string(model.ModeAssist)) {
			t.Fatalf("%s eligible in assist with empty focus", kind)
		}
		if !noteEligibleForLLMTriage(note, focused, now, string(model.ModeAssist)) {
			t.Fatalf("%s not eligible in assist with active focus", kind)
		}
		if noteEligibleForLLMTriage(note, focused, now, string(model.ModeStrict)) {
			t.Fatalf("%s eligible in strict even with focus", kind)
		}
		if !noteEligibleForLLMTriage(note, nil, now, string(model.ModeReconcile)) {
			t.Fatalf("%s not eligible in reconcile", kind)
		}
	}
}

func TestFocusScopedStalenessGetsTriagedInAssistMode(t *testing.T) {
	var calls atomic.Int32
	server := triageServer(t, &calls, func(int32) string {
		return `{"task_relevant":0.9,"needs_human":0.1,"urgency":0.5,"next_option":"restart_service","confidence":0.9,"probabilities":{"continue_without_action":0.1,"inspect_logs":0.1,"restart_service":0.8},"summary":"Restart web."}`
	})
	defer server.Close()

	clock := newFakeClock()
	engine, store := newTestEngine(t, Options{
		Now:        clock.now,
		Resolve:    func() model.Resolved { return assistResolved(server.URL) },
		HTTPClient: server.Client(),
		Workers:    1,
	})
	engine.Start(context.Background())
	world := staleOnlyWorld("rev-1")
	engine.Observe(world)
	time.Sleep(50 * time.Millisecond)
	if got := calls.Load(); got != 0 {
		t.Fatalf("provider calls = %d without focus, want 0", got)
	}

	if err := store.RecordFocus(testRoot, []string{"web"}, clock.now()); err != nil {
		t.Fatal(err)
	}
	engine.Observe(world)
	waitFor(t, "focus-scoped staleness triaged in assist", func() bool {
		doc, err := store.Load(testRoot)
		if err != nil {
			return false
		}
		for _, note := range ActiveNotes(doc) {
			if note.Kind != runtimecore.DriftCodeStale {
				continue
			}
			return note.Triage != nil && note.Triage.FocusDigest == "direct" &&
				note.Triage.NextOption == "restart_service"
		}
		return false
	})
	if calls.Load() != 1 {
		t.Fatalf("provider calls = %d, want 1 after focus made staleness eligible", calls.Load())
	}
}

func TestStopDeliveryDoesNotDropPendingHighNote(t *testing.T) {
	note := Note{
		Severity:           runtimecore.SeverityHigh,
		TriagePendingUntil: time.Now().UTC().Add(time.Minute).Format(time.RFC3339Nano),
	}
	if !ShouldDeferMidTurn(note) {
		t.Fatal("expected mid-turn holdback for pending high note")
	}
	if !NoteEligibleForStopDelivery(note) {
		t.Fatal("session Stop must not drop an untriaged high-severity note in pending holdback")
	}
}

func TestSettleTimerProceedsWithFreshFocusWrittenBeforeExpiry(t *testing.T) {
	var calls atomic.Int32
	server := triageServer(t, &calls, func(int32) string {
		return `{"task_relevant":0.9,"needs_human":0.1,"urgency":0.7,"next_option":"inspect_logs","confidence":0.9,"probabilities":{"inspect_logs":0.9,"continue_without_action":0.1},"summary":"Check api."}`
	})
	defer server.Close()

	engine, store := newTestEngine(t, Options{
		Resolve:                     func() model.Resolved { return assistResolved(server.URL) },
		HTTPClient:                  server.Client(),
		Workers:                     1,
		TransientTriageSettleWindow: 120 * time.Millisecond,
		TriagePendingGrace:          5 * time.Second,
	})
	engine.Start(context.Background())
	engine.Observe(healthFailingOnlyWorld("rev-sick"))
	// Simulate PostToolUse updating focus on disk while the settle timer is ticking.
	if err := store.RecordFocus(testRoot, []string{"api"}, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "settled triage completes with updated focus", func() bool {
		doc, err := store.Load(testRoot)
		if err != nil {
			return false
		}
		notes := ActiveNotes(doc)
		return len(notes) == 1 && notes[0].Triage != nil &&
			notes[0].Triage.FocusDigest == "direct" && notes[0].TriagePendingUntil == ""
	})
	if calls.Load() != 1 {
		t.Fatalf("provider calls = %d, want 1", calls.Load())
	}
}

func TestReattachCachedTriageAppliesSynchronouslyOnFocusSwitch(t *testing.T) {
	var calls atomic.Int32
	server := triageServer(t, &calls, func(n int32) string {
		if n == 1 {
			return `{"task_relevant":0.9,"needs_human":0.1,"urgency":0.8,"next_option":"inspect_logs","confidence":0.9,"probabilities":{"inspect_logs":0.9,"continue_without_action":0.1},"summary":"Relevant to api."}`
		}
		return `{"task_relevant":0.1,"needs_human":0.1,"urgency":0.2,"next_option":"continue_without_action","confidence":0.9,"probabilities":{"continue_without_action":0.9,"inspect_logs":0.1},"summary":"Unrelated to web."}`
	})
	defer server.Close()

	clock := newFakeClock()
	engine, store := newTestEngine(t, Options{
		Now:            clock.now,
		Resolve:        func() model.Resolved { return assistResolved(server.URL) },
		HTTPClient:     server.Client(),
		Workers:        1,
		TriageCacheTTL: 2 * time.Hour,
	})
	engine.Start(context.Background())
	world := healthFailingOnlyWorld("rev-1")

	if err := store.RecordFocus(testRoot, []string{"api"}, clock.now()); err != nil {
		t.Fatal(err)
	}
	engine.Observe(world)
	waitFor(t, "api focus cached", func() bool {
		doc, _ := store.Load(testRoot)
		notes := ActiveNotes(doc)
		return len(notes) == 1 && notes[0].Triage != nil && notes[0].Triage.FocusDigest == "direct"
	})

	clock.advance(FocusTTL + time.Minute)
	if err := store.RecordFocus(testRoot, []string{"web"}, clock.now()); err != nil {
		t.Fatal(err)
	}
	engine.Observe(world)
	waitFor(t, "web focus cached", func() bool {
		doc, _ := store.Load(testRoot)
		notes := ActiveNotes(doc)
		return len(notes) == 1 && notes[0].Triage != nil && notes[0].Triage.FocusDigest == "unrelated"
	})
	if calls.Load() != 2 {
		t.Fatalf("calls = %d, want 2 before cached switch back", calls.Load())
	}

	// Adding another unrelated service while focused on web keeps api "unrelated" -> 0 extra LLM calls.
	if err := store.RecordFocus(testRoot, []string{"billing"}, clock.now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	engine.Observe(world)
	time.Sleep(50 * time.Millisecond)
	if calls.Load() != 2 {
		t.Fatalf("calls = %d after adding unrelated billing service, want 2", calls.Load())
	}

	// Switching focus back to api must reattach cached triage synchronously without a 3rd LLM call.
	clock.advance(FocusTTL + time.Minute)
	if err := store.RecordFocus(testRoot, []string{"api"}, clock.now()); err != nil {
		t.Fatal(err)
	}
	engine.Observe(world)
	doc, err := store.Load(testRoot)
	if err != nil {
		t.Fatal(err)
	}
	notes := ActiveNotes(doc)
	if len(notes) != 1 || notes[0].Triage == nil || notes[0].Triage.FocusDigest != "direct" || notes[0].Triage.NextOption != "inspect_logs" {
		t.Fatalf("expected synchronous cache reattach for api focus, got %+v", notes)
	}
	time.Sleep(50 * time.Millisecond)
	if calls.Load() != 2 {
		t.Fatalf("calls = %d after cached focus switch, want 2", calls.Load())
	}
}

func TestLiveNoteSignaturesMatchEngineAndShareDeliveryCursor(t *testing.T) {
	store := NoteStore{Home: t.TempDir()}
	now := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	stamp := now.Format(time.RFC3339Nano)
	high := 0.85
	note := Note{
		ID: "cause:api", WorktreeID: WorktreeID(testRoot), WorktreeRoot: testRoot,
		WorldRevision: "rev-1", Status: NoteTriaged,
		Severity: runtimecore.SeverityCritical, Service: "api",
		Kind: runtimecore.DriftServiceCrashed, Summary: "crashed with exit code 1",
		Impacted: []string{"web", "gateway"}, FirstError: "ECONNREFUSED",
		Loop:    &runtimecore.LoopSignal{Service: "api", Kind: runtimecore.LoopCrashLoop, Count: 3},
		Command: "oberth logs api --once", Safety: runtimecore.SafetyReadOnly,
		FirstSeen: stamp, LastSeen: stamp,
		Triage: &TriageResult{
			Mode: string(model.ModeAssist), NeedsHuman: &high, NextOption: "ask_user_for_context",
		},
	}
	doc := WorktreeNotes{
		Schema: NotesSchema, WorktreeID: WorktreeID(testRoot), WorktreeRoot: testRoot,
		WorldRevision: "rev-1", WorldHealth: runtimecore.WorldBroken, UpdatedAt: stamp,
		Notes: []Note{note},
	}
	if err := store.Save(doc); err != nil {
		t.Fatal(err)
	}
	liveDoc := attn.ReadLiveNotes(store.Home, testRoot)
	if len(liveDoc.Notes) != 1 {
		t.Fatalf("ReadLiveNotes = %+v, want 1 note", liveDoc.Notes)
	}
	live := liveDoc.Notes[0]
	if got, want := attn.LiveNoteContentSignature(live), NoteDeliverySignature(note); got != want {
		t.Fatalf("content signature mismatch:\n got  %q\n want %q", got, want)
	}
	if got, want := attn.LiveNoteTriageEscalationSignature(live), NoteTriageDeliverySignature(note); got != want {
		t.Fatalf("triage signature mismatch:\n got  %q\n want %q", got, want)
	}

	// Marking delivered via MCP cursor prevents PostToolUse hook from re-delivering.
	if err := store.MarkNotesDelivered(testRoot, []attn.DeliveredNoteMark{{
		ID:            live.ID,
		WorldRevision: live.WorldRevision,
		ContentSig:    attn.LiveNoteContentSignature(live),
		TriageSig:     attn.LiveNoteTriageEscalationSignature(live),
	}}, now); err != nil {
		t.Fatal(err)
	}
	if brief, ok := store.TakeMidTurnBrief(testRoot); ok {
		t.Fatalf("hook re-delivered MCP-marked note: %+v", brief)
	}
}
