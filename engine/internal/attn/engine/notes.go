// Package attnengine is Attention's native half: a tracked note per causal
// finding in a worktree's Runtime World, plus an optional in-process triage of
// those notes.
//
// The split inside this package is the design:
//
//   - Deriving notes is deterministic and always on. It reads a
//     runtimecore.World and writes one owner-only JSON document per worktree.
//     No key, no network and no settings file are involved, so a person who
//     never enabled Attention still gets a note the moment something breaks.
//   - Triage is optional and asynchronous. It attaches a recommendation to a
//     note under a world-revision compare-and-swap, so a slow answer can never
//     describe a world that has moved on.
//
// Nothing here starts, stops or restarts a service, and nothing here is
// consulted by status, up, down, restart or logs.
package attnengine

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/sheathedsharp/option-berth/engine/internal/attn"
	"github.com/sheathedsharp/option-berth/engine/internal/attn/model"
	"github.com/sheathedsharp/option-berth/engine/internal/runtimecore"
	"github.com/sheathedsharp/option-berth/engine/internal/runtimesvc"
)

const (
	// NotesSchema is the version tag of one worktree's note document.
	NotesSchema = "oberth.attn.notes/v1"
	// MaxResolvedNotes is how much resolved history one worktree keeps. A note
	// that stopped being true is worth a short audit trail, not an archive.
	MaxResolvedNotes = 10
	// maxNotesFile bounds a read. A document larger than this is not one this
	// build wrote.
	maxNotesFile = 1 << 20
	// maxBriefRunes bounds the mid-turn text a native hook may inject.
	maxBriefRunes = 500
)

// NoteStatus is where a tracked note is in its life. open and triaged are the
// live states, delivered records that an agent turn already saw it, resolved
// records that the world stopped producing it, and suppressed is a person's
// explicit "do not raise this again".
type NoteStatus string

const (
	NoteOpen       NoteStatus = "open"
	NoteTriaged    NoteStatus = "triaged"
	NoteDelivered  NoteStatus = "delivered"
	NoteResolved   NoteStatus = "resolved"
	NoteSuppressed NoteStatus = "suppressed"
)

// TriageResult is what System-1 said about a note, if anything. Every field is
// a recommendation: none of them grants an action, and none of them is a
// runtime fact.
type TriageResult struct {
	Mode                  string   `json:"mode,omitempty"`
	Model                 string   `json:"model,omitempty"`
	TaskRelevant          *float64 `json:"task_relevant,omitempty"`
	NeedsHuman            *float64 `json:"needs_human,omitempty"`
	Urgency               *float64 `json:"urgency,omitempty"`
	NextOption            string   `json:"next_option,omitempty"`
	Confidence            *float64 `json:"confidence,omitempty"`
	Summary               string   `json:"summary,omitempty"`
	TriagedAt             string   `json:"triaged_at,omitempty"`
	UnavailableReason     string   `json:"unavailable_reason,omitempty"`
	AutoReconcileEligible bool     `json:"auto_reconcile_eligible,omitempty"`
	// FocusDigest names the worktree focus this answer was given. A later
	// focus change makes the answer stale and asks for a fresh triage.
	FocusDigest string `json:"focus_digest,omitempty"`
}

// Note is one tracked causal finding about a worktree.
//
// WorktreeRoot is local: it is the key a person reads, and it never travels to
// a provider (EvaluateWorld hashes it). FirstError is already redacted by the
// time it is stored.
type Note struct {
	ID            string                  `json:"id"`
	WorktreeID    string                  `json:"worktree_id"`
	WorktreeRoot  string                  `json:"worktree_root,omitempty"`
	Group         string                  `json:"group,omitempty"`
	WorldRevision string                  `json:"world_revision,omitempty"`
	Status        NoteStatus              `json:"status"`
	Severity      runtimecore.Severity    `json:"severity"`
	Service       string                  `json:"service,omitempty"`
	Kind          runtimecore.DriftKind   `json:"kind,omitempty"`
	Summary       string                  `json:"summary"`
	Impacted      []string                `json:"impacted,omitempty"`
	FirstError    string                  `json:"first_error,omitempty"`
	Loop          *runtimecore.LoopSignal `json:"loop,omitempty"`
	Command       string                  `json:"command,omitempty"`
	Safety        string                  `json:"safety"`
	FirstSeen     string                  `json:"first_seen"`
	LastSeen      string                  `json:"last_seen"`
	ResolvedAt    string                  `json:"resolved_at,omitempty"`
	DeliveredAt   string                  `json:"delivered_at,omitempty"`
	// DeliveredRev is the world revision already injected into an agent turn.
	// It is what keeps a PostToolUse hook from repeating the same alert on
	// every tool call.
	DeliveredRev string `json:"delivered_rev,omitempty"`
	// DeliveredSig fingerprints the substantive finding content last injected.
	// It is what keeps an unrelated world revision from re-delivering the
	// same note.
	DeliveredSig string `json:"delivered_sig,omitempty"`
	// DeliveredTriageSig fingerprints actionable triage last injected.
	DeliveredTriageSig string `json:"delivered_triage_sig,omitempty"`
	// TriagePendingUntil bounds the mid-turn holdback while asynchronous triage
	// is in flight. Delivery fails open once the deadline passes.
	TriagePendingUntil string        `json:"triage_pending_until,omitempty"`
	Triage             *TriageResult `json:"triage,omitempty"`
}

// WorktreeFocus records what the agent is currently working on in this
// worktree: recently touched services, repo-relative touched files, and an
// optional redacted task hint. All fields stay local and bounded; only
// sanitized summaries cross into the optional semantic `attn` decision model.
type WorktreeFocus struct {
	Services     []string `json:"services,omitempty"`
	TouchedFiles []string `json:"touched_files,omitempty"`
	TaskHint     string   `json:"task_hint,omitempty"`
	UpdatedAt    string   `json:"updated_at,omitempty"`
}

// FocusSignal is one hook-observed activity signal merged into WorktreeFocus.
type FocusSignal struct {
	Services []string
	Files    []string
	TaskHint string
}

// WorktreeNotes is the whole document for one worktree.
type WorktreeNotes struct {
	Schema        string                  `json:"schema"`
	WorktreeID    string                  `json:"worktree_id"`
	WorktreeRoot  string                  `json:"worktree_root,omitempty"`
	Group         string                  `json:"group,omitempty"`
	WorldRevision string                  `json:"world_revision,omitempty"`
	WorldHealth   runtimecore.WorldHealth `json:"world_health,omitempty"`
	UpdatedAt     string                  `json:"updated_at,omitempty"`
	Focus         *WorktreeFocus          `json:"focus,omitempty"`
	Notes         []Note                  `json:"notes,omitempty"`
}

const (
	FocusTTL              = 15 * time.Minute
	maxFocusServices      = 6
	focusTouchInterval    = 60 * time.Second
	minBriefFirstError    = 80
	preferBriefFirstError = 140
)

// MidTurnBrief is one bounded, non-blocking finding for a native hook.
type MidTurnBrief struct {
	Revision string
	Text     string
}

// WorktreeID is the stable, non-reversible identity a note is filed under.
func WorktreeID(root string) string { return model.WorktreeID(root) }

// NotesDir is where every worktree's note document lives.
func NotesDir(home string) string {
	return filepath.Join(home, attn.AttentionDir, "notes")
}

// NotesPath is one worktree's note document.
func NotesPath(home, root string) string {
	return filepath.Join(NotesDir(home), WorktreeID(root)+".json")
}

// NoteStore persists note documents under one BERTH_HOME. It is a value: two
// callers in two processes share the same file, not the same struct.
type NoteStore struct {
	Home string
}

// Load reads one worktree's document. A missing document is an empty one, not
// an error: "no notes yet" is the normal state of a healthy worktree. A
// malformed document is an error, and the caller decides whether to replace it.
func (s NoteStore) Load(root string) (WorktreeNotes, error) {
	doc := WorktreeNotes{
		Schema: NotesSchema, WorktreeID: WorktreeID(root), WorktreeRoot: filepath.Clean(root),
	}
	info, err := os.Stat(NotesPath(s.Home, root))
	if err != nil {
		if os.IsNotExist(err) {
			return doc, nil
		}
		return doc, fmt.Errorf("reading attention notes: %w", err)
	}
	if !info.Mode().IsRegular() || info.Size() > maxNotesFile {
		return doc, errors.New("attention notes are not a readable document")
	}
	data, err := os.ReadFile(NotesPath(s.Home, root))
	if err != nil {
		return doc, fmt.Errorf("reading attention notes: %w", err)
	}
	var loaded WorktreeNotes
	if err := json.Unmarshal(data, &loaded); err != nil {
		return doc, errors.New("attention notes are not valid JSON")
	}
	if loaded.Schema != "" && loaded.Schema != NotesSchema {
		return doc, errors.New("attention notes schema is unsupported")
	}
	loaded.WorktreeID = WorktreeID(root)
	loaded.WorktreeRoot = filepath.Clean(root)
	loaded.Schema = NotesSchema
	return loaded, nil
}

// Save publishes one document atomically at 0600. The temporary file is
// created in the destination directory so the rename cannot cross a device.
func (s NoteStore) Save(doc WorktreeNotes) error {
	if strings.TrimSpace(doc.WorktreeRoot) == "" {
		return errors.New("attention notes: worktree root is required")
	}
	doc.Schema = NotesSchema
	doc.WorktreeID = WorktreeID(doc.WorktreeRoot)
	if doc.UpdatedAt == "" {
		doc.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)
	}
	dir := NotesDir(s.Home)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create attention notes directory: %w", err)
	}
	_ = os.Chmod(dir, 0o700)
	data, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return fmt.Errorf("encode attention notes: %w", err)
	}
	tmp, err := os.CreateTemp(dir, ".notes-*.tmp")
	if err != nil {
		return fmt.Errorf("create temporary attention notes: %w", err)
	}
	name := tmp.Name()
	defer os.Remove(name)
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("restrict attention notes: %w", err)
	}
	if _, err := tmp.Write(append(data, '\n')); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write attention notes: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync attention notes: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close attention notes: %w", err)
	}
	if err := os.Rename(name, NotesPath(s.Home, doc.WorktreeRoot)); err != nil {
		return fmt.Errorf("publish attention notes: %w", err)
	}
	return nil
}

// MarkNotesDelivered persists per-note delivery cursors (for example from MCP
// piggybacked alerts) under the same per-worktree lock hooks use, so hooks and
// MCP never deliver the same unchanged alert twice. A mark whose content
// signature no longer matches the live note is skipped so a newer finding is
// never silently suppressed.
func (s NoteStore) MarkNotesDelivered(root string, marks []attn.DeliveredNoteMark, at time.Time) error {
	if strings.TrimSpace(root) == "" || len(marks) == 0 {
		return nil
	}
	if _, err := os.Stat(NotesPath(s.Home, root)); err != nil {
		return nil
	}
	byID := make(map[string]attn.DeliveredNoteMark, len(marks))
	for _, m := range marks {
		if strings.TrimSpace(m.ID) != "" && m.ContentSig != "" {
			byID[m.ID] = m
		}
	}
	if len(byID) == 0 {
		return nil
	}
	return s.withLock(root, func() error {
		doc, err := s.Load(root)
		if err != nil {
			return err
		}
		stamp := at.UTC().Format(time.RFC3339Nano)
		changed := false
		for i := range doc.Notes {
			note := &doc.Notes[i]
			if !note.live() {
				continue
			}
			mark, ok := byID[note.ID]
			if !ok {
				continue
			}
			if NoteDeliverySignature(*note) != mark.ContentSig {
				continue
			}
			if note.DeliveredSig == mark.ContentSig && note.DeliveredTriageSig == mark.TriageSig {
				continue
			}
			rev := mark.WorldRevision
			if rev == "" {
				rev = doc.WorldRevision
			}
			note.DeliveredRev = rev
			note.DeliveredSig = mark.ContentSig
			note.DeliveredTriageSig = mark.TriageSig
			note.DeliveredAt = stamp
			if note.Status == NoteOpen || note.Status == NoteTriaged {
				note.Status = NoteDelivered
			}
			changed = true
		}
		if !changed {
			return nil
		}
		doc.UpdatedAt = stamp
		return s.Save(doc)
	})
}

// MarkDelivered records that the notes active at revision were shown to an
// agent turn. It is a read-modify-write, so it runs under the same file lock the
// hook and the runtime service share.
func (s NoteStore) MarkDelivered(root, revision string, at time.Time) error {
	if strings.TrimSpace(revision) == "" {
		return errors.New("attention notes: revision is required")
	}
	return s.withLock(root, func() error {
		doc, err := s.Load(root)
		if err != nil {
			return err
		}
		changed := false
		for i := range doc.Notes {
			note := &doc.Notes[i]
			if !note.live() || note.DeliveredRev == revision {
				continue
			}
			stampDelivery(note, revision, at.UTC().Format(time.RFC3339Nano))
			if note.Status == NoteOpen || note.Status == NoteTriaged {
				note.Status = NoteDelivered
			}
			changed = true
		}
		if !changed {
			return nil
		}
		doc.UpdatedAt = at.UTC().Format(time.RFC3339Nano)
		return s.Save(doc)
	})
}

// withLock runs fn while holding the per-worktree note lock. The lock is the
// runtime service's own advisory lock: one implementation, one behaviour on
// every platform. A busy lock is retried for a short bounded window and then
// reported, never ignored — a lost update would either repeat an alert or drop
// one.
func (s NoteStore) withLock(root string, fn func() error) error {
	dir := NotesDir(s.Home)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create attention notes directory: %w", err)
	}
	path := filepath.Join(dir, WorktreeID(root)+".lock")
	deadline := time.Now().Add(500 * time.Millisecond)
	for {
		lock, err := runtimesvc.AcquireLock(path)
		if err == nil {
			runErr := fn()
			return errors.Join(runErr, lock.Release())
		}
		if !runtimesvc.IsAlreadyRunning(err) {
			return err
		}
		if time.Now().After(deadline) {
			return errors.New("attention notes are busy; try again")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// ActiveNotes returns the live notes of a document, ordered the way a reader
// should act on them: severity first, then the triage's urgency, then age. A
// resolved note is history and never appears here.
func ActiveNotes(doc WorktreeNotes) []Note {
	var active []Note
	for _, note := range doc.Notes {
		if note.live() {
			active = append(active, note)
		}
	}
	sort.SliceStable(active, func(i, j int) bool {
		if severityRank(active[i].Severity) != severityRank(active[j].Severity) {
			return severityRank(active[i].Severity) < severityRank(active[j].Severity)
		}
		ui, uj := urgencyOf(active[i]), urgencyOf(active[j])
		if ui != uj {
			return ui > uj
		}
		if active[i].Service != active[j].Service {
			return active[i].Service < active[j].Service
		}
		return active[i].ID < active[j].ID
	})
	return active
}

// ResolvedNotes returns the kept resolved history, newest first.
func ResolvedNotes(doc WorktreeNotes) []Note {
	var resolved []Note
	for _, note := range doc.Notes {
		if note.Status == NoteResolved {
			resolved = append(resolved, note)
		}
	}
	sort.SliceStable(resolved, func(i, j int) bool {
		return resolved[i].ResolvedAt > resolved[j].ResolvedAt
	})
	return resolved
}

// TakeMidTurnBrief is the PostToolUse fast path: one file read, at most one
// atomic write, no subprocess and no network. It returns false when every live
// note has already been delivered at the current world revision, which is what
// keeps an agent turn from seeing the same alert on every tool call.
func (s NoteStore) TakeMidTurnBrief(root string) (MidTurnBrief, bool) {
	return s.TakeMidTurnBriefFor(root, nil)
}

// TakeMidTurnBriefFor narrows the brief to services the caller's task scope
// includes under the default deterministic delivery policy.
func (s NoteStore) TakeMidTurnBriefFor(root string, services []string) (MidTurnBrief, bool) {
	return s.TakeMidTurnBriefWithPolicy(root, services, attn.DefaultDeliveryPolicy())
}

// TakeMidTurnBriefWithPolicy narrows the brief to services the caller's task
// scope includes and applies policy (focus filtering + DIY mute/always_alert).
func (s NoteStore) TakeMidTurnBriefWithPolicy(root string, services []string, policy attn.DeliveryPolicy) (MidTurnBrief, bool) {
	if _, err := os.Stat(NotesPath(s.Home, root)); err != nil {
		return MidTurnBrief{}, false
	}
	scope := make(map[string]bool, len(services))
	for _, service := range services {
		scope[service] = true
	}
	var brief MidTurnBrief
	var ok bool
	err := s.withLock(root, func() error {
		doc, err := s.Load(root)
		if err != nil || strings.TrimSpace(doc.WorldRevision) == "" {
			return nil
		}
		var fresh []Note
		nowTime := time.Now().UTC()
		for _, note := range ActiveNotes(doc) {
			if !NoteNeedsDelivery(note, doc.WorldRevision) {
				continue
			}
			if ShouldDeferMidTurnWithFocusPolicy(note, doc.Focus, nowTime, policy) {
				continue
			}
			if len(scope) > 0 && !noteInScope(note, scope) {
				continue
			}
			fresh = append(fresh, note)
		}
		if len(fresh) == 0 {
			return nil
		}
		deliveredIDs := make(map[string]bool, len(fresh))
		for _, note := range fresh {
			deliveredIDs[note.ID] = true
		}
		now := time.Now().UTC().Format(time.RFC3339Nano)
		for i := range doc.Notes {
			note := &doc.Notes[i]
			if !deliveredIDs[note.ID] || !note.live() {
				continue
			}
			stampDelivery(note, doc.WorldRevision, now)
			if note.Status == NoteOpen || note.Status == NoteTriaged {
				note.Status = NoteDelivered
			}
		}
		doc.UpdatedAt = now
		if err := s.Save(doc); err != nil {
			return err
		}
		brief = MidTurnBrief{Revision: doc.WorldRevision, Text: briefText(doc, fresh)}
		ok = true
		return nil
	})
	if err != nil || !ok {
		return MidTurnBrief{}, false
	}
	return brief, true
}

// noteInScope reports whether a note names a service in the caller's scope,
// directly or as the consumer of an impacted one.
func noteInScope(note Note, scope map[string]bool) bool {
	if scope[note.Service] {
		return true
	}
	for _, impacted := range note.Impacted {
		if scope[impacted] {
			return true
		}
	}
	return false
}

func truncateBriefRunes(s string, max int) string {
	if max <= 0 {
		return ""
	}
	runes := []rune(s)
	if len(runes) <= max {
		return s
	}
	if max == 1 {
		return "…"
	}
	return string(runes[:max-1]) + "…"
}

func briefRuneLen(s string) int { return len([]rune(s)) }

// briefText renders a bounded, fact-only sentence for a mid-turn hook.
func briefText(doc WorktreeNotes, notes []Note) string {
	const suffix = " Facts only; no service was changed."
	health := string(doc.WorldHealth)
	if health == "" {
		health = "unknown"
	}
	header := fmt.Sprintf("Oberth attention: %d open (health %s).", len(notes), health)

	overflowCue := func(remaining int) string {
		return fmt.Sprintf(" And %d more: `oberth attn notes`.", remaining)
	}

	appendTriageTags := func(part *strings.Builder, note Note) {
		if note.Safety == runtimecore.SafetyHumanDecision ||
			(note.Triage != nil && note.Triage.NeedsHuman != nil && *note.Triage.NeedsHuman >= 0.5) {
			part.WriteString(" [HUMAN_DECISION]")
		}
		if note.Triage != nil && note.Triage.AutoReconcileEligible {
			part.WriteString(" [reconcile-eligible]")
		}
	}

	appendTriageAdvice := func(part *strings.Builder, note Note, assessLimit int) {
		if note.Triage == nil || note.Triage.UnavailableReason != "" ||
			note.Triage.Mode == string(model.ModeStrict) {
			return
		}
		if note.Triage.NextOption != "" {
			part.WriteString(" Triage: ")
			part.WriteString(note.Triage.NextOption)
			if note.Triage.Urgency != nil && *note.Triage.Urgency >= 0.7 {
				part.WriteString(fmt.Sprintf(" (urgency %.2f)", *note.Triage.Urgency))
			}
			part.WriteString(".")
		}
		if assessLimit <= 0 || note.Triage.Summary == "" {
			return
		}
		part.WriteString(" Assessment: ")
		part.WriteString(truncateBriefRunes(note.Triage.Summary, assessLimit))
		part.WriteString(".")
	}

	renderNote := func(note Note, errLimit, assessLimit int) string {
		var part strings.Builder
		part.WriteString(" ")
		if note.Service != "" {
			part.WriteString(note.Service)
			part.WriteString(" ")
		}
		part.WriteString(note.Summary)
		part.WriteString(impactedBrief(note))
		appendTriageTags(&part, note)
		if note.FirstError != "" && errLimit > 0 {
			part.WriteString(" (first error: ")
			part.WriteString(truncateBriefRunes(note.FirstError, errLimit))
			part.WriteString(")")
		}
		if note.Command != "" {
			part.WriteString(" Next: ")
			part.WriteString(note.Command)
			part.WriteString(".")
		}
		appendTriageAdvice(&part, note, assessLimit)
		return part.String()
	}

	var body strings.Builder
	body.WriteString(header)
	used := briefRuneLen(header)

	for i := 0; i < len(notes) && i < 3; i++ {
		suffixBudget := briefRuneLen(suffix)
		reserve := suffixBudget
		if i < len(notes)-1 {
			reserve += briefRuneLen(overflowCue(len(notes) - (i + 1)))
		}
		errLimit := preferBriefFirstError
		if len(notes) > 1 {
			errLimit = 100
		}
		chunk := renderNote(notes[i], errLimit, 120)
		if used+briefRuneLen(chunk)+reserve > maxBriefRunes {
			if i == 0 {
				allowed := maxBriefRunes - used - reserve
				// Trim Assessment before shrinking FirstError, and never drop
				// FirstError below minBriefFirstError when it is present.
				for _, pair := range [][2]int{
					{preferBriefFirstError, 120},
					{100, 120},
					{100, 80},
					{minBriefFirstError, 80},
					{minBriefFirstError, 40},
					{minBriefFirstError, 0},
				} {
					candidate := renderNote(notes[0], pair[0], pair[1])
					chunk = candidate
					if briefRuneLen(candidate) <= allowed {
						break
					}
				}
				if briefRuneLen(chunk) > allowed {
					chunk = truncateBriefRunes(chunk, allowed)
				}
			} else {
				body.WriteString(overflowCue(len(notes) - i))
				break
			}
		}
		body.WriteString(chunk)
		used += briefRuneLen(chunk)
		if i == 2 && len(notes) > 3 {
			body.WriteString(overflowCue(len(notes) - 3))
			break
		}
	}
	body.WriteString(suffix)
	out := body.String()
	if briefRuneLen(out) > maxBriefRunes {
		return truncateBriefRunes(out, maxBriefRunes)
	}
	return out
}

func (n Note) live() bool {
	switch n.Status {
	case NoteOpen, NoteTriaged, NoteDelivered:
		return true
	}
	return false
}

func severityRank(severity runtimecore.Severity) int {
	switch severity {
	case runtimecore.SeverityCritical:
		return 0
	case runtimecore.SeverityHigh:
		return 1
	case runtimecore.SeverityWarning:
		return 2
	default:
		return 3
	}
}

func urgencyOf(note Note) float64 {
	if note.Triage != nil && note.Triage.Urgency != nil {
		return *note.Triage.Urgency
	}
	return -1
}

// NoteDeliverySignature is the substantive content of a finding used to
// deduplicate mid-turn delivery and Stop suppression. It ignores revision,
// timestamps, status and triage recommendations.
func NoteDeliverySignature(note Note) string {
	loop := ""
	if note.Loop != nil {
		loop = string(note.Loop.Kind) + ":" + fmt.Sprint(note.Loop.Count)
	}
	return strings.Join([]string{
		string(note.Severity), note.Service, string(note.Kind),
		note.Summary, note.FirstError, note.Command, note.Safety,
		strings.Join(note.Impacted, ","), loop,
	}, "\x00")
}

// CoversDelivered reports whether every active note tied to services was
// already injected mid-turn with a signature that still matches its content,
// and every named service is covered by at least one such note.
func (s NoteStore) CoversDelivered(root string, services []string) bool {
	if len(services) == 0 {
		return false
	}
	doc, err := s.Load(root)
	if err != nil {
		return false
	}
	scope := make(map[string]bool, len(services))
	for _, service := range services {
		if service != "" {
			scope[service] = true
		}
	}
	if len(scope) == 0 {
		return false
	}
	active := ActiveNotes(doc)
	if len(active) == 0 {
		return false
	}
	matched := false
	for _, note := range active {
		touches := scope[note.Service]
		for _, impacted := range note.Impacted {
			if scope[impacted] {
				touches = true
				break
			}
		}
		if !touches {
			continue
		}
		matched = true
		if note.DeliveredAt == "" || note.DeliveredSig == "" ||
			note.DeliveredSig != NoteDeliverySignature(note) {
			return false
		}
	}
	if !matched {
		return false
	}
	for service := range scope {
		covered := false
		for _, note := range active {
			if note.DeliveredAt == "" || note.DeliveredSig == "" ||
				note.DeliveredSig != NoteDeliverySignature(note) {
				continue
			}
			if note.Service == service {
				covered = true
				break
			}
			for _, impacted := range note.Impacted {
				if impacted == service {
					covered = true
					break
				}
			}
		}
		if !covered {
			return false
		}
	}
	return true
}

// StopHookFeedback is one bounded Stop-hook payload built from native notes.
type StopHookFeedback struct {
	EventID, Revision, Until, Body string
}

func noteEligibleForStopDelivery(note Note) bool {
	return NoteEligibleForStopDelivery(note)
}

func stopEventKind(note Note) attn.EventKind {
	switch note.Kind {
	case runtimecore.DriftPortOccupied, runtimecore.DriftUnownedListener:
		return attn.EventPortOccupied
	case runtimecore.DriftReadyTimeout:
		return attn.EventReadyTimeout
	case runtimecore.DriftRepeatedCrash:
		return attn.EventRepeatedCrash
	case runtimecore.DriftHealthFailing:
		return attn.EventHealthFailed
	default:
		return attn.EventServiceFailed
	}
}

func stopReason(note Note) string {
	if note.Kind != "" {
		return string(note.Kind)
	}
	if note.Loop != nil {
		return string(note.Loop.Kind)
	}
	return "finding"
}

// TakeStopFeedbackFor returns one undelivered critical/high or needs-human
// note for the task scope, marking it delivered like the mid-turn path.
func (s NoteStore) TakeStopFeedbackFor(root string, services []string) (StopHookFeedback, bool) {
	if _, err := os.Stat(NotesPath(s.Home, root)); err != nil {
		return StopHookFeedback{}, false
	}
	scope := make(map[string]bool, len(services))
	for _, service := range services {
		scope[service] = true
	}
	var out StopHookFeedback
	var ok bool
	err := s.withLock(root, func() error {
		doc, err := s.Load(root)
		if err != nil || strings.TrimSpace(doc.WorldRevision) == "" {
			return nil
		}
		active := ActiveNotes(doc)
		var candidates []Note
		for _, note := range active {
			if !NoteEligibleForStopDeliveryWithFocus(note, doc.Focus) {
				continue
			}
			if !NoteNeedsDelivery(note, doc.WorldRevision) {
				continue
			}
			if len(scope) > 0 && !noteInScope(note, scope) {
				continue
			}
			candidates = append(candidates, note)
		}
		if len(candidates) == 0 {
			return nil
		}
		sort.SliceStable(candidates, func(i, j int) bool {
			return severityRank(candidates[i].Severity) < severityRank(candidates[j].Severity)
		})
		chosen := candidates[0]
		now := time.Now().UTC().Format(time.RFC3339Nano)
		for i := range doc.Notes {
			note := &doc.Notes[i]
			if note.ID != chosen.ID || !note.live() {
				continue
			}
			stampDelivery(note, doc.WorldRevision, now)
			if note.Status == NoteOpen || note.Status == NoteTriaged {
				note.Status = NoteDelivered
			}
		}
		doc.UpdatedAt = now
		if err := s.Save(doc); err != nil {
			return err
		}
		status := "continue"
		needsHuman := chosen.Triage != nil && chosen.Triage.NeedsHuman != nil && *chosen.Triage.NeedsHuman >= 0.5
		if needsHuman {
			status = "human_required"
		}
		type item struct {
			Kind    attn.EventKind `json:"kind"`
			Service string         `json:"service"`
			Reason  string         `json:"reason,omitempty"`
			Summary string         `json:"summary,omitempty"`
			Command string         `json:"command,omitempty"`
		}
		type decisionSummary struct {
			NeedsHuman bool   `json:"needs_human,omitempty"`
			NextOption string `json:"next_option,omitempty"`
			Summary    string `json:"summary,omitempty"`
		}
		var decision *decisionSummary
		if chosen.Triage != nil && chosen.Triage.UnavailableReason == "" {
			decision = &decisionSummary{
				NeedsHuman: needsHuman,
				NextOption: chosen.Triage.NextOption,
				Summary:    chosen.Triage.Summary,
			}
		}
		body, err := json.Marshal(struct {
			Status        string           `json:"status"`
			StateRevision string           `json:"state_revision,omitempty"`
			Events        []item           `json:"events"`
			Decision      *decisionSummary `json:"decision,omitempty"`
		}{
			Status:        status,
			StateRevision: doc.WorldRevision,
			Events: []item{{
				Kind:    stopEventKind(chosen),
				Service: chosen.Service,
				Reason:  stopReason(chosen),
				Summary: chosen.Summary,
				Command: chosen.Command,
			}},
			Decision: decision,
		})
		if err != nil || len(body) > 6000 {
			return nil
		}
		out = StopHookFeedback{
			EventID: chosen.ID, Revision: doc.WorldRevision,
			Until: time.Now().UTC().Add(time.Minute).Format(time.RFC3339Nano),
			Body:  string(body),
		}
		ok = true
		return nil
	})
	if err != nil || !ok {
		return StopHookFeedback{}, false
	}
	return out, true
}
