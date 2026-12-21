package attnengine

// The engine has two steps per world and they deliberately cannot block each
// other. Step A is deterministic, in-process and always on. Step B is optional,
// asynchronous and bounded: it never runs without consent, never runs more than
// Workers at a time, coalesces by worktree so a burst of scans cannot pile up,
// and gives up for a cooldown after three consecutive transport failures.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log/slog"
	"net/http"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/sheathedsharp/option-berth/engine/internal/attn"
	"github.com/sheathedsharp/option-berth/engine/internal/attn/model"
	"github.com/sheathedsharp/option-berth/engine/internal/runtimecore"
	"github.com/sheathedsharp/option-berth/engine/internal/state"
)

const (
	defaultWorkers       = 2
	defaultCooldown      = 60 * time.Second
	breakerThreshold     = 3
	triageQueueBound     = 16
	retriageAfterFailure = 60 * time.Second
	triageTaskSummary    = "Triage this worktree's runtime state for a coding agent."
	triageCacheMax       = 256
	maxNotesPerTriageJob = 3
	// maxTriagePendingHold caps how long an untriaged note may be held back,
	// whatever the triage interval or settle window says.
	maxTriagePendingHold = 15 * time.Second
)

// Options is everything the engine needs. Resolve is a callback rather than a
// value so a person turning Attention off takes effect on the next scan without
// restarting the runtime service.
type Options struct {
	Home    string
	Logger  *slog.Logger
	Resolve func() model.Resolved
	// HTTPClient is injected in tests; nil uses the client's default.
	HTTPClient *http.Client
	// Workers bounds concurrent triage calls. Zero means 2.
	Workers int
	// Cooldown is how long the breaker stays open after three consecutive
	// transport failures. Zero means 60s.
	Cooldown time.Duration
	// Now is injected in tests; nil uses time.Now.
	Now func() time.Time
	// TransientTriageSettleWindow delays triage when every eligible finding is
	// a transient state (health_failing or unowned_listener), so a brief check
	// blip, restart handoff, or container attribution tick can clear without an
	// LLM call. Zero means no settle delay (unit tests stay instant).
	TransientTriageSettleWindow time.Duration
	// TriageMinInterval is the minimum time between LLM triage calls for one
	// worktree. Bursts coalesce into one delayed call. Zero disables (tests).
	TriageMinInterval time.Duration
	// TriageCacheTTL caches triage answers keyed by note delivery signature.
	// Zero disables reuse (tests).
	TriageCacheTTL time.Duration
	// TriagePendingGrace holds an untriaged note back from mid-turn delivery
	// for this long past the moment triage is expected to run, so the agent
	// sees a triaged note once instead of raw noise followed by a repeat. The
	// holdback is always bounded (maxTriagePendingHold) and fails open. Zero
	// disables the holdback (tests stay instant).
	TriagePendingGrace time.Duration
}

// Engine tracks one note document per worktree and optionally triages it.
type Engine struct {
	opts   Options
	store  NoteStore
	logger *slog.Logger

	// observeMu serializes Step A across worktrees. Observers arrive one world
	// at a time already; the lock is here so a direct caller cannot interleave
	// two read-modify-writes of the same document.
	observeMu sync.Mutex

	queue     chan triageJob
	mu        sync.Mutex
	pending   map[string]bool
	coalesced map[string]triageJob
	timers    map[string]*settleEntry

	triageCache  map[string]triageCacheEntry
	lastTriageAt map[string]time.Time

	cancel  context.CancelFunc
	wg      sync.WaitGroup
	started bool

	breaker *model.CircuitBreaker
}

type settleEntry struct {
	timer *time.Timer
	job   triageJob
}

type triageCacheEntry struct {
	result    TriageResult
	expiresAt time.Time
	mode      string
	model     string
}

type triageJob struct {
	root        string
	world       runtimecore.World
	resolved    model.Resolved
	scopeDigest string
}

// New returns an engine. It does nothing until Start is called: constructing an
// engine must never start a goroutine that nobody stopped.
func New(opts Options) *Engine {
	if opts.Workers <= 0 {
		opts.Workers = defaultWorkers
	}
	if opts.Cooldown <= 0 {
		opts.Cooldown = defaultCooldown
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}
	return &Engine{
		opts:         opts,
		store:        NoteStore{Home: opts.Home},
		logger:       logger,
		queue:        make(chan triageJob, triageQueueBound),
		pending:      map[string]bool{},
		coalesced:    map[string]triageJob{},
		timers:       map[string]*settleEntry{},
		triageCache:  map[string]triageCacheEntry{},
		lastTriageAt: map[string]time.Time{},
		breaker:      model.NewCircuitBreaker(opts.Cooldown, breakerThreshold),
	}
}

// Store exposes the note store the engine writes through, so a command can read
// the same documents the runtime service produces.
func (e *Engine) Store() NoteStore { return e.store }

// Start launches the triage workers. A second Start is a no-op, and a
// cancelled context stops them exactly as Stop does.
func (e *Engine) Start(ctx context.Context) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.started || e.opts.Home == "" {
		return
	}
	runCtx, cancel := context.WithCancel(ctx)
	e.cancel = cancel
	e.started = true
	for i := 0; i < e.opts.Workers; i++ {
		e.wg.Add(1)
		go e.work(runCtx)
	}
}

// Stop cancels the workers and waits for every one of them, so a process that
// stops the engine holds no goroutine after it returns.
func (e *Engine) Stop() {
	e.mu.Lock()
	for root, entry := range e.timers {
		delete(e.timers, root)
		if entry.timer.Stop() {
			e.wg.Done()
		}
	}
	for root := range e.coalesced {
		delete(e.coalesced, root)
	}
	cancel := e.cancel
	e.cancel = nil
	e.started = false
	e.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	e.wg.Wait()
}

// Observe is the Runtime Service observer. It derives the deterministic notes
// for this world, persists them when they changed, and — only when the person
// enabled Attention — enqueues one bounded triage.
func (e *Engine) Observe(world runtimecore.World) {
	root := filepath.Clean(strings.TrimSpace(world.Worktree.Root))
	if root == "" || root == "." || e.opts.Home == "" {
		return
	}
	e.observeMu.Lock()
	defer e.observeMu.Unlock()

	var doc WorktreeNotes
	lockErr := e.store.withLock(root, func() error {
		previous, loadErr := e.store.Load(root)
		if loadErr != nil {
			// A corrupt document is replaced by a fresh derivation: derived notes
			// are cheap, and refusing to write would leave the file broken forever.
			e.logger.Warn("attention notes unreadable; deriving fresh", "worktree", root, "error", loadErr)
			previous = WorktreeNotes{WorktreeRoot: root}
		}
		now := e.now()
		var changed bool
		doc, changed = DeriveNotes(world, previous, now)
		if e.reattachCachedTriage(root, world, &doc, now) {
			changed = true
		}
		if e.applyTriagePending(root, world, &doc, now) {
			changed = true
		}
		// A revision or health move is news even when the note set is identical,
		// but only worth a write while something is live: a healthy worktree with
		// no notes costs no disk at all.
		existed := previous.WorldRevision != "" || len(previous.Notes) > 0
		healthMoved := previous.WorldHealth != doc.WorldHealth
		revisionMoved := previous.WorldRevision != doc.WorldRevision || healthMoved
		if changed || (existed && healthMoved) || (len(ActiveNotes(doc)) > 0 && revisionMoved) {
			return e.store.Save(doc)
		}
		return nil
	})
	if lockErr != nil {
		e.logger.Warn("attention notes not saved", "worktree", root, "error", lockErr)
		return
	}
	e.maybeTriage(world, doc)
}

func (e *Engine) now() time.Time { return e.opts.Now().UTC() }

func (e *Engine) maybeTriage(world runtimecore.World, doc WorktreeNotes) {
	if e.opts.Resolve == nil {
		return
	}
	root := doc.WorktreeRoot
	if world.Coverage == runtimecore.CoverageBlind {
		e.cancelSettleTimer(root)
		return
	}
	now := e.now()
	active := ActiveNotes(doc)
	anyWants := false
	for _, note := range active {
		if noteWantsTriage(note, noteFocusDigest(note, doc.Focus), now) {
			anyWants = true
			break
		}
	}
	if !anyWants {
		e.cancelSettleTimer(root)
		return
	}
	if e.breakerOpen(now) {
		return
	}
	resolved := e.opts.Resolve()
	if !resolved.Enabled || resolved.Reason != "" {
		return
	}

	var eligible []Note
	for _, note := range active {
		if !noteEligibleForCoverage(note, world.Coverage) {
			continue
		}
		if noteEligibleForLLMTriage(note, doc.Focus, now, resolved.Mode) {
			eligible = append(eligible, note)
		}
	}
	if len(eligible) == 0 {
		e.cancelSettleTimer(root)
		return
	}

	job := triageJob{root: root, world: world, resolved: resolved}
	job.scopeDigest = triageScopeDigest(active)

	delay := e.triageDelay(root, eligible, now)
	if delay <= 0 {
		e.cancelSettleTimer(root)
		e.enqueue(job)
		return
	}
	e.scheduleSettleTimer(root, job, delay)
}

// triageDelay is how long triage waits before it may run for an eligible set:
// the remaining per-worktree minimum interval and, when every eligible note is
// transient, the rest of the settle window.
func (e *Engine) triageDelay(root string, eligible []Note, now time.Time) time.Duration {
	onlyTransient := true
	var earliestTransient time.Time
	for _, note := range eligible {
		if !isTransientTriageNote(note) {
			onlyTransient = false
			break
		}
		seen, err := time.Parse(time.RFC3339Nano, note.FirstSeen)
		if err != nil {
			onlyTransient = false
			break
		}
		if earliestTransient.IsZero() || seen.Before(earliestTransient) {
			earliestTransient = seen
		}
	}
	var delay time.Duration
	if e.opts.TriageMinInterval > 0 {
		e.mu.Lock()
		last := e.lastTriageAt[root]
		e.mu.Unlock()
		if !last.IsZero() && now.Sub(last) < e.opts.TriageMinInterval {
			delay = e.opts.TriageMinInterval - now.Sub(last)
		}
	}
	if onlyTransient && e.opts.TransientTriageSettleWindow > 0 {
		elapsed := now.Sub(earliestTransient)
		if settleDelay := e.opts.TransientTriageSettleWindow - elapsed; settleDelay > delay {
			delay = settleDelay
		}
	}
	return delay
}

// triagePendingResolved reports whether this observation can expect triage to
// run shortly, and under which resolved settings.
func (e *Engine) triagePendingResolved(world runtimecore.World, now time.Time) (model.Resolved, bool) {
	if e.opts.TriagePendingGrace <= 0 || e.opts.Resolve == nil {
		return model.Resolved{}, false
	}
	if world.Coverage == runtimecore.CoverageBlind {
		return model.Resolved{}, false
	}
	e.mu.Lock()
	started := e.started
	e.mu.Unlock()
	if !started {
		return model.Resolved{}, false
	}
	if e.breakerOpen(now) {
		return model.Resolved{}, false
	}
	resolved := e.opts.Resolve()
	if !resolved.Enabled || resolved.Reason != "" {
		return model.Resolved{}, false
	}
	return resolved, true
}

// applyTriagePending marks live untriaged notes that are about to be triaged
// with a bounded holdback deadline, and clears the mark from every note that is
// triaged or no longer eligible. An existing deadline is never extended, so a
// rolling observer cannot starve delivery.
func (e *Engine) applyTriagePending(root string, world runtimecore.World, doc *WorktreeNotes, now time.Time) bool {
	resolved, willTriage := e.triagePendingResolved(world, now)
	var deadline string
	if willTriage {
		var eligible []Note
		for _, note := range ActiveNotes(*doc) {
			if !noteEligibleForCoverage(note, world.Coverage) {
				continue
			}
			if noteEligibleForLLMTriage(note, doc.Focus, now, resolved.Mode) {
				eligible = append(eligible, note)
			}
		}
		if len(eligible) == 0 {
			willTriage = false
		} else {
			until := now.Add(e.triageDelay(root, eligible, now) + e.opts.TriagePendingGrace)
			if limit := now.Add(maxTriagePendingHold); until.After(limit) {
				until = limit
			}
			deadline = until.UTC().Format(time.RFC3339Nano)
		}
	}
	changed := false
	for i := range doc.Notes {
		note := &doc.Notes[i]
		wantPending := willTriage && note.live() && note.Triage == nil &&
			!noteMustDeliverImmediately(*note, doc.Focus) &&
			noteEligibleForCoverage(*note, world.Coverage) &&
			noteEligibleForLLMTriage(*note, doc.Focus, now, resolved.Mode)
		switch {
		case !wantPending:
			if note.TriagePendingUntil != "" {
				note.TriagePendingUntil = ""
				changed = true
			}
		case strings.TrimSpace(note.TriagePendingUntil) == "":
			note.TriagePendingUntil = deadline
			changed = true
		}
	}
	return changed
}

func noteEligibleForCoverage(note Note, coverage string) bool {
	if coverage == "" || coverage == runtimecore.CoverageObservable {
		return true
	}
	if coverage == runtimecore.CoveragePartial {
		return isAuthoritativeRunFailure(note)
	}
	return false
}

func isAuthoritativeRunFailure(note Note) bool {
	if note.Loop != nil && note.Loop.Kind == runtimecore.LoopCrashLoop {
		return true
	}
	switch note.Kind {
	case runtimecore.DriftServiceCrashed, runtimecore.DriftStartFailed, runtimecore.DriftRepeatedCrash:
		return true
	default:
		return false
	}
}

func isTransientTriageNote(note Note) bool {
	if note.Loop != nil {
		return false
	}
	switch note.Kind {
	case runtimecore.DriftHealthFailing, runtimecore.DriftUnownedListener:
		return true
	default:
		return false
	}
}

func isPureMechanicalStaleness(note Note) bool {
	if note.Loop != nil {
		return false
	}
	switch note.Kind {
	case runtimecore.DriftCodeStale, runtimecore.DriftBinaryStale, runtimecore.DriftManifestStale:
		return true
	default:
		return false
	}
}

func noteEligibleForLLMTriage(note Note, focus *WorktreeFocus, now time.Time, mode string) bool {
	if !noteWantsTriage(note, noteFocusDigest(note, focus), now) {
		return false
	}
	if isPureMechanicalStaleness(note) {
		switch mode {
		case string(model.ModeReconcile):
		case string(model.ModeAssist):
			// Staleness is ordinary noise until an agent is actually working
			// in this worktree; a focused service makes it worth triaging.
			if focus == nil || len(focus.Services) == 0 {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func (e *Engine) cancelSettleTimer(root string) {
	e.mu.Lock()
	if entry, ok := e.timers[root]; ok {
		delete(e.timers, root)
		if entry.timer.Stop() {
			e.wg.Done()
		}
	}
	e.mu.Unlock()
}

func (e *Engine) scheduleSettleTimer(root string, job triageJob, after time.Duration) {
	if after <= 0 {
		e.cancelSettleTimer(root)
		e.enqueue(job)
		return
	}
	e.mu.Lock()
	if e.cancel == nil {
		e.mu.Unlock()
		return
	}
	if existing, exists := e.timers[root]; exists {
		// Keep the original deadline so rolling updates cannot starve triage,
		// while refreshing the job snapshot and scopeDigest to the latest world.
		existing.job = job
		e.mu.Unlock()
		return
	}
	entry := &settleEntry{job: job}
	e.wg.Add(1)
	entry.timer = time.AfterFunc(after, func() { e.fireSettleTimer(root, entry) })
	e.timers[root] = entry
	e.mu.Unlock()
}

func (e *Engine) fireSettleTimer(root string, entry *settleEntry) {
	defer e.wg.Done()
	e.mu.Lock()
	if e.cancel == nil || e.timers[root] != entry {
		e.mu.Unlock()
		return
	}
	job := entry.job
	delete(e.timers, root)
	now := e.now()
	open := e.breakerOpen(now)
	e.mu.Unlock()
	if open {
		return
	}
	if e.opts.Resolve == nil {
		return
	}
	resolved := e.opts.Resolve()
	if !resolved.Enabled || resolved.Reason != "" {
		return
	}
	job.resolved = resolved

	doc, err := e.store.Load(root)
	if err != nil {
		return
	}
	active := ActiveNotes(doc)
	if triageScopeDigest(active) != job.scopeDigest {
		return
	}
	still := false
	for _, note := range active {
		if !noteEligibleForCoverage(note, job.world.Coverage) {
			continue
		}
		if noteEligibleForLLMTriage(note, doc.Focus, now, resolved.Mode) {
			still = true
			break
		}
	}
	if !still {
		return
	}
	e.enqueue(job)
}

func noteWantsTriage(note Note, currentFocusDigest string, now time.Time) bool {
	if note.Triage == nil {
		return true
	}
	if note.Triage.UnavailableReason != "" {
		at, err := time.Parse(time.RFC3339Nano, note.Triage.TriagedAt)
		if err != nil {
			return true
		}
		return now.Sub(at) >= retriageAfterFailure
	}
	return currentFocusDigest != "" && note.Triage.FocusDigest != currentFocusDigest
}

// enqueue coalesces by worktree: while a job for this root is queued or
// running, a newer observe replaces at most one pending follow-up job so fresh
// findings arriving mid-flight are never dropped silently.
func (e *Engine) enqueue(job triageJob) {
	e.mu.Lock()
	if e.cancel == nil {
		e.mu.Unlock()
		return
	}
	if e.pending[job.root] {
		e.coalesced[job.root] = job
		e.mu.Unlock()
		return
	}
	e.pending[job.root] = true
	e.mu.Unlock()
	select {
	case e.queue <- job:
	default:
		e.mu.Lock()
		delete(e.pending, job.root)
		delete(e.coalesced, job.root)
		e.mu.Unlock()
	}
}

func (e *Engine) finishJob(ctx context.Context, root string) (next triageJob, delay time.Duration, runAgain bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	queued, ok := e.coalesced[root]
	delete(e.coalesced, root)
	if !ok || ctx.Err() != nil || e.cancel == nil {
		delete(e.pending, root)
		return triageJob{}, 0, false
	}
	now := e.now()
	if e.breakerOpen(now) {
		delete(e.pending, root)
		return triageJob{}, 0, false
	}
	if e.opts.TriageMinInterval > 0 {
		if last := e.lastTriageAt[root]; !last.IsZero() && now.Sub(last) < e.opts.TriageMinInterval {
			delete(e.pending, root)
			return queued, e.opts.TriageMinInterval - now.Sub(last), false
		}
	}
	return queued, 0, true
}

func (e *Engine) work(ctx context.Context) {
	defer e.wg.Done()
	for {
		select {
		case <-ctx.Done():
			return
		case job := <-e.queue:
			for {
				e.runTriage(ctx, job)
				next, delay, runAgain := e.finishJob(ctx, job.root)
				if delay > 0 {
					e.scheduleSettleTimer(job.root, next, delay)
					break
				}
				if !runAgain {
					break
				}
				job = next
			}
		}
	}
}

func (e *Engine) runTriage(ctx context.Context, job triageJob) {
	client, err := job.resolved.Client()
	if err != nil {
		e.attachUnavailable(job, err)
		return
	}
	if client.HTTPClient == nil {
		client.HTTPClient = e.opts.HTTPClient
	}

	doc, err := e.store.Load(job.root)
	if err != nil {
		return
	}
	now := e.now()
	task := taskContextForTriage(ctx, job.root, job.world, doc.Focus)
	timeout := job.resolved.Timeout
	if timeout <= 0 {
		timeout = model.DefaultTimeout
	}

	var targets []Note
	for _, note := range ActiveNotes(doc) {
		if !noteEligibleForCoverage(note, job.world.Coverage) {
			continue
		}
		if !noteEligibleForLLMTriage(note, doc.Focus, now, job.resolved.Mode) {
			continue
		}
		targets = append(targets, note)
		if len(targets) >= maxNotesPerTriageJob {
			break
		}
	}
	if len(targets) == 0 {
		return
	}

	for _, note := range targets {
		if ctx.Err() != nil {
			return
		}
		sig := NoteDeliverySignature(note)
		fDigest := noteFocusDigest(note, doc.Focus)
		if cached, ok := e.lookupTriageCache(job.root, sig, fDigest, job.resolved, e.now()); ok {
			if e.attachNoteTriageCached(job, note.ID, sig, fDigest, cached) {
				e.recordCachedNoteTriageTelemetry(job, note, cached)
			}
			continue
		}
		if stop := e.triageSingleNote(ctx, job, client, note, sig, fDigest, task, timeout); stop {
			return
		}
	}
}

func (e *Engine) triageSingleNote(
	ctx context.Context,
	job triageJob,
	client model.Client,
	note Note,
	sig string,
	fDigest string,
	task model.TaskContext,
	timeout time.Duration,
) (stop bool) {
	slot, ok := e.breaker.Acquire(e.now())
	if !ok {
		e.clearTriagePending(job.root)
		return true
	}
	if slot.Probe {
		defer e.breaker.Release(slot)
	}
	e.mu.Lock()
	e.lastTriageAt[job.root] = e.now()
	e.mu.Unlock()

	callStarted := time.Now()
	callCtx, cancel := context.WithTimeout(ctx, timeout)
	target := targetFindingFromNote(note, job.world)
	result, err := client.EvaluateNote(callCtx, job.world, target, task)
	cancel()
	elapsed := time.Since(callStarted)
	if err != nil {
		e.logger.Warn("attention triage unavailable", "worktree", job.root, "note", note.ID,
			"reason", model.ReasonFor(err), "model", job.resolved.Model,
			"protocol", job.resolved.Protocol, "error", err)
		e.recordNoteTriageTelemetry(job, note, nil, err, elapsed)
		if model.IsTransportFailure(err) {
			e.recordFailure(slot, err)
			e.clearTriagePending(job.root)
			return true
		}
		e.breaker.RecordOutcome(e.now(), slot, err)
		e.attachNoteUnavailable(job, note.ID, sig, err)
		return false
	}
	e.breaker.RecordOutcome(e.now(), slot, nil)
	e.recordNoteTriageTelemetry(job, note, &result, nil, elapsed)
	e.attachNoteTriage(job, note.ID, sig, fDigest, result)
	return false
}

// recordNoteTriageTelemetry appends one local quality record for one note triage.
// It is best effort — a ledger that cannot be written is a diagnostic, never a
// reason to change the note or the runtime facts the note came from.
func (e *Engine) recordNoteTriageTelemetry(job triageJob, note Note, result *model.WorldTriageResult, cause error, elapsed time.Duration) {
	if e.opts.Home == "" {
		return
	}
	eventID := strings.TrimPrefix(strings.TrimSpace(note.ID), "cause:")
	if eventID == "" {
		eventID = triageEventID(job.world)
	}
	eventKind := KindLabel(note)
	if eventKind == "finding" {
		if k := primaryEventKind(job.world); k != "" {
			eventKind = k
		}
	}
	service := note.Service
	if service == "" {
		service = primaryService(job.world)
	}
	record := model.TelemetryRecord{
		Kind: "assessment", Source: "adapter",
		Project: model.ProjectLabel(job.root), WorktreeID: WorktreeID(job.root),
		EventID: eventID, StateRevision: job.world.Revision,
		EventKind: eventKind, Service: service,
		ModelCalls: 1, LatencyMS: elapsed.Milliseconds(),
	}
	switch {
	case cause != nil:
		record.Status = "unavailable"
		record.Reason = model.ReasonFor(cause)
		record.Unavailable = 1
	case result != nil:
		record.Status = "assessed"
		if result.NeedsHuman >= 0.5 || note.Safety == runtimecore.SafetyHumanDecision {
			record.Status = "human_required"
		}
		needsHuman, taskRelevant := result.NeedsHuman, result.TaskRelevant
		record.Assessment = &attn.Assessment{
			Model: result.Model, NeedsHuman: &needsHuman, TaskRelevant: &taskRelevant,
			Urgency: result.Urgency, NextOption: result.NextOption,
			Confidence: result.Confidence, Summary: result.Summary,
		}
	default:
		return
	}
	if _, err := model.AppendTelemetry(e.opts.Home, record); err != nil {
		e.logger.Warn("attention triage telemetry not recorded", "worktree", job.root, "error", err)
	}
}

func (e *Engine) recordCachedNoteTriageTelemetry(job triageJob, note Note, cached TriageResult) {
	if e.opts.Home == "" || cached.UnavailableReason != "" {
		return
	}
	eventID := strings.TrimPrefix(strings.TrimSpace(note.ID), "cause:")
	if eventID == "" {
		eventID = triageEventID(job.world)
	}
	eventKind := KindLabel(note)
	if eventKind == "finding" {
		if k := primaryEventKind(job.world); k != "" {
			eventKind = k
		}
	}
	service := note.Service
	if service == "" {
		service = primaryService(job.world)
	}
	record := model.TelemetryRecord{
		Kind: "assessment", Source: "adapter", Cached: true,
		Project: model.ProjectLabel(job.root), WorktreeID: WorktreeID(job.root),
		EventID: eventID, StateRevision: job.world.Revision,
		EventKind: eventKind, Service: service,
		CacheHits: 1, ModelCalls: 0,
		Status: "assessed",
	}
	if (cached.NeedsHuman != nil && *cached.NeedsHuman >= 0.5) || note.Safety == runtimecore.SafetyHumanDecision {
		record.Status = "human_required"
	}
	if cached.NeedsHuman != nil || cached.TaskRelevant != nil {
		var needsHuman, taskRelevant *float64
		if cached.NeedsHuman != nil {
			v := *cached.NeedsHuman
			needsHuman = &v
		}
		if cached.TaskRelevant != nil {
			v := *cached.TaskRelevant
			taskRelevant = &v
		}
		record.Assessment = &attn.Assessment{
			Model: cached.Model, NeedsHuman: needsHuman, TaskRelevant: taskRelevant,
			Urgency: cached.Urgency, NextOption: cached.NextOption,
			Confidence: cached.Confidence, Summary: cached.Summary,
		}
	}
	if _, err := model.AppendTelemetry(e.opts.Home, record); err != nil {
		e.logger.Warn("attention triage telemetry not recorded", "worktree", job.root, "error", err)
	}
}

// triageEventID is the identity feedback and the quality report group one
// triage by. The fallback keeps it non-empty: the ledger rejects a non-clear
// record without an event id, and a world whose root cause has no id still
// deserves a case.
func triageEventID(world runtimecore.World) string {
	if len(world.Diagnosis.RootCauses) > 0 {
		if id := strings.TrimSpace(world.Diagnosis.RootCauses[0].ID); id != "" {
			return id
		}
	}
	return "world:" + world.Revision
}

// primaryEventKind names the finding a triage was about, in the order the
// notes list them: a root cause first, then a non-fatal drift, then a loop.
func primaryEventKind(world runtimecore.World) string {
	if len(world.Diagnosis.RootCauses) > 0 {
		return string(world.Diagnosis.RootCauses[0].Kind)
	}
	for _, service := range world.Services {
		if len(service.Drifts) > 0 {
			return string(service.Drifts[0].Kind)
		}
	}
	if len(world.Diagnosis.Loops) > 0 {
		return string(world.Diagnosis.Loops[0].Kind)
	}
	return ""
}

// primaryService names the service the primary finding is about, using the
// same order as primaryEventKind.
func primaryService(world runtimecore.World) string {
	if len(world.Diagnosis.RootCauses) > 0 {
		return world.Diagnosis.RootCauses[0].Service
	}
	for _, service := range world.Services {
		if len(service.Drifts) > 0 {
			return service.Name
		}
	}
	if len(world.Diagnosis.Loops) > 0 {
		return world.Diagnosis.Loops[0].Service
	}
	return ""
}

func (e *Engine) attachNoteTriage(job triageJob, noteID, expectedSig, fDigest string, result model.WorldTriageResult) {
	e.attachNoteTriaged(job, noteID, expectedSig, fDigest, func(note *Note) *TriageResult {
		return triageResultFor(note, job, result, fDigest, e.now())
	})
}

func (e *Engine) attachNoteTriageCached(job triageJob, noteID, expectedSig, fDigest string, cached TriageResult) bool {
	return e.attachNoteTriaged(job, noteID, expectedSig, fDigest, func(note *Note) *TriageResult {
		copied := cached
		return &copied
	})
}

func (e *Engine) attachNoteTriaged(job triageJob, noteID, expectedSig, fDigest string, build func(*Note) *TriageResult) bool {
	var attached *TriageResult
	if err := e.store.withLock(job.root, func() error {
		doc, err := e.store.Load(job.root)
		if err != nil {
			return err
		}
		for i := range doc.Notes {
			note := &doc.Notes[i]
			if note.ID != noteID || !note.live() {
				continue
			}
			if noteFocusDigest(*note, doc.Focus) != fDigest {
				return nil
			}
			if NoteDeliverySignature(*note) != expectedSig {
				return nil
			}
			attached = build(note)
			attached.FocusDigest = fDigest
			note.Triage = attached
			note.TriagePendingUntil = ""
			if note.Status == NoteOpen {
				note.Status = NoteTriaged
			}
			break
		}
		if attached == nil {
			return nil
		}
		now := e.now()
		doc.UpdatedAt = now.Format(time.RFC3339Nano)
		e.rememberNoteTriageCache(job.root, expectedSig, fDigest, *attached, job.resolved, now)
		return e.store.Save(doc)
	}); err != nil {
		e.logger.Warn("attention triage not attached", "worktree", job.root, "note", noteID, "error", err)
		return false
	}
	return attached != nil
}

func (e *Engine) attachNoteUnavailable(job triageJob, noteID, expectedSig string, cause error) {
	reason := model.ReasonFor(cause)
	if reason == "" {
		return
	}
	if err := e.store.withLock(job.root, func() error {
		doc, err := e.store.Load(job.root)
		if err != nil {
			return err
		}
		stamp := e.now().Format(time.RFC3339Nano)
		for i := range doc.Notes {
			note := &doc.Notes[i]
			if note.ID != noteID || !note.live() {
				continue
			}
			if NoteDeliverySignature(*note) != expectedSig {
				return nil
			}
			note.Triage = &TriageResult{
				Mode: string(job.resolved.Mode), Model: job.resolved.Model,
				TriagedAt: stamp, UnavailableReason: reason,
			}
			note.TriagePendingUntil = ""
			doc.UpdatedAt = stamp
			return e.store.Save(doc)
		}
		return nil
	}); err != nil {
		e.logger.Warn("attention triage failure not recorded", "worktree", job.root, "note", noteID, "error", err)
	}
}

func triageCacheKey(root, signature, focusDigest string) string {
	return root + "\x00" + signature + "\x00" + focusDigest
}

func (e *Engine) lookupTriageCache(root, signature, focusDigest string, resolved model.Resolved, now time.Time) (TriageResult, bool) {
	if e.opts.TriageCacheTTL <= 0 {
		return TriageResult{}, false
	}
	key := triageCacheKey(root, signature, focusDigest)
	e.mu.Lock()
	entry, ok := e.triageCache[key]
	e.mu.Unlock()
	if !ok || now.After(entry.expiresAt) {
		return TriageResult{}, false
	}
	if entry.mode != string(resolved.Mode) || entry.model != resolved.Model {
		return TriageResult{}, false
	}
	if entry.result.UnavailableReason != "" {
		return TriageResult{}, false
	}
	return entry.result, true
}

func (e *Engine) rememberNoteTriageCache(root, sig, fDigest string, result TriageResult, resolved model.Resolved, now time.Time) {
	if e.opts.TriageCacheTTL <= 0 || result.UnavailableReason != "" {
		return
	}
	expires := now.Add(e.opts.TriageCacheTTL)
	e.mu.Lock()
	defer e.mu.Unlock()
	for key, entry := range e.triageCache {
		if now.After(entry.expiresAt) {
			delete(e.triageCache, key)
		}
	}
	key := triageCacheKey(root, sig, fDigest)
	e.triageCache[key] = triageCacheEntry{
		result: result, expiresAt: expires,
		mode: string(resolved.Mode), model: resolved.Model,
	}
	for len(e.triageCache) > triageCacheMax {
		for key := range e.triageCache {
			delete(e.triageCache, key)
			break
		}
	}
}

func (e *Engine) reattachCachedTriage(root string, world runtimecore.World, doc *WorktreeNotes, now time.Time) bool {
	if e.opts.Resolve == nil || e.opts.TriageCacheTTL <= 0 {
		return false
	}
	anyCandidate := false
	for i := range doc.Notes {
		note := &doc.Notes[i]
		if note.live() && noteWantsTriage(*note, noteFocusDigest(*note, doc.Focus), now) {
			anyCandidate = true
			break
		}
	}
	if !anyCandidate {
		return false
	}
	e.mu.Lock()
	hasEntries := len(e.triageCache) > 0
	e.mu.Unlock()
	if !hasEntries {
		return false
	}
	resolved := e.opts.Resolve()
	if !resolved.Enabled || resolved.Reason != "" {
		return false
	}
	changed := false
	for i := range doc.Notes {
		note := &doc.Notes[i]
		fDigest := noteFocusDigest(*note, doc.Focus)
		if !note.live() || !noteWantsTriage(*note, fDigest, now) {
			continue
		}
		cached, ok := e.lookupTriageCache(root, NoteDeliverySignature(*note), fDigest, resolved, now)
		if !ok {
			continue
		}
		copied := cached
		copied.FocusDigest = fDigest
		note.Triage = &copied
		note.TriagePendingUntil = ""
		if note.Status == NoteOpen {
			note.Status = NoteTriaged
		}
		e.recordCachedNoteTriageTelemetry(triageJob{root: root, world: world, resolved: resolved}, *note, cached)
		changed = true
	}
	if changed {
		doc.UpdatedAt = now.Format(time.RFC3339Nano)
	}
	return changed
}

// attachUnavailable records the fixed reason a triage could not run, so
// `oberth attn notes` can say why instead of looking unconfigured.
func (e *Engine) attachUnavailable(job triageJob, cause error) {
	reason := model.ReasonFor(cause)
	if reason == "" {
		return
	}
	if err := e.store.withLock(job.root, func() error {
		doc, err := e.store.Load(job.root)
		if err != nil {
			return err
		}
		if triageScopeDigest(ActiveNotes(doc)) != job.scopeDigest {
			return nil
		}
		stamp := e.now().Format(time.RFC3339Nano)
		changed := false
		for i := range doc.Notes {
			note := &doc.Notes[i]
			if !note.live() {
				continue
			}
			note.Triage = &TriageResult{
				Mode: string(job.resolved.Mode), Model: job.resolved.Model,
				TriagedAt: stamp, UnavailableReason: reason,
			}
			note.TriagePendingUntil = ""
			changed = true
		}
		if !changed {
			return nil
		}
		doc.UpdatedAt = stamp
		return e.store.Save(doc)
	}); err != nil {
		e.logger.Warn("attention triage failure not recorded", "worktree", job.root, "error", err)
	}
}

func triageResultFor(note *Note, job triageJob, result model.WorldTriageResult, fDigest string, now time.Time) *TriageResult {
	taskRelevant, needsHuman, urgency, confidence := result.TaskRelevant, result.NeedsHuman, result.Urgency, result.Confidence
	tr := &TriageResult{
		Mode:                  string(job.resolved.Mode),
		Model:                 result.Model,
		TaskRelevant:          &taskRelevant,
		NeedsHuman:            &needsHuman,
		Urgency:               urgency,
		NextOption:            result.NextOption,
		Confidence:            confidence,
		Summary:               result.Summary,
		TriagedAt:             now.UTC().Format(time.RFC3339Nano),
		AutoReconcileEligible: reconcileEligible(*note, job, result),
		FocusDigest:           fDigest,
	}
	if note.Safety == runtimecore.SafetyHumanDecision {
		floor := 0.85
		if tr.NeedsHuman == nil || *tr.NeedsHuman < floor {
			tr.NeedsHuman = &floor
		}
		if tr.NextOption != "continue_without_action" {
			tr.NextOption = "ask_user_for_context"
		}
		tr.AutoReconcileEligible = false
	}
	if job.resolved.Mode == string(model.ModeStrict) {
		tr.NextOption = ""
		tr.Summary = ""
		tr.AutoReconcileEligible = false
	}
	return tr
}

// noteFocusDigest reduces the worktree focus to its relationship with one note:
// empty when no focus is set, "direct" when the note's own service is focused,
// "impacted:<services>" when focused services sit downstream of the note, or
// "unrelated" when focus is active but does not overlap this note at all.
// Keying triage invalidation and cache reuse on this relationship stops
// unrelated focus churn from triggering repeated LLM triage calls.
func noteFocusDigest(note Note, focus *WorktreeFocus) string {
	if focus == nil || len(focus.Services) == 0 {
		return ""
	}
	focused := make(map[string]bool, len(focus.Services))
	for _, svc := range focus.Services {
		svc = strings.TrimSpace(svc)
		if svc != "" {
			focused[svc] = true
		}
	}
	if len(focused) == 0 {
		return ""
	}
	if note.Service != "" && focused[note.Service] {
		return "direct"
	}
	var overlap []string
	seen := map[string]bool{}
	for _, imp := range note.Impacted {
		if focused[imp] && !seen[imp] {
			seen[imp] = true
			overlap = append(overlap, imp)
		}
	}
	if len(overlap) > 0 {
		sort.Strings(overlap)
		return "impacted:" + strings.Join(overlap, ",")
	}
	return "unrelated"
}

// noteMustDeliverImmediately reports whether a finding must bypass the
// asynchronous triage holdback and low-relevance suppression. Human decisions,
// cascading faults with impacted downstream services, focused critical faults,
// and any critical fault before focus is established always deliver immediately.
// An isolated leaf critical service outside the active focus (for example an
// optional flapping background worker) may wait briefly for triage and be
// suppressed when classified as low relevance.
func noteMustDeliverImmediately(note Note, focus *WorktreeFocus) bool {
	if note.Safety == runtimecore.SafetyHumanDecision {
		return true
	}
	if note.Severity != runtimecore.SeverityCritical {
		return false
	}
	if len(note.Impacted) > 0 {
		return true
	}
	return noteFocusDigest(note, focus) != "unrelated"
}

func taskContextForTriage(ctx context.Context, root string, world runtimecore.World, focus *WorktreeFocus) model.TaskContext {
	task := model.TaskContext{Task: triageTaskSummary}
	if focus == nil {
		return task
	}
	if len(focus.Services) > 0 {
		task.Services = append([]string(nil), focus.Services...)
	}
	if len(focus.TouchedFiles) > 0 {
		task.TouchedFiles = append([]string(nil), focus.TouchedFiles...)
	}
	if symbols := ExtractSemanticDiffTokens(ctx, root, focus.TouchedFiles); len(symbols) > 0 {
		task.ChangedSymbols = symbols
	}
	branch := strings.TrimSpace(world.Worktree.Branch)
	var b strings.Builder
	if hint := strings.TrimSpace(focus.TaskHint); hint != "" {
		b.WriteString(hint)
		if len(task.Services) > 0 {
			b.WriteString(" (touched services: ")
			b.WriteString(strings.Join(task.Services, ", "))
			b.WriteString(")")
		}
		if branch != "" {
			b.WriteString(" [branch: ")
			b.WriteString(branch)
			b.WriteString("]")
		}
		task.Task = b.String()
		return task
	}
	if len(task.Services) == 0 {
		return task
	}
	b.WriteString("Focus on services ")
	b.WriteString(strings.Join(task.Services, ", "))
	if branch != "" {
		b.WriteString(" on branch ")
		b.WriteString(branch)
	}
	b.WriteString(".")
	task.Task = b.String()
	return task
}

func targetFindingFromNote(note Note, world runtimecore.World) model.TargetFinding {
	target := model.TargetFinding{
		Service:    note.Service,
		Kind:       note.Kind,
		Severity:   note.Severity,
		Safety:     note.Safety,
		Impacted:   append([]string(nil), note.Impacted...),
		FirstError: note.FirstError,
		Loop:       note.Loop,
	}
	for _, service := range world.Services {
		if service.Name == note.Service && service.PortHolder != nil {
			target.PortHolderKind = string(service.PortHolder.Kind)
			break
		}
	}
	return target
}

// reconcileEligible is the bounded rule behind the reconcile mode: a local
// restart of this worktree's own service, no person needed, a confident answer,
// no crash loop and no listener this run does not own. Everything else stays a
// human decision even when the model is certain.
func reconcileEligible(note Note, job triageJob, result model.WorldTriageResult) bool {
	if job.resolved.Mode != string(model.ModeReconcile) {
		return false
	}
	if note.Safety != runtimecore.SafetyLocalRestart {
		return false
	}
	if result.NeedsHuman > 0.25 {
		return false
	}
	if result.Confidence == nil || *result.Confidence < 0.80 {
		return false
	}
	if note.Kind == runtimecore.DriftRepeatedCrash || (note.Loop != nil && note.Loop.Kind == runtimecore.LoopCrashLoop) {
		return false
	}
	for _, service := range job.world.Services {
		if service.Name != note.Service || service.PortHolder == nil {
			continue
		}
		// A previous generation of the same service is ours to replace; any
		// other listener is a person's call.
		if service.PortHolder.Kind != state.PortHolderPrevious {
			return false
		}
	}
	return true
}

func (e *Engine) breakerOpen(now time.Time) bool {
	return e.breaker.Open(now)
}

func (e *Engine) recordFailure(slot model.BreakerSlot, err error) {
	tripped, streak, delay := e.breaker.RecordOutcome(e.now(), slot, err)
	if !tripped {
		return
	}
	e.logger.Warn("attention triage paused after transport failure",
		"reason", model.ReasonFor(err), "cooldown", delay, "open_streak", streak)
}

// ------------------------------------------------------------- derivation ---

// DeriveNotes reduces a world to tracked notes against the previous document.
// It is pure: the same world, the same previous document and the same clock
// produce the same document, and no file is read or written here. The bool says
// whether the note content changed; a revision or health move is the caller's
// second reason to save.
func DeriveNotes(world runtimecore.World, previous WorktreeNotes, now time.Time) (WorktreeNotes, bool) {
	root := filepath.Clean(strings.TrimSpace(world.Worktree.Root))
	stamp := now.UTC().Format(time.RFC3339Nano)
	doc := WorktreeNotes{
		Schema:        NotesSchema,
		WorktreeID:    WorktreeID(root),
		WorktreeRoot:  root,
		Group:         world.Worktree.Group,
		WorldRevision: world.Revision,
		WorldHealth:   world.Health,
		UpdatedAt:     stamp,
		Focus:         preserveFocus(previous.Focus, now),
	}

	candidates := candidateNotes(world, root)
	previousByID := make(map[string]Note, len(previous.Notes))
	for _, note := range previous.Notes {
		previousByID[note.ID] = note
	}
	current := make(map[string]bool, len(candidates))

	merged := make([]Note, 0, len(candidates)+len(previous.Notes))
	changed := false
	for _, candidate := range candidates {
		current[candidate.ID] = true
		before, known := previousByID[candidate.ID]
		if !known {
			candidate.Status = NoteOpen
			candidate.FirstSeen, candidate.LastSeen = stamp, stamp
			merged = append(merged, candidate)
			changed = true
			continue
		}
		note := before
		note.WorktreeID, note.WorktreeRoot = candidate.WorktreeID, candidate.WorktreeRoot
		note.Group, note.WorldRevision = candidate.Group, candidate.WorldRevision
		note.Severity, note.Summary = candidate.Severity, candidate.Summary
		note.Impacted, note.Command, note.Safety = candidate.Impacted, candidate.Command, candidate.Safety
		note.Loop = candidate.Loop
		if candidate.FirstError != "" {
			note.FirstError = candidate.FirstError
		}
		if note.Status == NoteResolved || note.Status == "" {
			// The same identity is live again: a new occurrence, not a
			// resurrection of the old delivery cursor.
			note.Status = NoteOpen
			note.FirstSeen = stamp
			note.ResolvedAt = ""
			note.DeliveredAt, note.DeliveredRev, note.DeliveredSig, note.DeliveredTriageSig = "", "", "", ""
			note.Triage = nil
			note.TriagePendingUntil = ""
			changed = true
		}
		note.LastSeen = stamp
		if NoteDeliverySignature(note) != NoteDeliverySignature(before) {
			note.Triage = nil
			note.TriagePendingUntil = ""
			note.DeliveredTriageSig = ""
			if note.Status == NoteTriaged {
				note.Status = NoteOpen
			}
			changed = true
		} else if noteSignature(note) != noteSignature(before) {
			changed = true
		}
		merged = append(merged, note)
	}

	for _, before := range previous.Notes {
		if current[before.ID] {
			continue
		}
		switch before.Status {
		case NoteResolved, NoteSuppressed:
			merged = append(merged, before)
		default:
			resolved := before
			resolved.Status = NoteResolved
			resolved.ResolvedAt = stamp
			resolved.WorldRevision = world.Revision
			resolved.Loop = nil
			resolved.TriagePendingUntil = ""
			merged = append(merged, resolved)
			changed = true
		}
	}

	doc.Notes = orderNotes(merged)
	return doc, changed
}

// candidateNotes is the deterministic half: every current root cause, every
// non-fatal drift, and every loop signal no root cause already names.
func candidateNotes(world runtimecore.World, root string) []Note {
	base := Note{
		WorktreeID:    WorktreeID(root),
		WorktreeRoot:  root,
		Group:         world.Worktree.Group,
		WorldRevision: world.Revision,
	}
	var notes []Note
	rootedServices := map[string]bool{}
	for _, cause := range world.Diagnosis.RootCauses {
		note := base
		note.ID = "cause:" + causeIdentity(cause)
		note.Service = cause.Service
		note.Kind = cause.Kind
		note.Severity = cause.Severity
		note.Summary = cause.Summary
		note.Impacted = append([]string(nil), cause.Impacted...)
		note.FirstError = model.RedactLine(cause.FirstError)
		note.Command = cause.Command
		note.Safety = safetyFor(cause.Kind, cause.Command)
		notes = append(notes, note)
		rootedServices[cause.Service] = true
	}
	for _, service := range world.Services {
		for _, drift := range service.Drifts {
			switch drift.Kind {
			case runtimecore.DriftCodeStale, runtimecore.DriftBinaryStale, runtimecore.DriftManifestStale:
			default:
				continue
			}
			note := base
			note.ID = "drift:" + service.Name + ":" + string(drift.Kind)
			note.Service = service.Name
			note.Kind = drift.Kind
			note.Severity = drift.Severity
			note.Summary = drift.Summary
			note.FirstError = model.RedactLine(service.FirstError)
			note.Command = drift.Command
			note.Safety = safetyFor(drift.Kind, drift.Command)
			notes = append(notes, note)
		}
	}
	for i := range world.Diagnosis.Loops {
		loop := world.Diagnosis.Loops[i]
		if rootedServices[loop.Service] {
			// The root cause already names this service; a second note would
			// be the same alert twice under a different id.
			continue
		}
		summary := loop.Summary
		if summary == "" {
			summary = fmt.Sprintf("%d repeated %s events", loop.Count, loop.Kind)
		}
		note := base
		note.ID = "loop:" + loop.Service + ":" + string(loop.Kind)
		note.Service = loop.Service
		note.Kind = loopDriftKind(loop.Kind)
		note.Severity = runtimecore.SeverityCritical
		note.Summary = summary
		note.Loop = &loop
		note.Command = loop.Recommendation
		note.Safety = runtimecore.SafetyReadOnly
		notes = append(notes, note)
	}
	return notes
}

func causeIdentity(cause runtimecore.RootCause) string {
	if strings.TrimSpace(cause.ID) != "" {
		return cause.ID
	}
	return cause.Service + ":" + string(cause.Kind)
}

func loopDriftKind(kind runtimecore.LoopKind) runtimecore.DriftKind {
	if kind == runtimecore.LoopCrashLoop {
		return runtimecore.DriftRepeatedCrash
	}
	return ""
}

// safetyFor names what kind of act the note's next command performs. It reads
// the command the world already derived rather than inferring one, so a note
// can never suggest an act the reducer did not offer.
func safetyFor(kind runtimecore.DriftKind, command string) string {
	switch {
	case strings.HasPrefix(command, "oberth restart"):
		return runtimecore.SafetyLocalRestart
	case kind == runtimecore.DriftPortOccupied, kind == runtimecore.DriftUnownedListener:
		return runtimecore.SafetyHumanDecision
	default:
		return runtimecore.SafetyReadOnly
	}
}

// triageScopeDigest fingerprints the active causal findings a triage job is
// about. An unrelated world revision or a fresh worktree focus update that
// leaves the findings unchanged must not drop a settled job (runTriage reloads
// the latest focus from disk before calling the provider).
func triageScopeDigest(notes []Note) string {
	if len(notes) == 0 {
		return ""
	}
	ordered := append([]Note(nil), notes...)
	sort.SliceStable(ordered, func(i, j int) bool { return ordered[i].ID < ordered[j].ID })
	h := sha256.New()
	for _, note := range ordered {
		_, _ = fmt.Fprintf(h, "%s\x00%s\x00", note.ID, NoteDeliverySignature(note))
	}
	return hex.EncodeToString(h.Sum(nil))
}

// clearTriagePending releases the delivery holdback on every note of a
// worktree so a stalled or broken triage fails open immediately.
func (e *Engine) clearTriagePending(root string) {
	if err := e.store.withLock(root, func() error {
		doc, err := e.store.Load(root)
		if err != nil {
			return err
		}
		changed := false
		for i := range doc.Notes {
			note := &doc.Notes[i]
			if note.TriagePendingUntil == "" {
				continue
			}
			note.TriagePendingUntil = ""
			changed = true
		}
		if !changed {
			return nil
		}
		doc.UpdatedAt = e.now().Format(time.RFC3339Nano)
		return e.store.Save(doc)
	}); err != nil {
		e.logger.Warn("attention triage holdback not released", "worktree", root, "error", err)
	}
}

// noteSignature is the content a change is measured against. LastSeen and the
// per-note revision move on their own and must not count as news.
func noteSignature(note Note) string {
	loop := ""
	if note.Loop != nil {
		loop = string(note.Loop.Kind) + ":" + fmt.Sprint(note.Loop.Count)
	}
	return strings.Join([]string{
		string(note.Status), string(note.Severity), note.Service, string(note.Kind),
		note.Summary, note.FirstError, note.Command, note.Safety,
		strings.Join(note.Impacted, ","), loop,
	}, "\x00")
}

// orderNotes keeps live notes first in the order a person should read them, and
// at most MaxResolvedNotes of history after them.
func orderNotes(notes []Note) []Note {
	var live, resolved []Note
	for _, note := range notes {
		if note.Status == NoteResolved {
			resolved = append(resolved, note)
			continue
		}
		live = append(live, note)
	}
	sort.SliceStable(live, func(i, j int) bool {
		if severityRank(live[i].Severity) != severityRank(live[j].Severity) {
			return severityRank(live[i].Severity) < severityRank(live[j].Severity)
		}
		if live[i].Service != live[j].Service {
			return live[i].Service < live[j].Service
		}
		return live[i].ID < live[j].ID
	})
	sort.SliceStable(resolved, func(i, j int) bool {
		return resolved[i].ResolvedAt > resolved[j].ResolvedAt
	})
	if len(resolved) > MaxResolvedNotes {
		resolved = resolved[:MaxResolvedNotes]
	}
	return append(live, resolved...)
}

// KindLabel is the short word a reader sees for a note's cause. It keeps
// `attn notes` from printing an empty column for a loop with no drift kind.
func KindLabel(note Note) string {
	if note.Kind != "" {
		return string(note.Kind)
	}
	if note.Loop != nil {
		return string(note.Loop.Kind)
	}
	return "finding"
}
