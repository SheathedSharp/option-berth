package attnengine

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sheathedsharp/option-berth/engine/internal/attn/model"
	"github.com/sheathedsharp/option-berth/engine/internal/runtimecore"
)

const testRoot = "/tmp/oberth-attn-engine-test-worktree"
const testRootB = "/tmp/oberth-attn-engine-test-worktree-b"

const standardReadOnlyTriageJSON = `{"task_relevant":0.9,"needs_human":0.2,"urgency":0.7,"next_option":"inspect_logs","confidence":0.85,"probabilities":{"continue_without_action":0.2,"inspect_logs":0.8},"summary":"Read the log."}`

const humanDecisionTriageJSON = `{"task_relevant":0.9,"needs_human":0.8,"urgency":0.7,"next_option":"ask_user_for_context","confidence":0.85,"probabilities":{"ask_user_for_context":0.8,"continue_without_action":0.2},"summary":"Ask the person."}`

func llmEligibleNotes(world runtimecore.World) int {
	n := 0
	mode := string(model.ModeAssist)
	now := time.Now()
	for _, note := range candidateNotes(world, testRoot) {
		if noteEligibleForCoverage(note, world.Coverage) && noteEligibleForLLMTriage(note, nil, now, mode) {
			n++
		}
	}
	return n
}

func worldAt(root, revision string) runtimecore.World {
	world := brokenWorld(revision)
	world.Worktree.Root = root
	return world
}

type fakeClock struct {
	mu sync.Mutex
	at time.Time
}

func newFakeClock() *fakeClock {
	return &fakeClock{at: time.Date(2026, 2, 3, 4, 5, 6, 0, time.UTC)}
}

func (c *fakeClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.at
}

func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.at = c.at.Add(d)
}

func brokenWorld(revision string) runtimecore.World {
	return runtimecore.World{
		Schema:   runtimecore.WorldSchema,
		Revision: revision,
		Worktree: runtimecore.WorldIdentity{Group: "repo", Root: testRoot, Branch: "feat/attention"},
		Coverage: runtimecore.CoverageObservable,
		Health:   runtimecore.WorldBroken,
		Services: []runtimecore.ServiceRuntime{
			{Name: "api", State: runtimecore.ServiceCrashed},
			{Name: "web", State: runtimecore.ServiceReady, Drifts: []runtimecore.Drift{{
				Kind: runtimecore.DriftCodeStale, Severity: runtimecore.SeverityWarning,
				Summary: "code changed since this run started", Command: "oberth restart --only web",
			}}},
			{Name: "worker", State: runtimecore.ServiceCrashLoop},
		},
		Diagnosis: runtimecore.CausalDiagnosis{
			Healthy: false,
			RootCauses: []runtimecore.RootCause{{
				ID: "cause-api", Service: "api", Kind: runtimecore.DriftServiceCrashed,
				Severity: runtimecore.SeverityCritical, Summary: "crashed with exit code 1",
				Impacted: []string{"web"},
				// A realistic first-error line: it carries a token and a home
				// path, and neither may reach the stored note.
				FirstError: "Error: connect failed token=supersecret at /Users/alice/app/.env",
				Command:    "oberth logs api --once",
			}},
			Loops: []runtimecore.LoopSignal{{
				Kind: runtimecore.LoopCrashLoop, Service: "worker", Count: 4,
				Summary: "4 crashes in 10m", Recommendation: "oberth logs worker --once",
			}},
		},
	}
}

func healthyWorld(revision string) runtimecore.World {
	world := brokenWorld(revision)
	world.Health = runtimecore.WorldHealthy
	world.Diagnosis = runtimecore.CausalDiagnosis{Healthy: true, Summary: "all declared services are ready"}
	for i := range world.Services {
		world.Services[i].State = runtimecore.ServiceReady
		world.Services[i].Drifts = nil
	}
	return world
}

func newTestEngine(t *testing.T, opts Options) (*Engine, *NoteStore) {
	t.Helper()
	if opts.Home == "" {
		opts.Home = t.TempDir()
	}
	if opts.Now == nil {
		opts.Now = newFakeClock().now
	}
	engine := New(opts)
	store := NoteStore{Home: opts.Home}
	t.Cleanup(engine.Stop)
	return engine, &store
}

func triageServer(t *testing.T, calls *atomic.Int32, answer func(revision int32) string) *httptest.Server {
	t.Helper()
	return httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		_, _ = io.Copy(io.Discard, r.Body)
		text := answer(n)
		body, _ := json.Marshal(text)
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":` + string(body) + `}}]}`))
	}))
}

func assistResolved(url string) model.Resolved {
	return model.Resolved{
		Enabled: true, Endpoint: url, Model: "test-model", Key: "k",
		Protocol: string(model.ProtocolOpenAIChat), Mode: string(model.ModeAssist),
		Timeout: 5 * time.Second, IncludeErrorLine: true,
	}
}

func waitFor(t *testing.T, what string, fn func() bool) {
	t.Helper()
	until := time.Now().Add(5 * time.Second)
	for !fn() {
		if time.Now().After(until) {
			t.Fatalf("condition never reached: %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// Step A: a broken world always becomes notes, with no key and no settings.
func TestObserveDerivesTrackedNotesWithoutAnyProvider(t *testing.T) {
	engine, store := newTestEngine(t, Options{})
	engine.Observe(brokenWorld("rev-1"))

	doc, err := store.Load(testRoot)
	if err != nil {
		t.Fatal(err)
	}
	if doc.Schema != NotesSchema || doc.WorldRevision != "rev-1" || doc.WorldHealth != runtimecore.WorldBroken {
		t.Fatalf("document = %+v", doc)
	}
	if len(doc.Notes) != 3 {
		t.Fatalf("notes = %d, want 3: %+v", len(doc.Notes), doc.Notes)
	}
	kinds := map[string]Note{}
	for _, note := range doc.Notes {
		kinds[note.ID] = note
		if note.Status != NoteOpen || note.FirstSeen == "" || note.LastSeen == "" {
			t.Errorf("note %s = %+v, want a fresh open note", note.ID, note)
		}
		if note.WorktreeRoot != testRoot || note.WorktreeID != WorktreeID(testRoot) {
			t.Errorf("note %s has the wrong identity: %+v", note.ID, note)
		}
	}
	cause, ok := kinds["cause:cause-api"]
	if !ok {
		t.Fatalf("root cause note missing: %+v", doc.Notes)
	}
	if cause.Safety != runtimecore.SafetyReadOnly || cause.Command != "oberth logs api --once" {
		t.Fatalf("cause note = %+v", cause)
	}
	if strings.Contains(cause.FirstError, "supersecret") || strings.Contains(cause.FirstError, "/Users/alice") {
		t.Fatalf("stored first error was not redacted: %q", cause.FirstError)
	}
	if _, ok := kinds["drift:web:code_stale"]; !ok {
		t.Fatalf("drift note missing: %+v", doc.Notes)
	}
	if loop, ok := kinds["loop:worker:crash_loop"]; !ok || loop.Loop == nil || loop.Loop.Count != 4 {
		t.Fatalf("loop note missing: %+v", doc.Notes)
	}
	// The note document is owner-only: it names services and an error line.
	info, err := os.Stat(NotesPath(store.Home, testRoot))
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm&0o077 != 0 {
		t.Fatalf("notes permissions = %o, want owner-only", perm)
	}
}

// Re-observing the same world must not fabricate a change.
func TestDeriveNotesIsIdempotentForTheSameWorld(t *testing.T) {
	clock := newFakeClock()
	engine, store := newTestEngine(t, Options{Now: clock.now})
	world := brokenWorld("rev-1")
	engine.Observe(world)
	first, err := store.Load(testRoot)
	if err != nil {
		t.Fatal(err)
	}
	clock.advance(time.Second)
	engine.Observe(world)
	second, err := store.Load(testRoot)
	if err != nil {
		t.Fatal(err)
	}
	if len(second.Notes) != len(first.Notes) {
		t.Fatalf("notes doubled: %d -> %d", len(first.Notes), len(second.Notes))
	}
	for i := range first.Notes {
		if first.Notes[i].ID != second.Notes[i].ID || first.Notes[i].FirstSeen != second.Notes[i].FirstSeen {
			t.Fatalf("note identity moved: %+v vs %+v", first.Notes[i], second.Notes[i])
		}
	}
	_, changed := DeriveNotes(world, second, clock.now())
	if changed {
		t.Fatal("an unchanged world reported a change")
	}
}

// A healthy world resolves every live note and keeps it as bounded history.
func TestObserveAutoResolvesNotesOnAHealthyWorld(t *testing.T) {
	engine, store := newTestEngine(t, Options{})
	engine.Observe(brokenWorld("rev-1"))
	engine.Observe(healthyWorld("rev-2"))

	doc, err := store.Load(testRoot)
	if err != nil {
		t.Fatal(err)
	}
	if doc.WorldHealth != runtimecore.WorldHealthy {
		t.Fatalf("health = %q", doc.WorldHealth)
	}
	if active := ActiveNotes(doc); len(active) != 0 {
		t.Fatalf("active notes after recovery: %+v", active)
	}
	resolved := ResolvedNotes(doc)
	if len(resolved) != 3 {
		t.Fatalf("resolved history = %d, want 3", len(resolved))
	}
	for _, note := range resolved {
		if note.ResolvedAt == "" || note.Status != NoteResolved {
			t.Fatalf("resolved note = %+v", note)
		}
	}
}

func TestResolvedHistoryIsBounded(t *testing.T) {
	clock := newFakeClock()
	engine, store := newTestEngine(t, Options{Now: clock.now})
	for i := 0; i < MaxResolvedNotes+4; i++ {
		world := brokenWorld("rev-" + string(rune('a'+i)))
		world.Diagnosis.RootCauses[0].ID = "cause-" + string(rune('a'+i))
		engine.Observe(world)
		engine.Observe(healthyWorld("healthy-" + string(rune('a'+i))))
		clock.advance(time.Second)
	}
	doc, err := store.Load(testRoot)
	if err != nil {
		t.Fatal(err)
	}
	if got := len(ResolvedNotes(doc)); got != MaxResolvedNotes {
		t.Fatalf("resolved history = %d, want %d", got, MaxResolvedNotes)
	}
}

// Step B: with consent, one world observation becomes one attached triage.
func TestObserveAttachesAsyncTriage(t *testing.T) {
	var calls atomic.Int32
	server := triageServer(t, &calls, func(int32) string {
		return standardReadOnlyTriageJSON
	})
	defer server.Close()

	engine, store := newTestEngine(t, Options{
		Resolve:    func() model.Resolved { return assistResolved(server.URL) },
		HTTPClient: server.Client(),
		Workers:    1,
	})
	engine.Start(context.Background())
	engine.Observe(brokenWorld("rev-1"))

	wantCalls := int32(llmEligibleNotes(brokenWorld("rev-1")))
	if wantCalls > maxNotesPerTriageJob {
		wantCalls = maxNotesPerTriageJob
	}
	waitFor(t, "triage attached", func() bool {
		doc, err := store.Load(testRoot)
		if err != nil {
			return false
		}
		for _, note := range doc.Notes {
			if !noteEligibleForLLMTriage(note, nil, time.Now(), string(model.ModeAssist)) {
				continue
			}
			if note.Triage == nil {
				return false
			}
		}
		return wantCalls > 0
	})
	doc, err := store.Load(testRoot)
	if err != nil {
		t.Fatal(err)
	}
	for _, note := range doc.Notes {
		if !noteEligibleForLLMTriage(note, nil, time.Now(), string(model.ModeAssist)) {
			continue
		}
		if note.Status != NoteTriaged {
			t.Errorf("note %s status = %q, want triaged", note.ID, note.Status)
		}
		if note.Triage.Model != "test-model" || note.Triage.Mode != string(model.ModeAssist) {
			t.Errorf("note %s triage = %+v", note.ID, note.Triage)
		}
		if note.Triage.Summary == "" || note.Triage.AutoReconcileEligible {
			t.Errorf("note %s triage = %+v", note.ID, note.Triage)
		}
	}
	if got := calls.Load(); got != wantCalls {
		t.Fatalf("provider calls = %d, want %d per-note triages", got, wantCalls)
	}
	engine.Observe(brokenWorld("rev-1"))
	time.Sleep(50 * time.Millisecond)
	if calls.Load() != wantCalls {
		t.Fatalf("provider calls = %d after a re-observe", calls.Load())
	}
}

// A slow answer still attaches when only the world revision moved and the
// active causal findings are unchanged.
func TestTriageAttachesWhenWorldRevisionMovesButFindingsUnchanged(t *testing.T) {
	gate := make(chan struct{})
	var calls atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		<-gate
		body, _ := json.Marshal(standardReadOnlyTriageJSON)
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":` + string(body) + `}}]}`))
	}))
	defer server.Close()

	engine, store := newTestEngine(t, Options{
		Resolve:    func() model.Resolved { return assistResolved(server.URL) },
		HTTPClient: server.Client(),
		Workers:    1,
	})
	engine.Start(context.Background())
	engine.Observe(brokenWorld("rev-1"))
	waitFor(t, "first provider call", func() bool { return calls.Load() == 1 })

	engine.Observe(brokenWorld("rev-2"))
	close(gate)
	waitFor(t, "triage job finished", func() bool {
		engine.mu.Lock()
		defer engine.mu.Unlock()
		return len(engine.pending) == 0
	})
	time.Sleep(20 * time.Millisecond)
	doc, err := store.Load(testRoot)
	if err != nil {
		t.Fatal(err)
	}
	if doc.WorldRevision != "rev-2" {
		t.Fatalf("revision = %q, want rev-2", doc.WorldRevision)
	}
	for _, note := range ActiveNotes(doc) {
		if !noteEligibleForLLMTriage(note, nil, time.Now(), string(model.ModeAssist)) {
			continue
		}
		if note.Triage == nil || note.Triage.Summary == "" {
			t.Fatalf("in-flight triage was not attached: %+v", note)
		}
	}
}

func TestTriageIsRejectedWhenActiveFindingsResolve(t *testing.T) {
	gate := make(chan struct{})
	var calls atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		<-gate
		body, _ := json.Marshal(standardReadOnlyTriageJSON)
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":` + string(body) + `}}]}`))
	}))
	defer server.Close()

	engine, store := newTestEngine(t, Options{
		Resolve:    func() model.Resolved { return assistResolved(server.URL) },
		HTTPClient: server.Client(),
		Workers:    1,
	})
	engine.Start(context.Background())
	engine.Observe(brokenWorld("rev-1"))
	waitFor(t, "first provider call", func() bool { return calls.Load() == 1 })

	engine.Observe(healthyWorld("rev-2"))
	close(gate)
	waitFor(t, "triage job finished", func() bool {
		engine.mu.Lock()
		defer engine.mu.Unlock()
		return len(engine.pending) == 0
	})
	time.Sleep(20 * time.Millisecond)
	doc, err := store.Load(testRoot)
	if err != nil {
		t.Fatal(err)
	}
	if len(ActiveNotes(doc)) != 0 {
		t.Fatalf("active notes = %+v, want none", ActiveNotes(doc))
	}
}

// Three consecutive transport failures open the breaker; while it is open no
// further call is made.
func TestCircuitBreakerOpensAfterThreeTransportFailures(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		http.Error(w, "upstream unavailable", http.StatusBadGateway)
	}))
	defer server.Close()

	clock := newFakeClock()
	engine, _ := newTestEngine(t, Options{
		Resolve:    func() model.Resolved { return assistResolved(server.URL) },
		HTTPClient: server.Client(),
		Workers:    1,
		Now:        clock.now,
		Cooldown:   time.Minute,
	})
	engine.Start(context.Background())
	world := brokenWorld("rev-1")
	for i := 0; i < 3; i++ {
		engine.Observe(world)
		waitFor(t, "triage attempt finished", func() bool {
			engine.mu.Lock()
			defer engine.mu.Unlock()
			return len(engine.pending) == 0
		})
		clock.advance(time.Second)
	}
	if got := calls.Load(); got != 3 {
		t.Fatalf("provider calls = %d, want 3", got)
	}
	if !engine.breakerOpen(clock.now()) {
		t.Fatal("breaker did not open after three transport failures")
	}
	engine.Observe(world)
	time.Sleep(50 * time.Millisecond)
	if got := calls.Load(); got != 3 {
		t.Fatalf("provider calls = %d while the breaker was open", got)
	}
	// After the cooldown the engine tries again.
	clock.advance(2 * time.Minute)
	engine.Observe(world)
	waitFor(t, "retry after cooldown", func() bool { return calls.Load() == 4 })
}

func transportErrorServer(t *testing.T, calls *atomic.Int32, status int) *httptest.Server {
	t.Helper()
	return httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		http.Error(w, "upstream unavailable", status)
	}))
}

func openBreakerWithTransportFailures(t *testing.T, engine *Engine, clock *fakeClock, world runtimecore.World, calls *atomic.Int32) {
	t.Helper()
	for i := 0; i < 3; i++ {
		engine.Observe(world)
		waitFor(t, "triage attempt finished", func() bool {
			engine.mu.Lock()
			defer engine.mu.Unlock()
			return len(engine.pending) == 0
		})
		clock.advance(time.Second)
	}
	if got := calls.Load(); got != 3 {
		t.Fatalf("provider calls = %d, want 3", got)
	}
	if !engine.breakerOpen(clock.now()) {
		t.Fatal("breaker did not open after three transport failures")
	}
}

// After cooldown only one half-open probe may run even with concurrent workers.
func TestCircuitBreakerHalfOpenAllowsSingleConcurrentProbe(t *testing.T) {
	var calls atomic.Int32
	server := transportErrorServer(t, &calls, http.StatusServiceUnavailable)
	defer server.Close()

	clock := newFakeClock()
	cooldown := time.Minute
	engine, _ := newTestEngine(t, Options{
		Resolve:    func() model.Resolved { return assistResolved(server.URL) },
		HTTPClient: server.Client(),
		Workers:    2,
		Now:        clock.now,
		Cooldown:   cooldown,
	})
	engine.Start(context.Background())
	openBreakerWithTransportFailures(t, engine, clock, worldAt(testRoot, "rev-1"), &calls)

	clock.advance(cooldown + time.Second)
	engine.Observe(worldAt(testRoot, "rev-2"))
	engine.Observe(worldAt(testRootB, "rev-2"))
	waitFor(t, "half-open probe finished", func() bool {
		engine.mu.Lock()
		defer engine.mu.Unlock()
		return len(engine.pending) == 0
	})
	if got := calls.Load(); got != 4 {
		t.Fatalf("provider calls = %d, want exactly one half-open probe (4 total)", got)
	}
}

// Failed probes lengthen cooldown exponentially instead of repeating three-call bursts.
func TestCircuitBreakerProbeFailureUsesExponentialBackoff(t *testing.T) {
	var calls atomic.Int32
	server := transportErrorServer(t, &calls, 524)
	defer server.Close()

	clock := newFakeClock()
	cooldown := time.Minute
	engine, _ := newTestEngine(t, Options{
		Resolve:    func() model.Resolved { return assistResolved(server.URL) },
		HTTPClient: server.Client(),
		Workers:    1,
		Now:        clock.now,
		Cooldown:   cooldown,
	})
	engine.Start(context.Background())
	world := worldAt(testRoot, "rev-1")
	openBreakerWithTransportFailures(t, engine, clock, world, &calls)

	clock.advance(cooldown + time.Second)
	engine.Observe(world)
	waitFor(t, "first probe failed", func() bool { return calls.Load() == 4 })
	if !engine.breakerOpen(clock.now()) {
		t.Fatal("breaker should re-open immediately after a failed probe")
	}

	clock.advance(cooldown - time.Second)
	engine.Observe(world)
	time.Sleep(50 * time.Millisecond)
	if got := calls.Load(); got != 4 {
		t.Fatalf("provider calls = %d during 2m backoff after first probe failure", got)
	}

	clock.advance(2*cooldown + time.Second)
	engine.Observe(world)
	waitFor(t, "second probe failed", func() bool { return calls.Load() == 5 })
}

// A successful half-open probe closes the breaker and triage resumes immediately.
func TestCircuitBreakerSuccessfulProbeClosesBreaker(t *testing.T) {
	var calls atomic.Int32
	var failing atomic.Bool
	failing.Store(true)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		_, _ = io.Copy(io.Discard, r.Body)
		if failing.Load() {
			http.Error(w, "upstream unavailable", http.StatusServiceUnavailable)
			return
		}
		body, _ := json.Marshal(standardReadOnlyTriageJSON)
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":` + string(body) + `}}]}`))
	}))
	defer server.Close()

	clock := newFakeClock()
	cooldown := time.Minute
	engine, store := newTestEngine(t, Options{
		Resolve:    func() model.Resolved { return assistResolved(server.URL) },
		HTTPClient: server.Client(),
		Workers:    1,
		Now:        clock.now,
		Cooldown:   cooldown,
	})
	engine.Start(context.Background())
	world := worldAt(testRoot, "rev-1")
	openBreakerWithTransportFailures(t, engine, clock, world, &calls)

	failing.Store(false)
	clock.advance(cooldown + time.Second)
	engine.Observe(world)
	probeCalls := int32(llmEligibleNotes(world))
	if probeCalls > maxNotesPerTriageJob {
		probeCalls = maxNotesPerTriageJob
	}
	waitFor(t, "successful probe triage", func() bool {
		doc, err := store.Load(testRoot)
		if err != nil || len(doc.Notes) == 0 {
			return false
		}
		for _, note := range doc.Notes {
			if !noteEligibleForLLMTriage(note, nil, clock.now(), string(model.ModeAssist)) {
				continue
			}
			if note.Triage == nil || note.Triage.UnavailableReason != "" {
				return false
			}
		}
		return true
	})
	if engine.breakerOpen(clock.now()) {
		t.Fatal("breaker stayed open after a successful probe")
	}
	if got := calls.Load(); got != 3+probeCalls {
		t.Fatalf("provider calls = %d, want %d after one successful probe", got, 3+probeCalls)
	}
}

// telemetryRecords reads the local quality ledger and fails when the engine
// never wrote one: "no ledger" and "empty ledger" are different diagnoses.
func telemetryRecords(t *testing.T, home string) []model.TelemetryRecord {
	t.Helper()
	if _, err := os.Stat(model.TelemetryPath(home)); err != nil {
		t.Fatalf("quality ledger was not written: %v", err)
	}
	records, err := model.ReadTelemetry(home)
	if err != nil {
		t.Fatalf("read quality ledger: %v", err)
	}
	return records
}

// A successful native triage must leave the same local evidence the adapter
// does, or `oberth attn status --quality` would report an idle ledger for a
// runtime that is assessing every world.
func TestSuccessfulTriageRecordsQualityTelemetry(t *testing.T) {
	server := triageServer(t, new(atomic.Int32), func(int32) string {
		return standardReadOnlyTriageJSON
	})
	defer server.Close()

	engine, store := newTestEngine(t, Options{
		Resolve:    func() model.Resolved { return assistResolved(server.URL) },
		HTTPClient: server.Client(),
		Workers:    1,
	})
	engine.Start(context.Background())
	engine.Observe(brokenWorld("rev-1"))
	wantCalls := int32(llmEligibleNotes(brokenWorld("rev-1")))
	if wantCalls > maxNotesPerTriageJob {
		wantCalls = maxNotesPerTriageJob
	}
	waitFor(t, "triage attached", func() bool {
		doc, err := store.Load(testRoot)
		if err != nil || len(doc.Notes) == 0 {
			return false
		}
		for _, note := range doc.Notes {
			if !noteEligibleForLLMTriage(note, nil, time.Now(), string(model.ModeAssist)) {
				continue
			}
			if note.Triage == nil || note.Triage.UnavailableReason != "" {
				return false
			}
		}
		return true
	})

	records := telemetryRecords(t, store.Home)
	if len(records) != int(wantCalls) {
		t.Fatalf("quality records = %d, want one per note triage: %+v", len(records), records)
	}
	record := records[0]
	if record.Kind != "assessment" || record.Source != "adapter" || record.Status != "assessed" {
		t.Fatalf("record = %+v, want one assessed record", record)
	}
	if record.EventID != "cause-api" || record.StateRevision != "rev-1" || record.EventKind != "service_crashed" {
		t.Fatalf("record identity = %+v, want the world's primary cause", record)
	}
	if record.WorktreeID != WorktreeID(testRoot) || record.Project != "oberth-attn-engine-test-worktree" {
		t.Fatalf("record worktree = %q / %q, want the one-way identity and a label", record.WorktreeID, record.Project)
	}
	if record.ModelCalls != 1 || record.Unavailable != 0 || record.Service != "api" {
		t.Fatalf("primary record counts = %+v", record)
	}
	if record.Assessment == nil || record.Assessment.Model != "test-model" ||
		record.Assessment.NextOption != "inspect_logs" ||
		record.Assessment.NeedsHuman == nil || *record.Assessment.NeedsHuman != 0.2 {
		t.Fatalf("record assessment = %+v", record.Assessment)
	}

	report := model.BuildQualityReport(records, time.Time{}, "", time.Now().UTC())
	if report.AssessmentRecords < int(wantCalls) || report.ModelCalls < int(wantCalls) {
		t.Fatalf("quality report lost the native triage: %+v", report)
	}
}

// A bad answer is not a transport failure: it is recorded once, with its fixed
// reason, and does not open the breaker.
func TestBadResponseIsRecordedWithoutOpeningTheBreaker(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"not a decision"}}]}`))
	}))
	defer server.Close()
	engine, store := newTestEngine(t, Options{
		Resolve:    func() model.Resolved { return assistResolved(server.URL) },
		HTTPClient: server.Client(),
		Workers:    1,
	})
	engine.Start(context.Background())
	engine.Observe(brokenWorld("rev-1"))
	waitFor(t, "unavailable recorded", func() bool {
		doc, err := store.Load(testRoot)
		if err != nil || len(doc.Notes) == 0 {
			return false
		}
		for _, note := range doc.Notes {
			if !noteEligibleForLLMTriage(note, nil, time.Now(), string(model.ModeAssist)) {
				continue
			}
			if note.Triage == nil || note.Triage.UnavailableReason == "" {
				return false
			}
		}
		return true
	})
	doc, _ := store.Load(testRoot)
	if doc.Notes[0].Triage.UnavailableReason != model.ReasonBadResponse {
		t.Fatalf("reason = %q", doc.Notes[0].Triage.UnavailableReason)
	}
	if engine.breakerOpen(engine.now()) {
		t.Fatal("a bad answer opened the transport breaker")
	}

	// The fixed reason is also quality evidence: a provider that keeps
	// answering badly must show up in the ledger, not only in the note.
	records := telemetryRecords(t, store.Home)
	badWant := int32(llmEligibleNotes(brokenWorld("rev-1")))
	if badWant > maxNotesPerTriageJob {
		badWant = maxNotesPerTriageJob
	}
	if len(records) != int(badWant) {
		t.Fatalf("quality records = %d, want %d per-note triage: %+v", len(records), badWant, records)
	}
	record := records[0]
	if record.Kind != "assessment" || record.Status != "unavailable" ||
		record.Reason != model.ReasonBadResponse || record.Unavailable != 1 || record.ModelCalls != 1 {
		t.Fatalf("record = %+v, want one unavailable assessment with its fixed reason", record)
	}
	report := model.BuildQualityReport(records, time.Time{}, "", time.Now().UTC())
	if report.AssessmentRecords < 1 || report.ModelCalls < 1 {
		t.Fatalf("quality report lost the failed triage: %+v", report)
	}
}

// Reconcile eligibility is a bounded rule, not a model's opinion.
func TestReconcileEligibilityIsBounded(t *testing.T) {
	confident, human := 0.9, 0.1
	world := brokenWorld("rev-1")
	resolved := assistResolved("https://example.invalid")
	resolved.Mode = string(model.ModeReconcile)
	job := triageJob{root: testRoot, world: world, resolved: resolved}
	result := model.WorldTriageResult{NeedsHuman: human, Confidence: &confident, NextOption: "restart_service"}

	stale := Note{Service: "web", Kind: runtimecore.DriftCodeStale, Safety: runtimecore.SafetyLocalRestart}
	if !reconcileEligible(stale, job, result) {
		t.Fatal("a confident local restart was not eligible")
	}
	crashLoop := Note{Service: "worker", Kind: runtimecore.DriftRepeatedCrash, Safety: runtimecore.SafetyLocalRestart}
	if reconcileEligible(crashLoop, job, result) {
		t.Fatal("a crash loop was eligible for reconciliation")
	}
	humanDecision := Note{Service: "api", Kind: runtimecore.DriftPortOccupied, Safety: runtimecore.SafetyHumanDecision}
	if reconcileEligible(humanDecision, job, result) {
		t.Fatal("a human decision was eligible for reconciliation")
	}
	needsHuman := 0.6
	if reconcileEligible(stale, job, model.WorldTriageResult{NeedsHuman: needsHuman, Confidence: &confident}) {
		t.Fatal("a note needing a person was eligible")
	}
	low := 0.4
	if reconcileEligible(stale, job, model.WorldTriageResult{NeedsHuman: human, Confidence: &low}) {
		t.Fatal("an unconfident answer was eligible")
	}
	assist := job
	assist.resolved.Mode = string(model.ModeAssist)
	if reconcileEligible(stale, assist, result) {
		t.Fatal("assist mode marked a note eligible")
	}
}

// ------------------------------------------------------------- mid-turn ---

func TestTakeMidTurnBriefDeliversOncePerRevision(t *testing.T) {
	clock := newFakeClock()
	engine, store := newTestEngine(t, Options{Now: clock.now})
	engine.Observe(brokenWorld("rev-1"))

	brief, ok := store.TakeMidTurnBrief(testRoot)
	if !ok {
		t.Fatal("no brief for a broken world")
	}
	if brief.Revision != "rev-1" || !strings.Contains(brief.Text, "crashed with exit code 1") {
		t.Fatalf("brief = %+v", brief)
	}
	if strings.Contains(brief.Text, "supersecret") || strings.Contains(brief.Text, "/Users/alice") {
		t.Fatalf("brief leaked private text: %q", brief.Text)
	}
	if len([]rune(brief.Text)) > maxBriefRunes {
		t.Fatalf("brief is %d runes", len([]rune(brief.Text)))
	}

	if _, ok := store.TakeMidTurnBrief(testRoot); ok {
		t.Fatal("the same revision was delivered twice")
	}

	clock.advance(time.Second)
	engine.Observe(brokenWorld("rev-2"))
	if _, ok := store.TakeMidTurnBrief(testRoot); ok {
		t.Fatal("an unrelated world revision re-delivered the same finding")
	}

	// A healthy world has nothing to say, even though the document changed.
	engine.Observe(healthyWorld("rev-3"))
	if _, ok := store.TakeMidTurnBrief(testRoot); ok {
		t.Fatal("a healthy world produced a brief")
	}
}

func TestTakeMidTurnBriefRedeliversAfterResolveAndReoccurrence(t *testing.T) {
	clock := newFakeClock()
	engine, store := newTestEngine(t, Options{Now: clock.now})
	engine.Observe(brokenWorld("rev-1"))
	if _, ok := store.TakeMidTurnBrief(testRoot); !ok {
		t.Fatal("no initial brief")
	}
	engine.Observe(healthyWorld("rev-2"))
	engine.Observe(brokenWorld("rev-3"))
	brief, ok := store.TakeMidTurnBrief(testRoot)
	if !ok {
		t.Fatal("resolved finding that re-occurred was not delivered again")
	}
	if brief.Revision != "rev-3" || !strings.Contains(brief.Text, "crashed with exit code 1") {
		t.Fatalf("brief = %+v", brief)
	}
}

func TestTakeMidTurnBriefOnAMissingDocument(t *testing.T) {
	store := NoteStore{Home: t.TempDir()}
	if _, ok := store.TakeMidTurnBrief(testRoot); ok {
		t.Fatal("a worktree with no notes produced a brief")
	}
}

func TestStopLeavesNoGoroutinesAndDropsTheQueue(t *testing.T) {
	var calls atomic.Int32
	server := triageServer(t, &calls, func(int32) string {
		time.Sleep(20 * time.Millisecond)
		return standardReadOnlyTriageJSON
	})
	defer server.Close()
	engine, _ := newTestEngine(t, Options{
		Resolve:    func() model.Resolved { return assistResolved(server.URL) },
		HTTPClient: server.Client(),
		Workers:    2,
	})
	engine.Start(context.Background())
	engine.Observe(brokenWorld("rev-1"))
	engine.Stop()
	// Stopping twice is safe, and a stopped engine accepts an observe without
	// enqueuing anything.
	engine.Stop()
	engine.Observe(brokenWorld("rev-2"))
	engine.mu.Lock()
	defer engine.mu.Unlock()
	if engine.cancel != nil || len(engine.pending) != 0 {
		t.Fatalf("engine after Stop: cancel=%v pending=%d", engine.cancel != nil, len(engine.pending))
	}
}

func TestEngineWithoutHomeDoesNothing(t *testing.T) {
	engine := New(Options{})
	engine.Start(context.Background())
	defer engine.Stop()
	engine.Observe(brokenWorld("rev-1"))
	if _, ok := engine.Store().TakeMidTurnBrief(testRoot); ok {
		t.Fatal("an engine without a home wrote notes")
	}
}

// Scoped mid-turn delivery marks only the notes in that scope so another scope
// still sees its own findings, and parallel PostToolUse calls on the same
// revision deliver at most once.
func TestTakeMidTurnBriefForMarksOnlyScopedNotesAndDeduplicatesConcurrently(t *testing.T) {
	clock := newFakeClock()
	engine, store := newTestEngine(t, Options{Now: clock.now})
	engine.Observe(brokenWorld("rev-1"))

	// "api" impacts "web", so scoping to "api" delivers api/web notes while
	// leaving "worker"'s crash loop undelivered.
	briefAPI, ok := store.TakeMidTurnBriefFor(testRoot, []string{"api"})
	if !ok || !strings.Contains(briefAPI.Text, "api") {
		t.Fatalf("scoped api brief = %+v ok=%v", briefAPI, ok)
	}
	if _, dup := store.TakeMidTurnBriefFor(testRoot, []string{"api"}); dup {
		t.Fatal("api scope delivered the same revision twice")
	}
	briefWorker, ok := store.TakeMidTurnBriefFor(testRoot, []string{"worker"})
	if !ok || !strings.Contains(briefWorker.Text, "worker") {
		t.Fatalf("worker note was wrongly marked delivered by api scope: %+v ok=%v", briefWorker, ok)
	}

	// On a new revision, parallel PostToolUse calls race on the same store;
	// exactly one goroutine may deliver the brief.
	clock.advance(time.Second)
	engine.Observe(brokenWorld("rev-2"))
	const callers = 8
	var delivered atomic.Int32
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if _, ok := store.TakeMidTurnBrief(testRoot); ok {
				delivered.Add(1)
			}
		}()
	}
	close(start)
	wg.Wait()
	if got := delivered.Load(); got != 1 {
		t.Fatalf("concurrent mid-turn deliveries = %d, want 1", got)
	}
}

func staleOnlyWorld(revision string) runtimecore.World {
	return runtimecore.World{
		Schema:   runtimecore.WorldSchema,
		Revision: revision,
		Worktree: runtimecore.WorldIdentity{Group: "repo", Root: testRoot, Branch: "feat/attention"},
		Coverage: runtimecore.CoverageObservable,
		Health:   runtimecore.WorldBroken,
		Services: []runtimecore.ServiceRuntime{{
			Name: "web", State: runtimecore.ServiceReady,
			Drifts: []runtimecore.Drift{{
				Kind: runtimecore.DriftCodeStale, Severity: runtimecore.SeverityWarning,
				Summary: "code changed since this run started", Command: "oberth restart --only web",
			}},
		}},
		Diagnosis: runtimecore.CausalDiagnosis{Healthy: false, Summary: "stale code"},
	}
}

func healthFailingOnlyWorld(revision string) runtimecore.World {
	return runtimecore.World{
		Schema:   runtimecore.WorldSchema,
		Revision: revision,
		Worktree: runtimecore.WorldIdentity{Group: "repo", Root: testRoot, Branch: "feat/attention"},
		Coverage: runtimecore.CoverageObservable,
		Health:   runtimecore.WorldBroken,
		Services: []runtimecore.ServiceRuntime{{Name: "api", State: runtimecore.ServiceReady}},
		Diagnosis: runtimecore.CausalDiagnosis{
			Healthy: false,
			RootCauses: []runtimecore.RootCause{{
				ID: "health-api", Service: "api", Kind: runtimecore.DriftHealthFailing,
				Severity: runtimecore.SeverityHigh, Summary: "health check is failing",
				Command: "oberth logs api --once",
			}},
		},
	}
}

func unownedListenerOnlyWorld(revision string) runtimecore.World {
	return runtimecore.World{
		Schema:   runtimecore.WorldSchema,
		Revision: revision,
		Worktree: runtimecore.WorldIdentity{Group: "repo", Root: testRoot, Branch: "feat/attention"},
		Coverage: runtimecore.CoverageObservable,
		Health:   runtimecore.WorldBroken,
		Services: []runtimecore.ServiceRuntime{{Name: "nats", State: runtimecore.ServicePortConflict}},
		Diagnosis: runtimecore.CausalDiagnosis{
			Healthy: false,
			RootCauses: []runtimecore.RootCause{{
				ID: "unowned-nats", Service: "nats", Kind: runtimecore.DriftUnownedListener,
				Severity: runtimecore.SeverityHigh, Summary: "port 21808 is held by an unowned listener",
				Command: "oberth kill 21808 && oberth up --only nats --wait",
			}},
		},
	}
}

func resolvedAt(url string, mode model.Mode) model.Resolved {
	r := assistResolved(url)
	r.Mode = string(mode)
	return r
}

func TestObserveDerivesNotesButSkipsTriageOnBlindOrPartialCoverage(t *testing.T) {
	var calls atomic.Int32
	server := triageServer(t, &calls, func(int32) string { return `{"summary":"x"}` })
	defer server.Close()

	t.Run(runtimecore.CoverageBlind, func(t *testing.T) {
		calls.Store(0)
		engine, store := newTestEngine(t, Options{
			Resolve:    func() model.Resolved { return assistResolved(server.URL) },
			HTTPClient: server.Client(),
			Workers:    1,
		})
		engine.Start(context.Background())
		world := brokenWorld("rev-blind")
		world.Coverage = runtimecore.CoverageBlind
		engine.Observe(world)
		doc, err := store.Load(testRoot)
		if err != nil || len(ActiveNotes(doc)) == 0 {
			t.Fatalf("notes were not derived under blind coverage: err=%v doc=%+v", err, doc)
		}
		time.Sleep(50 * time.Millisecond)
		if got := calls.Load(); got != 0 {
			t.Fatalf("provider calls = %d, want 0 for blind coverage", got)
		}
	})
	t.Run(runtimecore.CoveragePartial+"_listener_blind", func(t *testing.T) {
		calls.Store(0)
		engine, store := newTestEngine(t, Options{
			Resolve:    func() model.Resolved { return assistResolved(server.URL) },
			HTTPClient: server.Client(),
			Workers:    1,
		})
		engine.Start(context.Background())
		world := unownedListenerOnlyWorld("rev-partial")
		world.Coverage = runtimecore.CoveragePartial
		engine.Observe(world)
		doc, err := store.Load(testRoot)
		if err != nil || len(ActiveNotes(doc)) == 0 {
			t.Fatalf("notes were not derived under partial coverage: err=%v doc=%+v", err, doc)
		}
		time.Sleep(50 * time.Millisecond)
		if got := calls.Load(); got != 0 {
			t.Fatalf("provider calls = %d, want 0 for listener findings under partial coverage", got)
		}
	})
}

func TestPureMechanicalStalenessSkipsLLMTriageUnlessReconcile(t *testing.T) {
	var calls atomic.Int32
	server := triageServer(t, &calls, func(int32) string {
		return `{"task_relevant":0.9,"needs_human":0.1,"urgency":0.5,"next_option":"restart_service","confidence":0.9,"probabilities":{"continue_without_action":0.1,"inspect_logs":0.1,"restart_service":0.8},"summary":"Restart web."}`
	})
	defer server.Close()

	for _, mode := range []model.Mode{model.ModeAssist, model.ModeStrict} {
		mode := mode
		t.Run(string(mode), func(t *testing.T) {
			calls.Store(0)
			engine, _ := newTestEngine(t, Options{
				Resolve:    func() model.Resolved { return resolvedAt(server.URL, mode) },
				HTTPClient: server.Client(),
				Workers:    1,
			})
			engine.Start(context.Background())
			engine.Observe(staleOnlyWorld("rev-" + string(mode)))
			time.Sleep(50 * time.Millisecond)
			if got := calls.Load(); got != 0 {
				t.Fatalf("provider calls = %d, want 0 for pure staleness in %s", got, mode)
			}
		})
	}

	calls.Store(0)
	engine, store := newTestEngine(t, Options{
		Resolve:    func() model.Resolved { return resolvedAt(server.URL, model.ModeReconcile) },
		HTTPClient: server.Client(),
		Workers:    1,
	})
	engine.Start(context.Background())
	engine.Observe(staleOnlyWorld("rev-reconcile"))
	waitFor(t, "reconcile triage", func() bool {
		doc, err := store.Load(testRoot)
		if err != nil {
			return false
		}
		for _, note := range ActiveNotes(doc) {
			if note.Triage == nil {
				return false
			}
		}
		return true
	})
	if got := calls.Load(); got != 1 {
		t.Fatalf("provider calls = %d, want 1 in reconcile mode", got)
	}
}

func TestTransientHealthFailingRecoversBeforeSettleWindow(t *testing.T) {
	var calls atomic.Int32
	server := triageServer(t, &calls, func(int32) string { return `{"summary":"x"}` })
	defer server.Close()

	const window = 200 * time.Millisecond
	engine, _ := newTestEngine(t, Options{
		Resolve:                     func() model.Resolved { return assistResolved(server.URL) },
		HTTPClient:                  server.Client(),
		Workers:                     1,
		TransientTriageSettleWindow: window,
	})
	engine.Start(context.Background())
	engine.Observe(healthFailingOnlyWorld("rev-sick"))
	engine.Observe(healthyWorld("rev-ok"))
	time.Sleep(window + 40*time.Millisecond)
	if got := calls.Load(); got != 0 {
		t.Fatalf("provider calls = %d, want 0 after recovery within settle window", got)
	}
}

func TestTransientUnownedListenerRecoversBeforeSettleWindow(t *testing.T) {
	var calls atomic.Int32
	server := triageServer(t, &calls, func(int32) string { return `{"summary":"x"}` })
	defer server.Close()

	const window = 200 * time.Millisecond
	engine, _ := newTestEngine(t, Options{
		Resolve:                     func() model.Resolved { return assistResolved(server.URL) },
		HTTPClient:                  server.Client(),
		Workers:                     1,
		TransientTriageSettleWindow: window,
	})
	engine.Start(context.Background())
	engine.Observe(unownedListenerOnlyWorld("rev-unowned"))
	engine.Observe(healthyWorld("rev-owned"))
	time.Sleep(window + 40*time.Millisecond)
	if got := calls.Load(); got != 0 {
		t.Fatalf("provider calls = %d, want 0 after unowned listener cleared within settle window", got)
	}
}

func TestPersistentUnownedListenerTriagesAfterSettleWithoutSecondObserve(t *testing.T) {
	var calls atomic.Int32
	server := triageServer(t, &calls, func(int32) string { return humanDecisionTriageJSON })
	defer server.Close()

	const window = 80 * time.Millisecond
	engine, store := newTestEngine(t, Options{
		Resolve:                     func() model.Resolved { return assistResolved(server.URL) },
		HTTPClient:                  server.Client(),
		Workers:                     1,
		TransientTriageSettleWindow: window,
	})
	engine.Start(context.Background())
	engine.Observe(unownedListenerOnlyWorld("rev-unowned"))
	waitFor(t, "settled unowned listener triage", func() bool {
		if calls.Load() != 1 {
			return false
		}
		doc, err := store.Load(testRoot)
		if err != nil {
			return false
		}
		for _, note := range ActiveNotes(doc) {
			if note.Triage == nil || note.Triage.Summary == "" || note.Triage.UnavailableReason != "" {
				return false
			}
		}
		return len(ActiveNotes(doc)) > 0
	})
	if got := calls.Load(); got != 1 {
		t.Fatalf("provider calls = %d, want 1 without a second Observe", got)
	}
}

func TestNonTransientFindingCancelsSettleTimerAndTriagesImmediately(t *testing.T) {
	var calls atomic.Int32
	server := triageServer(t, &calls, func(n int32) string {
		if n == 2 {
			return humanDecisionTriageJSON
		}
		return standardReadOnlyTriageJSON
	})
	defer server.Close()

	// Use a long settle window so the test only passes if the non-transient
	// crash bypasses and cancels the settle timer immediately.
	engine, store := newTestEngine(t, Options{
		Resolve:                     func() model.Resolved { return assistResolved(server.URL) },
		HTTPClient:                  server.Client(),
		Workers:                     1,
		TransientTriageSettleWindow: 10 * time.Second,
	})
	engine.Start(context.Background())
	engine.Observe(unownedListenerOnlyWorld("rev-unowned"))

	mixed := unownedListenerOnlyWorld("rev-mixed")
	mixed.Services = append(mixed.Services, runtimecore.ServiceRuntime{Name: "api", State: runtimecore.ServiceCrashed})
	mixed.Diagnosis.RootCauses = append(mixed.Diagnosis.RootCauses, runtimecore.RootCause{
		ID: "cause-api", Service: "api", Kind: runtimecore.DriftServiceCrashed,
		Severity: runtimecore.SeverityCritical, Summary: "crashed with exit code 1",
		Command: "oberth logs api --once",
	})
	begin := time.Now()
	engine.Observe(mixed)
	waitFor(t, "immediate triage for mixed crash", func() bool {
		if calls.Load() != 2 {
			return false
		}
		doc, err := store.Load(testRoot)
		if err != nil {
			return false
		}
		for _, note := range ActiveNotes(doc) {
			if !noteEligibleForLLMTriage(note, nil, time.Now(), string(model.ModeAssist)) {
				continue
			}
			if note.Triage == nil || note.Triage.Summary == "" {
				return false
			}
		}
		return len(ActiveNotes(doc)) == 2
	})
	if took := time.Since(begin); took > 2*time.Second {
		t.Fatalf("mixed crash waited %s instead of bypassing 10s settle window", took)
	}
	engine.mu.Lock()
	timersLeft := len(engine.timers)
	engine.mu.Unlock()
	if timersLeft != 0 {
		t.Fatalf("settle timers left = %d, want 0 after immediate crash triage", timersLeft)
	}
}

func TestPersistentHealthFailingTriagesAfterSettleWithoutSecondObserve(t *testing.T) {
	var calls atomic.Int32
	server := triageServer(t, &calls, func(int32) string {
		return `{"task_relevant":0.9,"needs_human":0.2,"urgency":0.7,"next_option":"inspect_logs","confidence":0.85,"probabilities":{"continue_without_action":0.1,"inspect_logs":0.9},"summary":"Inspect health log output."}`
	})
	defer server.Close()

	const window = 80 * time.Millisecond
	engine, store := newTestEngine(t, Options{
		Resolve:                     func() model.Resolved { return assistResolved(server.URL) },
		HTTPClient:                  server.Client(),
		Workers:                     1,
		TransientTriageSettleWindow: window,
	})
	engine.Start(context.Background())
	engine.Observe(healthFailingOnlyWorld("rev-health"))
	waitFor(t, "settled health triage", func() bool {
		if calls.Load() != 1 {
			return false
		}
		doc, err := store.Load(testRoot)
		if err != nil {
			return false
		}
		for _, note := range ActiveNotes(doc) {
			if note.Triage == nil || note.Triage.Summary == "" || note.Triage.UnavailableReason != "" {
				return false
			}
		}
		return len(ActiveNotes(doc)) > 0
	})
	if got := calls.Load(); got != 1 {
		t.Fatalf("provider calls = %d, want 1 without a second Observe", got)
	}
}

func TestStopCancelsPendingSettleTimer(t *testing.T) {
	var calls atomic.Int32
	server := triageServer(t, &calls, func(int32) string { return `{"summary":"x"}` })
	defer server.Close()

	engine, _ := newTestEngine(t, Options{
		Resolve:                     func() model.Resolved { return assistResolved(server.URL) },
		HTTPClient:                  server.Client(),
		Workers:                     1,
		TransientTriageSettleWindow: 200 * time.Millisecond,
	})
	// Observing before Start must not create an orphaned timer.
	engine.Observe(healthFailingOnlyWorld("rev-before-start"))
	engine.mu.Lock()
	beforeStart := len(engine.timers)
	engine.mu.Unlock()
	if beforeStart != 0 {
		t.Fatalf("timers before Start = %d, want 0", beforeStart)
	}

	engine.Start(context.Background())
	engine.Observe(healthFailingOnlyWorld("rev-stop"))
	engine.Stop()
	// Observing after Stop must not arm a new timer.
	engine.Observe(healthFailingOnlyWorld("rev-after-stop"))
	time.Sleep(250 * time.Millisecond)
	if got := calls.Load(); got != 0 {
		t.Fatalf("provider calls = %d after Stop with pending settle timer", got)
	}
	engine.mu.Lock()
	defer engine.mu.Unlock()
	if len(engine.timers) != 0 {
		t.Fatalf("timers still present: %d", len(engine.timers))
	}
}

func TestRollingMultiServiceHealthFailingSettlesWithUpdatedDigest(t *testing.T) {
	var calls atomic.Int32
	server := triageServer(t, &calls, func(int32) string {
		return `{"task_relevant":0.9,"needs_human":0.2,"urgency":0.7,"next_option":"inspect_logs","confidence":0.85,"probabilities":{"continue_without_action":0.1,"inspect_logs":0.9},"summary":"Both infra health checks are failing."}`
	})
	defer server.Close()

	const window = 300 * time.Millisecond
	engine, store := newTestEngine(t, Options{
		Resolve:                     func() model.Resolved { return assistResolved(server.URL) },
		HTTPClient:                  server.Client(),
		Workers:                     1,
		TransientTriageSettleWindow: window,
	})
	engine.Start(context.Background())
	engine.Observe(healthFailingOnlyWorld("rev-1"))

	// A second health_failing service joins before the first settle deadline.
	// The coalesced timer must carry the updated scopeDigest instead of dropping
	// triage as stale when it fires.
	two := healthFailingOnlyWorld("rev-2")
	two.Services = append(two.Services, runtimecore.ServiceRuntime{Name: "db", State: runtimecore.ServiceDegraded})
	two.Diagnosis.RootCauses = append(two.Diagnosis.RootCauses, runtimecore.RootCause{
		ID: "health-db", Service: "db", Kind: runtimecore.DriftHealthFailing,
		Severity: runtimecore.SeverityHigh, Summary: "health check is failing",
		Command: "oberth logs db --once",
	})
	time.Sleep(15 * time.Millisecond)
	engine.Observe(two)

	waitFor(t, "rolling multi-service health triage", func() bool {
		if calls.Load() != 2 {
			return false
		}
		doc, err := store.Load(testRoot)
		if err != nil {
			return false
		}
		active := ActiveNotes(doc)
		if len(active) != 2 {
			return false
		}
		for _, note := range active {
			if note.Triage == nil || note.Triage.Summary == "" {
				return false
			}
		}
		return true
	})
	if got := calls.Load(); got != 2 {
		t.Fatalf("provider calls = %d, want 2", got)
	}
}

func TestTriageCacheReopenReusesWithoutSecondLLMCall(t *testing.T) {
	calls := &atomic.Int32{}
	validTriage := standardReadOnlyTriageJSON
	server := triageServer(t, calls, func(int32) string { return validTriage })
	t.Cleanup(server.Close)
	clock := newFakeClock()
	cacheTTL := time.Hour
	engine, store := newTestEngine(t, Options{
		Resolve:                     func() model.Resolved { return assistResolved(server.URL) },
		HTTPClient:                  server.Client(),
		TriageCacheTTL:              cacheTTL,
		TransientTriageSettleWindow: 0,
		Now:                         clock.now,
		Workers:                     1,
	})
	engine.Start(context.Background())
	engine.Observe(brokenWorld("rev-1"))
	firstCalls := int32(llmEligibleNotes(brokenWorld("rev-1")))
	if firstCalls > maxNotesPerTriageJob {
		firstCalls = maxNotesPerTriageJob
	}
	waitFor(t, "first triage", func() bool {
		doc, err := store.Load(testRoot)
		if err != nil {
			return false
		}
		triaged := int32(0)
		for _, note := range ActiveNotes(doc) {
			if note.Triage != nil && note.Triage.UnavailableReason == "" {
				triaged++
			}
		}
		return triaged >= firstCalls
	})
	if calls.Load() != firstCalls {
		t.Fatalf("calls = %d, want %d", calls.Load(), firstCalls)
	}
	engine.Observe(healthyWorld("rev-2"))
	engine.Observe(brokenWorld("rev-3"))
	waitFor(t, "cache reattach", func() bool {
		doc, err := store.Load(testRoot)
		if err != nil {
			return false
		}
		for _, note := range ActiveNotes(doc) {
			if note.ID == "cause:cause-api" && note.Triage != nil && note.Triage.Summary == "Read the log." {
				return true
			}
		}
		return false
	})
	if calls.Load() != firstCalls {
		t.Fatalf("calls after reopen = %d, want %d (cache hit)", calls.Load(), firstCalls)
	}
	records := telemetryRecords(t, store.Home)
	var cacheHitRecords int
	for _, record := range records {
		if record.Kind != "assessment" || !record.Cached {
			continue
		}
		if record.CacheHits != 1 || record.ModelCalls != 0 {
			t.Fatalf("cached record = %+v, want CacheHits=1 and ModelCalls=0", record)
		}
		cacheHitRecords++
	}
	if cacheHitRecords < 1 {
		t.Fatalf("expected at least one cached triage telemetry record, got %+v", records)
	}
	report := model.BuildQualityReport(records, time.Time{}, "", time.Now().UTC())
	if report.CacheHits < 1 {
		t.Fatalf("quality report CacheHits = %d, want >= 1", report.CacheHits)
	}

	world := brokenWorld("rev-4")
	world.Diagnosis.RootCauses[0].FirstError = "different error line"
	engine.Observe(world)
	waitFor(t, "retriage after signature change", func() bool { return calls.Load() >= firstCalls+1 })
	afterSig := calls.Load()

	clock.advance(2 * cacheTTL)
	engine.Observe(brokenWorld("rev-5"))
	waitFor(t, "retriage after ttl", func() bool { return calls.Load() >= afterSig+1 })
}

func TestTriageMinIntervalCoalescesDistinctFailures(t *testing.T) {
	calls := &atomic.Int32{}
	server := triageServer(t, calls, func(int32) string {
		return standardReadOnlyTriageJSON
	})
	t.Cleanup(server.Close)
	gap := 80 * time.Millisecond
	engine, _ := newTestEngine(t, Options{
		Resolve:                     func() model.Resolved { return assistResolved(server.URL) },
		HTTPClient:                  server.Client(),
		TriageMinInterval:           gap,
		TransientTriageSettleWindow: 0,
		Workers:                     1,
	})
	engine.Start(context.Background())
	engine.Observe(brokenWorld("rev-a"))
	firstCalls := int32(llmEligibleNotes(brokenWorld("rev-a")))
	if firstCalls > maxNotesPerTriageJob {
		firstCalls = maxNotesPerTriageJob
	}
	waitFor(t, "first triage finished", func() bool { return calls.Load() == firstCalls })
	w2 := brokenWorld("rev-b")
	w2.Diagnosis.RootCauses = append(w2.Diagnosis.RootCauses, runtimecore.RootCause{
		ID: "cause-db", Service: "db", Kind: runtimecore.DriftServiceCrashed,
		Severity: runtimecore.SeverityCritical, Summary: "db crashed", Command: "oberth logs db --once",
	})
	engine.Observe(w2)
	time.Sleep(15 * time.Millisecond)
	if calls.Load() != firstCalls {
		t.Fatalf("calls during cooldown = %d, want %d", calls.Load(), firstCalls)
	}
	waitFor(t, "coalesced second triage", func() bool { return calls.Load() > firstCalls })
	engine.Stop()
}

func TestBriefTextPreservesAssessmentWithinBudget(t *testing.T) {
	longErr := strings.Repeat("e", 250)
	assessment := "Read the failing health check output before changing the manifest."
	doc := WorktreeNotes{WorldHealth: runtimecore.WorldBroken}
	notes := []Note{
		{
			Service: "api", Summary: "health check is failing", FirstError: longErr,
			Command: "oberth logs api --once",
			Triage:  &TriageResult{Summary: assessment},
		},
		{Service: "web", Summary: "code changed since this run started", Command: "oberth restart --only web"},
		{Service: "worker", Summary: "4 crashes in 10m", Command: "oberth logs worker --once"},
	}
	text := briefText(doc, notes)
	if briefRuneLen(text) > maxBriefRunes {
		t.Fatalf("brief is %d runes, want <= %d", briefRuneLen(text), maxBriefRunes)
	}
	if !strings.Contains(text, "Assessment: "+assessment) {
		t.Fatalf("assessment missing or truncated: %q", text)
	}
	if !strings.Contains(text, "Facts only; no service was changed.") {
		t.Fatalf("suffix missing: %q", text)
	}
}
