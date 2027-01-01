// Package attnengine is Attention's built-in deterministic runtime observer:
// a tracked local note per causal finding in a worktree's Runtime World, with
// zero keys, zero network calls, and shared delivery cursors across hooks and
// MCP.
//
// Nothing here starts, stops or restarts a service.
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
	"github.com/sheathedsharp/option-berth/engine/internal/runtimecore"
	"github.com/sheathedsharp/option-berth/engine/internal/runtimesvc"
)

const (
	// NotesSchema is the version tag of one worktree's note document.
	NotesSchema = "oberth.attn.notes/v1"
	// MaxResolvedNotes is how much resolved history one worktree keeps.
	MaxResolvedNotes = 10
	// maxNotesFile bounds a read. A document larger than this is not one this
	// build wrote.
	maxNotesFile = 1 << 20
	// maxBriefRunes bounds the mid-turn text a native hook may inject.
	maxBriefRunes = 500
)

// NoteStatus is where a tracked note is in its life. open is undelivered live
// work, delivered records that an agent turn already saw it, resolved records
// that the world stopped producing it, and suppressed silences a finding.
type NoteStatus string

const (
	NoteOpen       NoteStatus = "open"
	NoteDelivered  NoteStatus = "delivered"
	NoteResolved   NoteStatus = "resolved"
	NoteSuppressed NoteStatus = "suppressed"
)

// Note is one tracked causal finding about a worktree.
// FirstError is redacted by attn.RedactLine before it is persisted.
type Note struct {
	ID            string                  `json:"id"`
	Occurrence    string                  `json:"occurrence,omitempty"`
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
	DeliveredRev string `json:"delivered_rev,omitempty"`
	// DeliveredSig fingerprints the substantive finding content last injected
	// so an unrelated world revision never re-delivers the same note.
	DeliveredSig string `json:"delivered_sig,omitempty"`
}

// WorktreeFocus records what the agent is currently working on in this
// worktree: recently touched services, repo-relative touched files, and an
// optional redacted task hint. All fields stay local and bounded.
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
	LastOccurrence uint64                  `json:"last_occurrence,omitempty"`
	Schema         string                  `json:"schema"`
	WorktreeID     string                  `json:"worktree_id"`
	WorktreeRoot   string                  `json:"worktree_root,omitempty"`
	Group          string                  `json:"group,omitempty"`
	WorldRevision  string                  `json:"world_revision,omitempty"`
	WorldHealth    runtimecore.WorldHealth `json:"world_health,omitempty"`
	UpdatedAt      string                  `json:"updated_at,omitempty"`
	Focus          *WorktreeFocus          `json:"focus,omitempty"`
	Notes          []Note                  `json:"notes,omitempty"`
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
func WorktreeID(root string) string { return attn.WorktreeID(root) }

// NotesDir is where every worktree's note document lives.
func NotesDir(home string) string {
	return filepath.Join(home, attn.AttentionDir, "notes")
}

// NotesPath is one worktree's note document.
func NotesPath(home, root string) string {
	return filepath.Join(NotesDir(home), WorktreeID(root)+".json")
}

// NoteStore persists note documents under one BERTH_HOME.
type NoteStore struct {
	Home string
}

// Load reads one worktree's document. A missing document is an empty one, not
// an error: "no notes yet" is the normal state of a healthy worktree.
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

// Save publishes one document atomically at 0600.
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
// MCP never deliver the same unchanged alert twice.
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
			if note.Occurrence != mark.Occurrence || NoteDeliverySignature(*note) != mark.ContentSig {
				continue
			}
			if note.DeliveredSig == mark.ContentSig {
				continue
			}
			rev := mark.WorldRevision
			if rev == "" {
				rev = doc.WorldRevision
			}
			note.DeliveredRev = rev
			note.DeliveredSig = mark.ContentSig
			note.DeliveredAt = stamp
			if note.Status == NoteOpen {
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
// agent turn.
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
			if note.Status == NoteOpen {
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

// withLock runs fn while holding the per-worktree note lock.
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

// ActiveNotes returns the live notes of a document, ordered by severity, then
// service, then id.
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
// atomic write, no subprocess and no network.
func (s NoteStore) TakeMidTurnBrief(root string) (MidTurnBrief, bool) {
	return s.TakeMidTurnBriefFor(root, nil)
}

// TakeMidTurnBriefFor narrows the brief to services the caller's task scope
// includes under the default deterministic delivery policy.
func (s NoteStore) TakeMidTurnBriefFor(root string, services []string) (MidTurnBrief, bool) {
	return s.TakeMidTurnBriefWithPolicy(root, services, attn.DefaultDeliveryPolicy())
}

// TakeMidTurnBriefWithPolicy narrows the brief to services the caller's task
// scope includes and applies policy (focus filtering + mute/always_alert).
func (s NoteStore) TakeMidTurnBriefWithPolicy(root string, services []string, policy attn.DeliveryPolicy) (MidTurnBrief, bool) {
	return s.takeBrief(root, services, policy, false)
}

// TakeStopBriefWithPolicy selects and marks only urgent in-scope findings in
// one transaction. A concurrent hook cannot consume the note between steps.
func (s NoteStore) TakeStopBriefWithPolicy(root string, services []string, policy attn.DeliveryPolicy) (MidTurnBrief, bool) {
	return s.takeBrief(root, services, policy, true)
}

func (s NoteStore) takeBrief(root string, services []string, policy attn.DeliveryPolicy, stop bool) (MidTurnBrief, bool) {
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
		for _, note := range ActiveNotes(doc) {
			if !NoteNeedsDelivery(note, doc.WorldRevision) {
				continue
			}
			if stop {
				if !NoteEligibleForStopDeliveryWithFocusPolicy(note, doc.Focus, policy) {
					continue
				}
			} else if ShouldDeferMidTurnWithFocusPolicy(note, doc.Focus, policy) {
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
		text, shown := briefText(doc, fresh)
		deliveredIDs := make(map[string]bool, shown)
		for _, note := range fresh[:shown] {
			deliveredIDs[note.ID] = true
		}
		now := time.Now().UTC().Format(time.RFC3339Nano)
		for i := range doc.Notes {
			note := &doc.Notes[i]
			if !deliveredIDs[note.ID] || !note.live() {
				continue
			}
			stampDelivery(note, doc.WorldRevision, now)
			if note.Status == NoteOpen {
				note.Status = NoteDelivered
			}
		}
		doc.UpdatedAt = now
		if err := s.Save(doc); err != nil {
			return err
		}
		brief = MidTurnBrief{Revision: doc.WorldRevision, Text: text}
		ok = true
		return nil
	})
	if err != nil || !ok {
		return MidTurnBrief{}, false
	}
	return brief, true
}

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

// briefText renders a bounded, fact-only sentence for a native hook.
func briefText(doc WorktreeNotes, notes []Note) (string, int) {
	shown := 0
	const suffix = " Facts only; no service was changed."
	health := string(doc.WorldHealth)
	if health == "" {
		health = "unknown"
	}
	header := fmt.Sprintf("Oberth attention: %d open (health %s).", len(notes), health)

	overflowCue := func(remaining int) string {
		return fmt.Sprintf(" And %d more: `oberth status`.", remaining)
	}

	renderNote := func(note Note, errLimit int) string {
		var part strings.Builder
		part.WriteString(" ")
		if note.Service != "" {
			part.WriteString(note.Service)
			part.WriteString(" ")
		}
		part.WriteString(note.Summary)
		part.WriteString(impactedBrief(note))
		if note.Safety == runtimecore.SafetyHumanDecision {
			part.WriteString(" [HUMAN_DECISION]")
		}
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
		chunk := renderNote(notes[i], errLimit)
		if used+briefRuneLen(chunk)+reserve > maxBriefRunes {
			if i == 0 {
				allowed := maxBriefRunes - used - reserve
				for _, limit := range []int{preferBriefFirstError, 100, minBriefFirstError, 0} {
					candidate := renderNote(notes[0], limit)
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
		shown++
		used += briefRuneLen(chunk)
		if i == 2 && len(notes) > 3 {
			body.WriteString(overflowCue(len(notes) - 3))
			break
		}
	}
	body.WriteString(suffix)
	out := body.String()
	if briefRuneLen(out) > maxBriefRunes {
		return truncateBriefRunes(out, maxBriefRunes), shown
	}
	return out, shown
}

func (n Note) live() bool {
	switch n.Status {
	case NoteOpen, NoteDelivered:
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

// NoteDeliverySignature is the substantive content of a finding used to
// deduplicate mid-turn delivery and MCP piggybacks. It ignores revision,
// timestamps, and status.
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
