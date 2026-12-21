package attnengine

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/sheathedsharp/option-berth/engine/internal/attn"
	"github.com/sheathedsharp/option-berth/engine/internal/attn/model"
	"github.com/sheathedsharp/option-berth/engine/internal/runtimecore"
)

// RecordFocus merges recently touched services into the worktree focus document,
// keeping the most recently touched services first and preserving unexpired
// previously focused services up to maxFocusServices.
func (s NoteStore) RecordFocus(root string, services []string, at time.Time) error {
	return s.RecordFocusSignal(root, FocusSignal{Services: services}, at)
}

const (
	maxFocusFiles    = 12
	maxFocusTaskHint = 200
)

// RecordFocusSignal merges services, repo-relative touched files, and optional
// redacted task hints into the worktree focus document without ever storing
// absolute host paths or secrets.
func (s NoteStore) RecordFocusSignal(root string, sig FocusSignal, at time.Time) error {
	incomingSvcs := dedupeServices(sig.Services, maxFocusServices)
	incomingFiles := normalizeRelativeFocusFiles(root, sig.Files, maxFocusFiles)
	incomingHint := sanitizeFocusTaskHint(sig.TaskHint)
	if len(incomingSvcs) == 0 && len(incomingFiles) == 0 && incomingHint == "" {
		return nil
	}
	return s.withLock(root, func() error {
		doc, err := s.Load(root)
		if err != nil {
			return err
		}
		existing := preserveFocus(doc.Focus, at)

		var combinedSvcs []string
		combinedSvcs = append(combinedSvcs, incomingSvcs...)
		if existing != nil {
			combinedSvcs = append(combinedSvcs, existing.Services...)
		}
		mergedSvcs := dedupeServices(combinedSvcs, maxFocusServices)

		var combinedFiles []string
		combinedFiles = append(combinedFiles, incomingFiles...)
		if existing != nil {
			combinedFiles = append(combinedFiles, existing.TouchedFiles...)
		}
		mergedFiles := dedupeServices(combinedFiles, maxFocusFiles)

		mergedHint := incomingHint
		if mergedHint == "" && existing != nil {
			mergedHint = existing.TaskHint
		}

		stamp := at.UTC().Format(time.RFC3339Nano)
		if doc.Focus != nil &&
			sameStringSlice(doc.Focus.Services, mergedSvcs) &&
			sameStringSlice(doc.Focus.TouchedFiles, mergedFiles) &&
			doc.Focus.TaskHint == mergedHint {
			if prev, parseErr := time.Parse(time.RFC3339Nano, doc.Focus.UpdatedAt); parseErr == nil && at.Sub(prev) < focusTouchInterval {
				return nil
			}
		}
		doc.Focus = &WorktreeFocus{
			Services:     mergedSvcs,
			TouchedFiles: mergedFiles,
			TaskHint:     mergedHint,
			UpdatedAt:    stamp,
		}
		doc.UpdatedAt = stamp
		return s.Save(doc)
	})
}

func normalizeRelativeFocusFiles(root string, files []string, limit int) []string {
	if len(files) == 0 {
		return nil
	}
	cleanRoot := ""
	if strings.TrimSpace(root) != "" {
		cleanRoot = strings.TrimRight(strings.ReplaceAll(strings.TrimSpace(root), "\\", "/"), "/")
	}
	var out []string
	seen := make(map[string]bool, len(files))
	for _, raw := range files {
		p := strings.TrimSpace(strings.ReplaceAll(raw, "\\", "/"))
		if p == "" {
			continue
		}
		if cleanRoot != "" && strings.HasPrefix(p, cleanRoot+"/") {
			p = strings.TrimPrefix(p, cleanRoot+"/")
		}
		if strings.HasPrefix(p, "/") || strings.HasPrefix(p, "~") || strings.Contains(p, ":") || strings.HasPrefix(p, "..") {
			continue
		}
		p = strings.TrimPrefix(p, "./")
		if p == "" || p == "." || seen[p] {
			continue
		}
		seen[p] = true
		out = append(out, p)
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out
}

func sanitizeFocusTaskHint(raw string) string {
	s := strings.TrimSpace(model.RedactLine(raw))
	if s == "" {
		return ""
	}
	s = strings.Join(strings.Fields(s), " ")
	runes := []rune(s)
	if len(runes) > maxFocusTaskHint {
		s = string(runes[:maxFocusTaskHint])
	}
	return s
}

func dedupeServices(services []string, limit int) []string {
	seen := make(map[string]bool, len(services))
	out := make([]string, 0, len(services))
	for _, name := range services {
		name = strings.TrimSpace(name)
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		out = append(out, name)
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out
}

func sameStringSlice(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func preserveFocus(previous *WorktreeFocus, now time.Time) *WorktreeFocus {
	if previous == nil || strings.TrimSpace(previous.UpdatedAt) == "" {
		return nil
	}
	at, err := time.Parse(time.RFC3339Nano, previous.UpdatedAt)
	if err != nil || now.Sub(at) > FocusTTL {
		return nil
	}
	return &WorktreeFocus{
		Services:     append([]string(nil), previous.Services...),
		TouchedFiles: append([]string(nil), previous.TouchedFiles...),
		TaskHint:     previous.TaskHint,
		UpdatedAt:    previous.UpdatedAt,
	}
}

// NoteTriageDeliverySignature fingerprints actionable triage escalations for
// delivery dedupe. Prose in Summary and redundant confirmations (such as
// `inspect_logs` on a read-only note that already recommends `oberth logs`, or
// `ask_user_for_context` on a `human_decision` note) are excluded so triage
// does not interrupt the agent twice with the exact same finding.
func NoteTriageDeliverySignature(note Note) string {
	if note.Triage == nil || note.Triage.UnavailableReason != "" ||
		note.Triage.Mode == string(model.ModeStrict) {
		return ""
	}
	var parts []string
	if note.Triage.NeedsHuman != nil && *note.Triage.NeedsHuman >= 0.5 &&
		note.Safety != runtimecore.SafetyHumanDecision {
		parts = append(parts, "human")
	}
	if note.Triage.AutoReconcileEligible {
		parts = append(parts, "reconcile")
	}
	if opt := strings.TrimSpace(note.Triage.NextOption); opt != "" &&
		triageOptionEscalates(note, opt) {
		parts = append(parts, "next:"+opt)
	}
	if len(parts) == 0 {
		return ""
	}
	sort.Strings(parts)
	return strings.Join(parts, "\x00")
}

func triageOptionEscalates(note Note, nextOption string) bool {
	switch nextOption {
	case "continue_without_action":
		return false
	case "inspect_logs":
		return !(note.Safety == runtimecore.SafetyReadOnly && strings.HasPrefix(strings.TrimSpace(note.Command), "oberth logs"))
	case "ask_user_for_context":
		return note.Safety != runtimecore.SafetyHumanDecision
	default:
		return true
	}
}

// NoteNeedsDelivery reports whether a note still owes a mid-turn or stop delivery.
func NoteNeedsDelivery(note Note, worldRev string) bool {
	sig := NoteDeliverySignature(note)
	factUndelivered := (note.DeliveredSig != "" && note.DeliveredSig != sig) ||
		(note.DeliveredSig == "" && note.DeliveredRev != worldRev)
	if factUndelivered {
		return true
	}
	triageSig := NoteTriageDeliverySignature(note)
	return triageSig != "" && note.DeliveredTriageSig != triageSig
}

func deterministicInputFor(note Note, focus *WorktreeFocus) attn.DeterministicInput {
	in := attn.DeterministicInput{
		Service:       note.Service,
		Kind:          string(note.Kind),
		Severity:      string(note.Severity),
		Safety:        note.Safety,
		ImpactedCount: len(note.Impacted),
		FocusRelation: noteFocusDigest(note, focus),
	}
	if note.Triage != nil && note.Triage.UnavailableReason == "" {
		in.TriageAvailable = true
		in.TriageTaskRelevant = note.Triage.TaskRelevant
		in.TriageNeedsHuman = note.Triage.NeedsHuman
		in.TriageAutoReconcile = note.Triage.AutoReconcileEligible
		in.TriageFocusDigest = note.Triage.FocusDigest
	}
	return in
}

// ShouldDeferMidTurn is ShouldDeferMidTurnAt evaluated against the current
// clock with no active worktree focus.
func ShouldDeferMidTurn(note Note) bool {
	return ShouldDeferMidTurnAt(note, time.Now().UTC())
}

// ShouldDeferMidTurnAt evaluates mid-turn deferral with no active focus.
func ShouldDeferMidTurnAt(note Note, now time.Time) bool {
	return ShouldDeferMidTurnWithFocus(note, nil, now)
}

// ShouldDeferMidTurnWithFocus evaluates mid-turn deferral under the default
// deterministic focus policy.
func ShouldDeferMidTurnWithFocus(note Note, focus *WorktreeFocus, now time.Time) bool {
	return ShouldDeferMidTurnWithFocusPolicy(note, focus, now, attn.DefaultDeliveryPolicy())
}

// ShouldDeferMidTurnWithFocusPolicy is true when a note should not interrupt
// the active agent turn:
//   - Deterministic focus filter & DIY mute/always_alert rules (zero LLM)
//   - Optional low-relevance triage verdict
//   - Bounded holdback while asynchronous triage is in flight (fails open)
//
// Safety overrides (`human_decision`), cascading faults, and `always_alert`
// services never defer.
func ShouldDeferMidTurnWithFocusPolicy(note Note, focus *WorktreeFocus, now time.Time, policy attn.DeliveryPolicy) bool {
	if attn.ShouldDeferDeterministic(deterministicInputFor(note, focus), policy) {
		return true
	}
	if note.Safety == runtimecore.SafetyHumanDecision || note.Triage != nil {
		return false
	}
	if noteMustDeliverImmediately(note, focus) {
		return false
	}
	if strings.TrimSpace(note.TriagePendingUntil) == "" {
		return false
	}
	deadline, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(note.TriagePendingUntil))
	if err != nil {
		return false
	}
	return now.Before(deadline)
}

// NoteEligibleForStopDelivery evaluates stop delivery eligibility with no
// external focus (still honoring a note's own persisted FocusDigest).
func NoteEligibleForStopDelivery(note Note) bool {
	return NoteEligibleForStopDeliveryWithFocus(note, nil)
}

// NoteEligibleForStopDeliveryWithFocus evaluates Stop-hook eligibility under
// the default deterministic focus policy.
func NoteEligibleForStopDeliveryWithFocus(note Note, focus *WorktreeFocus) bool {
	return NoteEligibleForStopDeliveryWithFocusPolicy(note, focus, attn.DefaultDeliveryPolicy())
}

// NoteEligibleForStopDeliveryWithFocusPolicy is the single decision for
// whether an undelivered note should block a Stop hook.
func NoteEligibleForStopDeliveryWithFocusPolicy(note Note, focus *WorktreeFocus, policy attn.DeliveryPolicy) bool {
	if attn.ShouldDeferDeterministic(deterministicInputFor(note, focus), policy) {
		return false
	}
	switch note.Severity {
	case runtimecore.SeverityCritical, runtimecore.SeverityHigh:
		return true
	}
	if note.Safety == runtimecore.SafetyHumanDecision {
		return true
	}
	if note.Triage != nil && note.Triage.NeedsHuman != nil && *note.Triage.NeedsHuman >= 0.5 {
		return true
	}
	if note.Triage != nil && note.Triage.AutoReconcileEligible {
		return true
	}
	return false
}

func stampDelivery(note *Note, worldRev, now string) {
	note.DeliveredRev = worldRev
	note.DeliveredSig = NoteDeliverySignature(*note)
	note.DeliveredTriageSig = NoteTriageDeliverySignature(*note)
	note.DeliveredAt = now
}

func impactedBrief(note Note) string {
	if len(note.Impacted) == 0 {
		return ""
	}
	n := len(note.Impacted)
	if n > 3 {
		return fmt.Sprintf(" (impacts %s +%d)", strings.Join(note.Impacted[:3], ", "), n-3)
	}
	return fmt.Sprintf(" (impacts %s)", strings.Join(note.Impacted, ", "))
}
