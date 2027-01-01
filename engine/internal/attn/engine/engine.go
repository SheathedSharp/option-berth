package attnengine

// Engine is the deterministic, always-on Runtime Service observer. It turns
// each runtimecore.World snapshot into tracked local notes per worktree with
// zero goroutines, zero keys, and zero network calls.

import (
	"fmt"
	"log/slog"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/sheathedsharp/option-berth/engine/internal/attn"
	"github.com/sheathedsharp/option-berth/engine/internal/runtimecore"
)

// Options configures the local note observer.
type Options struct {
	Home   string
	Logger *slog.Logger
	// Now is injected in tests; nil uses time.Now.
	Now func() time.Time
}

// Engine tracks one deterministic note document per worktree.
type Engine struct {
	opts      Options
	store     NoteStore
	logger    *slog.Logger
	observeMu sync.Mutex
}

// New returns a deterministic world observer.
func New(opts Options) *Engine {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}
	return &Engine{
		opts:   opts,
		store:  NoteStore{Home: opts.Home},
		logger: logger,
	}
}

// Store exposes the note store the engine writes through.
func (e *Engine) Store() NoteStore { return e.store }

// Observe derives deterministic notes for world and persists them when they
// change. A healthy worktree with no prior notes performs no disk writes.
func (e *Engine) Observe(world runtimecore.World) {
	root := filepath.Clean(strings.TrimSpace(world.Worktree.Root))
	if root == "" || root == "." || e.opts.Home == "" {
		return
	}
	e.observeMu.Lock()
	defer e.observeMu.Unlock()

	lockErr := e.store.withLock(root, func() error {
		previous, loadErr := e.store.Load(root)
		if loadErr != nil {
			e.logger.Warn("attention notes unreadable; deriving fresh", "worktree", root, "error", loadErr)
			previous = WorktreeNotes{WorktreeRoot: root}
		}
		doc, changed := DeriveNotes(world, previous, e.now())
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
	}
}

func (e *Engine) now() time.Time { return e.opts.Now().UTC() }

// noteFocusDigest reduces the worktree focus to its relationship with one note:
// empty when no focus is set, "direct" when the note's own service is focused,
// "impacted:<services>" when focused services sit downstream of the note, or
// "unrelated" when focus is active but does not overlap this note at all.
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

// ------------------------------------------------------------- derivation ---

// DeriveNotes reduces a world to tracked notes against the previous document.
// It is pure: the same world, the same previous document and the same clock
// produce the same document, and no file is read or written here.
func DeriveNotes(world runtimecore.World, previous WorktreeNotes, now time.Time) (WorktreeNotes, bool) {
	root := filepath.Clean(strings.TrimSpace(world.Worktree.Root))
	stamp := now.UTC().Format(time.RFC3339Nano)
	doc := WorktreeNotes{
		LastOccurrence: previous.LastOccurrence,
		Schema:         NotesSchema,
		WorktreeID:     WorktreeID(root),
		WorktreeRoot:   root,
		Group:          world.Worktree.Group,
		WorldRevision:  world.Revision,
		WorldHealth:    world.Health,
		UpdatedAt:      stamp,
		Focus:          preserveFocus(previous.Focus, now),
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
		if !known || before.Status == NoteResolved || before.Status == "" {
			// A recurrence can repeat the world, content and clock tick. Start
			// from fresh evidence, with a sequence that survives history trimming.
			doc.LastOccurrence++
			candidate.Occurrence = fmt.Sprintf("%s/%d", stamp, doc.LastOccurrence)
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
		note.LastSeen = stamp
		if NoteDeliverySignature(note) != NoteDeliverySignature(before) || noteSignature(note) != noteSignature(before) {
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
			merged = append(merged, resolved)
			changed = true
		}
	}

	doc.Notes = orderNotes(merged)
	return doc, changed
}

// candidateNotes collects every current root cause, mechanical drift, and loop
// signal not already covered by a root cause.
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
		note.Summary = attn.RedactLine(cause.Summary)
		note.Impacted = append([]string(nil), cause.Impacted...)
		note.FirstError = attn.RedactLine(cause.FirstError)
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
			note.FirstError = attn.RedactLine(service.FirstError)
			note.Command = drift.Command
			note.Safety = safetyFor(drift.Kind, drift.Command)
			notes = append(notes, note)
		}
	}
	for i := range world.Diagnosis.Loops {
		loop := world.Diagnosis.Loops[i]
		if rootedServices[loop.Service] {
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

// safetyFor names what kind of act the note's next command performs.
func safetyFor(kind runtimecore.DriftKind, command string) string {
	switch {
	case kind == runtimecore.DriftStateBranchBroken && (command == "oberth state wake" || command == "oberth up --wait"):
		return runtimecore.SafetyLocalRestart
	case strings.HasPrefix(command, "oberth restart"):
		return runtimecore.SafetyLocalRestart
	case kind == runtimecore.DriftPortOccupied, kind == runtimecore.DriftUnownedListener:
		return runtimecore.SafetyHumanDecision
	default:
		return runtimecore.SafetyReadOnly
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

// KindLabel is the short word a reader sees for a note's cause.
func KindLabel(note Note) string {
	if note.Kind != "" {
		return string(note.Kind)
	}
	if note.Loop != nil {
		return string(note.Loop.Kind)
	}
	return "finding"
}
