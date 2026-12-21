package mcp

import (
	"strings"
	"sync"
	"time"

	"github.com/sheathedsharp/option-berth/engine/internal/attn"
)

const (
	maxAlertsPerCall     = 5
	maxAlertSummaryBytes = 1024
	maxSingleAlertBytes  = 240
	maxSingleErrBytes    = 180
)

// alertSession deduplicates piggybacked live notes per MCP session.
type alertSession struct {
	mu sync.Mutex
	// worktree -> noteID -> delivered revision
	delivered map[string]map[string]string
}

func newAlertSession() *alertSession {
	return &alertSession{delivered: map[string]map[string]string{}}
}

// Alert is a compact live-note piggyback row.
type Alert struct {
	ID                    string   `json:"id"`
	Severity              string   `json:"severity"`
	Summary               string   `json:"summary"`
	Service               string   `json:"service,omitempty"`
	FirstError            string   `json:"first_error,omitempty"`
	Safety                string   `json:"safety,omitempty"`
	Revision              string   `json:"revision,omitempty"`
	Command               string   `json:"command,omitempty"`
	Assessment            string   `json:"assessment,omitempty"`
	NeedsHuman            bool     `json:"needs_human,omitempty"`
	Impacted              []string `json:"impacted,omitempty"`
	NextOption            string   `json:"next_option,omitempty"`
	AutoReconcileEligible bool     `json:"auto_reconcile_eligible,omitempty"`
	Urgency               *float64 `json:"urgency,omitempty"`
	TaskRelevant          *float64 `json:"task_relevant,omitempty"`
}

// alertDeliveryMarker is an optional backend capability that persists MCP alert
// delivery cursors to the shared notes store so hooks and MCP never duplicate
// the same finding.
type alertDeliveryMarker interface {
	MarkAlertsDelivered(worktreeRoot string, marks []attn.DeliveredNoteMark)
}

func deferMCPAlert(note attn.LiveNote, focus *attn.LiveWorktreeFocus) bool {
	return deferMCPAlertWithFocusPolicyAt(note, focus, time.Now().UTC(), attn.DefaultDeliveryPolicy())
}

func deferMCPAlertAt(note attn.LiveNote, now time.Time) bool {
	return deferMCPAlertWithFocusPolicyAt(note, nil, now, attn.DefaultDeliveryPolicy())
}

func deferMCPAlertWithFocusAt(note attn.LiveNote, focus *attn.LiveWorktreeFocus, now time.Time) bool {
	return deferMCPAlertWithFocusPolicyAt(note, focus, now, attn.DefaultDeliveryPolicy())
}

// deferMCPAlertWithFocusPolicyAt delegates to the same shared deterministic
// delivery policy as agent hooks (zero-LLM focus filtering + DIY mute /
// always_alert rules + bounded triage pending holdback).
func deferMCPAlertWithFocusPolicyAt(note attn.LiveNote, focus *attn.LiveWorktreeFocus, now time.Time, policy attn.DeliveryPolicy) bool {
	in := attn.DeterministicInput{
		Service:       note.Service,
		Kind:          note.Kind,
		Severity:      note.Severity,
		Safety:        note.Safety,
		ImpactedCount: len(note.Impacted),
		FocusRelation: attn.LiveNoteFocusRelation(note, focus),
	}
	if note.Triage != nil && note.Triage.UnavailableReason == "" {
		in.TriageAvailable = true
		in.TriageTaskRelevant = note.Triage.TaskRelevant
		in.TriageNeedsHuman = note.Triage.NeedsHuman
		in.TriageAutoReconcile = note.Triage.AutoReconcileEligible
		in.TriageFocusDigest = note.Triage.FocusDigest
	}
	if attn.ShouldDeferDeterministic(in, policy) {
		return true
	}
	if note.Safety == "human_decision" || note.Triage != nil {
		return false
	}
	if note.Severity == "critical" {
		if len(note.Impacted) > 0 || attn.LiveNoteFocusRelation(note, focus) != "unrelated" {
			return false
		}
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

func mcpAlertDedupeKey(note attn.LiveNote) (contentSig, triageSig, key string) {
	contentSig = attn.LiveNoteContentSignature(note)
	triageSig = attn.LiveNoteTriageEscalationSignature(note)
	if triageSig == "" {
		return contentSig, "", contentSig
	}
	return contentSig, triageSig, contentSig + "\x01" + triageSig
}

func noteAlreadyDeliveredOnDisk(note attn.LiveNote, contentSig, triageSig string) bool {
	if note.DeliveredSig == "" || note.DeliveredSig != contentSig {
		return false
	}
	return triageSig == "" || note.DeliveredTriageSig == triageSig
}

func truncateUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	b := []byte(s)
	n := maxBytes
	for n > 0 && (b[n]&0xC0) == 0x80 {
		n--
	}
	return string(b[:n])
}

func (s *alertSession) collect(worktree string, doc attn.LiveNotesDocument) ([]Alert, []attn.DeliveredNoteMark) {
	return s.collectWithPolicy(worktree, doc, attn.DefaultDeliveryPolicy())
}

func (s *alertSession) collectWithPolicy(worktree string, doc attn.LiveNotesDocument, policy attn.DeliveryPolicy) ([]Alert, []attn.DeliveredNoteMark) {
	if worktree == "" || len(doc.Notes) == 0 {
		return nil, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	bucket := s.delivered[worktree]
	if bucket == nil {
		bucket = map[string]string{}
		s.delivered[worktree] = bucket
	}
	docRev := strings.TrimSpace(doc.WorldRevision)
	var out []Alert
	var marks []attn.DeliveredNoteMark
	var summaryBytes int
	now := time.Now().UTC()
	for _, note := range doc.Notes {
		if deferMCPAlertWithFocusPolicyAt(note, doc.Focus, now, policy) {
			continue
		}
		rev := strings.TrimSpace(note.WorldRevision)
		if rev == "" {
			rev = docRev
		}
		contentSig, triageSig, dedupeKey := mcpAlertDedupeKey(note)
		if prev, ok := bucket[note.ID]; ok && prev == dedupeKey {
			continue
		}
		if noteAlreadyDeliveredOnDisk(note, contentSig, triageSig) {
			bucket[note.ID] = dedupeKey
			continue
		}
		sum := truncateUTF8(strings.TrimSpace(note.Summary), maxSingleAlertBytes)
		if sum == "" {
			continue
		}
		firstErr := truncateUTF8(strings.TrimSpace(note.FirstError), maxSingleErrBytes)
		cmd := truncateUTF8(strings.TrimSpace(note.Command), 120)
		assessment := ""
		needsHuman := note.Safety == "human_decision"
		var nextOption string
		reconcile := false
		var urgency, taskRelevant *float64
		if note.Triage != nil && note.Triage.UnavailableReason == "" {
			if note.Triage.NeedsHuman != nil && *note.Triage.NeedsHuman >= 0.5 {
				needsHuman = true
			}
			urgency = note.Triage.Urgency
			taskRelevant = note.Triage.TaskRelevant
			if note.Triage.Mode != "strict" {
				assessment = truncateUTF8(strings.TrimSpace(note.Triage.Summary), 160)
				nextOption = strings.TrimSpace(note.Triage.NextOption)
				reconcile = note.Triage.AutoReconcileEligible
			}
		}
		if len(out) >= maxAlertsPerCall {
			break
		}
		rowBytes := len(sum) + len(firstErr) + len(cmd) + len(assessment) + len(nextOption)
		if summaryBytes+rowBytes > maxAlertSummaryBytes {
			break
		}
		out = append(out, Alert{
			ID:                    note.ID,
			Severity:              note.Severity,
			Summary:               sum,
			Service:               note.Service,
			FirstError:            firstErr,
			Safety:                note.Safety,
			Revision:              rev,
			Command:               cmd,
			Assessment:            assessment,
			NeedsHuman:            needsHuman,
			Impacted:              append([]string(nil), note.Impacted...),
			NextOption:            nextOption,
			AutoReconcileEligible: reconcile,
			Urgency:               urgency,
			TaskRelevant:          taskRelevant,
		})
		marks = append(marks, attn.DeliveredNoteMark{
			ID:            note.ID,
			WorldRevision: rev,
			ContentSig:    contentSig,
			TriageSig:     triageSig,
		})
		summaryBytes += rowBytes
		bucket[note.ID] = dedupeKey
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, marks
}
