package attnengine

import (
	"fmt"
	"strings"
	"time"

	"github.com/sheathedsharp/option-berth/engine/internal/attn"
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
	s := strings.TrimSpace(attn.RedactLine(raw))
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

// NoteNeedsDelivery reports whether a note still owes a mid-turn or stop delivery.
func NoteNeedsDelivery(note Note, worldRev string) bool {
	sig := NoteDeliverySignature(note)
	return (note.DeliveredSig != "" && note.DeliveredSig != sig) ||
		(note.DeliveredSig == "" && note.DeliveredRev != worldRev)
}

func deterministicInputFor(note Note, focus *WorktreeFocus) attn.DeterministicInput {
	return attn.DeterministicInput{
		Service:       note.Service,
		Kind:          string(note.Kind),
		Severity:      string(note.Severity),
		Safety:        note.Safety,
		ImpactedCount: len(note.Impacted),
		FocusRelation: noteFocusDigest(note, focus),
	}
}

// ShouldDeferMidTurnWithFocusPolicy is true when a note should not interrupt
// the active agent turn under deterministic focus and mute/always_alert rules.
func ShouldDeferMidTurnWithFocusPolicy(note Note, focus *WorktreeFocus, policy attn.DeliveryPolicy) bool {
	return attn.ShouldDeferDeterministic(deterministicInputFor(note, focus), policy)
}

// NoteEligibleForStopDelivery evaluates stop delivery eligibility with no focus.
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
	return note.Safety == runtimecore.SafetyHumanDecision
}

func stampDelivery(note *Note, worldRev, now string) {
	note.DeliveredRev = worldRev
	note.DeliveredSig = NoteDeliverySignature(*note)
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
