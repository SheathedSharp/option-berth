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

func deferMCPAlert(note attn.LiveNote) bool {
	return deferMCPAlertAt(note, time.Now().UTC())
}

// deferMCPAlertAt applies the same bounded triage-first holdback as the
// mid-turn hook: low-relevance triage noise is hidden, an untriaged note waits
// only until its TriagePendingUntil deadline and fails open afterwards, and
// critical or human-decision notes never defer.
func deferMCPAlertAt(note attn.LiveNote, now time.Time) bool {
	if note.Severity == "critical" {
		return false
	}
	if note.Safety == "human_decision" {
		return false
	}
	if note.Triage != nil {
		if note.Triage.NeedsHuman != nil && *note.Triage.NeedsHuman >= 0.5 {
			return false
		}
		if note.Triage.AutoReconcileEligible {
			return false
		}
		if note.Triage.UnavailableReason != "" {
			return false
		}
		if note.Triage.TaskRelevant == nil || *note.Triage.TaskRelevant >= 0.35 {
			return false
		}
		return true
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

func mcpAlertDedupeKey(rev string, note attn.LiveNote) string {
	var parts []string
	parts = append(parts, rev)
	if note.Triage != nil && note.Triage.UnavailableReason == "" && note.Triage.Mode != "strict" {
		if note.Triage.NextOption != "" {
			parts = append(parts, "next:"+note.Triage.NextOption)
		}
		if note.Triage.NeedsHuman != nil && *note.Triage.NeedsHuman >= 0.5 {
			parts = append(parts, "human")
		}
		if note.Triage.AutoReconcileEligible {
			parts = append(parts, "reconcile")
		}
	}
	return strings.Join(parts, "\x00")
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

func (s *alertSession) collect(worktree string, doc attn.LiveNotesDocument) []Alert {
	if worktree == "" || len(doc.Notes) == 0 {
		return nil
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
	var summaryBytes int
	for _, note := range doc.Notes {
		if deferMCPAlert(note) {
			continue
		}
		rev := strings.TrimSpace(note.WorldRevision)
		if rev == "" {
			rev = docRev
		}
		dedupeKey := mcpAlertDedupeKey(rev, note)
		if prev, ok := bucket[note.ID]; ok && prev == dedupeKey {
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
		summaryBytes += rowBytes
		bucket[note.ID] = dedupeKey
	}
	if len(out) == 0 {
		return nil
	}
	return out
}
