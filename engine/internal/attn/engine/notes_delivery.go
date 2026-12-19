package attnengine

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/sheathedsharp/option-berth/engine/internal/attn/model"
	"github.com/sheathedsharp/option-berth/engine/internal/runtimecore"
)

// RecordFocus merges recently touched services into the worktree focus document,
// keeping the most recently touched services first and preserving unexpired
// previously focused services up to maxFocusServices.
func (s NoteStore) RecordFocus(root string, services []string, at time.Time) error {
	if len(services) == 0 {
		return nil
	}
	incoming := dedupeServices(services, maxFocusServices)
	if len(incoming) == 0 {
		return nil
	}
	return s.withLock(root, func() error {
		doc, err := s.Load(root)
		if err != nil {
			return err
		}
		var combined []string
		combined = append(combined, incoming...)
		if existing := preserveFocus(doc.Focus, at); existing != nil {
			combined = append(combined, existing.Services...)
		}
		merged := dedupeServices(combined, maxFocusServices)
		stamp := at.UTC().Format(time.RFC3339Nano)
		if doc.Focus != nil && sameStringSlice(doc.Focus.Services, merged) {
			if prev, parseErr := time.Parse(time.RFC3339Nano, doc.Focus.UpdatedAt); parseErr == nil && at.Sub(prev) < focusTouchInterval {
				return nil
			}
		}
		doc.Focus = &WorktreeFocus{Services: merged, UpdatedAt: stamp}
		doc.UpdatedAt = stamp
		return s.Save(doc)
	})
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
		Services:  append([]string(nil), previous.Services...),
		UpdatedAt: previous.UpdatedAt,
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

// shouldDeferLowRelevance reports whether a completed triage classified a
// deferrable note as low task relevance. Human decisions, cascading critical
// faults, and focused critical faults never defer; an isolated leaf service
// outside the active focus may defer once triage judges it low relevance.
func shouldDeferLowRelevance(note Note, focus *WorktreeFocus) bool {
	if note.Safety == runtimecore.SafetyHumanDecision {
		return false
	}
	if note.Triage == nil || note.Triage.UnavailableReason != "" {
		return false
	}
	if note.Triage.NeedsHuman != nil && *note.Triage.NeedsHuman >= 0.5 {
		return false
	}
	if note.Triage.AutoReconcileEligible {
		return false
	}
	if note.Triage.TaskRelevant == nil || *note.Triage.TaskRelevant >= 0.35 {
		return false
	}
	if note.Severity == runtimecore.SeverityCritical {
		if len(note.Impacted) > 0 {
			return false
		}
		return noteFocusDigest(note, focus) == "unrelated" || note.Triage.FocusDigest == "unrelated"
	}
	return true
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

// ShouldDeferMidTurnWithFocus is true when a note may be hidden mid-turn:
// either a triage answer with low task relevance arrived, or asynchronous
// triage is still in flight and its bounded holdback deadline has not passed.
// Safety overrides and focused/cascading critical failures always win, and past
// the deadline delivery fails open so a stalled triage can never starve a fact.
func ShouldDeferMidTurnWithFocus(note Note, focus *WorktreeFocus, now time.Time) bool {
	if note.Safety == runtimecore.SafetyHumanDecision {
		return false
	}
	if note.Triage != nil {
		return shouldDeferLowRelevance(note, focus)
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

// NoteEligibleForStopDeliveryWithFocus is the single decision for whether an
// undelivered note should block a Stop hook. Low-relevance noise already
// classified by triage is deferred, while an untriaged high-severity or
// critical finding in its mid-turn pending window is never dropped at Stop.
func NoteEligibleForStopDeliveryWithFocus(note Note, focus *WorktreeFocus) bool {
	if shouldDeferLowRelevance(note, focus) {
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
