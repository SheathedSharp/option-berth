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

// NoteTriageDeliverySignature fingerprints actionable triage for delivery dedupe.
func NoteTriageDeliverySignature(note Note) string {
	if note.Triage == nil || note.Triage.UnavailableReason != "" ||
		note.Triage.Mode == string(model.ModeStrict) {
		return ""
	}
	var parts []string
	if note.Triage.NeedsHuman != nil && *note.Triage.NeedsHuman >= 0.5 {
		parts = append(parts, "human")
	}
	if note.Triage.AutoReconcileEligible {
		parts = append(parts, "reconcile")
	}
	if note.Triage.NextOption != "" {
		parts = append(parts, "next:"+note.Triage.NextOption)
	}
	if note.Triage.Summary != "" {
		parts = append(parts, "sum:"+note.Triage.Summary)
	}
	if len(parts) == 0 {
		return ""
	}
	sort.Strings(parts)
	return strings.Join(parts, "\x00")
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

// ShouldDeferMidTurn is true when a low-relevance triaged note may be hidden mid-turn.
func ShouldDeferMidTurn(note Note) bool {
	if note.Triage == nil || note.Triage.UnavailableReason != "" {
		return false
	}
	if note.Triage.TaskRelevant == nil || *note.Triage.TaskRelevant >= 0.35 {
		return false
	}
	if note.Severity == runtimecore.SeverityCritical {
		return false
	}
	if note.Safety == runtimecore.SafetyHumanDecision {
		return false
	}
	if note.Triage.NeedsHuman != nil && *note.Triage.NeedsHuman >= 0.5 {
		return false
	}
	if note.Triage.AutoReconcileEligible {
		return false
	}
	return true
}

// NoteEligibleForStopDelivery is the single decision for whether an undelivered
// note should block a Stop hook. Low-relevance non-critical noise is deferred.
func NoteEligibleForStopDelivery(note Note) bool {
	if ShouldDeferMidTurn(note) {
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
