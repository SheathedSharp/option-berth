package mcp

import (
	"strings"
	"sync"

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
	// Retain only the most recent occurrence for each worktree and note.
	delivered map[string]map[string]alertDelivery
}

type alertDelivery struct {
	occurrence string
	content    string
}

func newAlertSession() *alertSession {
	return &alertSession{delivered: map[string]map[string]alertDelivery{}}
}

// Alert is a compact live-note piggyback row.
type Alert struct {
	ID         string   `json:"id"`
	Severity   string   `json:"severity"`
	Summary    string   `json:"summary"`
	Service    string   `json:"service,omitempty"`
	FirstError string   `json:"first_error,omitempty"`
	Safety     string   `json:"safety,omitempty"`
	Revision   string   `json:"revision,omitempty"`
	Command    string   `json:"command,omitempty"`
	NeedsHuman bool     `json:"needs_human,omitempty"`
	Impacted   []string `json:"impacted,omitempty"`
}

// alertDeliveryMarker is an optional backend capability that persists MCP alert
// delivery cursors to the shared notes store so hooks and MCP never duplicate
// the same finding.
type alertDeliveryMarker interface {
	MarkAlertsDelivered(worktreeRoot string, marks []attn.DeliveredNoteMark)
}

func deferMCPAlertWithFocusPolicy(note attn.LiveNote, focus *attn.LiveWorktreeFocus, policy attn.DeliveryPolicy) bool {
	return attn.ShouldDeferDeterministic(attn.DeterministicInput{
		Service:       note.Service,
		Kind:          note.Kind,
		Severity:      note.Severity,
		Safety:        note.Safety,
		ImpactedCount: len(note.Impacted),
		FocusRelation: attn.LiveNoteFocusRelation(note, focus),
	}, policy)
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
		bucket = map[string]alertDelivery{}
		s.delivered[worktree] = bucket
	}
	docRev := strings.TrimSpace(doc.WorldRevision)
	var out []Alert
	var marks []attn.DeliveredNoteMark
	var summaryBytes int
	for _, note := range doc.Notes {
		if deferMCPAlertWithFocusPolicy(note, doc.Focus, policy) {
			continue
		}
		rev := strings.TrimSpace(note.WorldRevision)
		if rev == "" {
			rev = docRev
		}
		contentSig := attn.LiveNoteContentSignature(note)
		delivery := alertDelivery{occurrence: note.Occurrence, content: contentSig}
		if prev, ok := bucket[note.ID]; ok && prev == delivery {
			continue
		}
		if note.DeliveredSig != "" && note.DeliveredSig == contentSig {
			bucket[note.ID] = delivery
			continue
		}
		sum := truncateUTF8(strings.TrimSpace(note.Summary), maxSingleAlertBytes)
		if sum == "" {
			continue
		}
		firstErr := truncateUTF8(strings.TrimSpace(note.FirstError), maxSingleErrBytes)
		cmd := truncateUTF8(strings.TrimSpace(note.Command), 120)
		if len(out) >= maxAlertsPerCall {
			break
		}
		rowBytes := len(sum) + len(firstErr) + len(cmd)
		if summaryBytes+rowBytes > maxAlertSummaryBytes {
			break
		}
		out = append(out, Alert{
			ID:         note.ID,
			Severity:   note.Severity,
			Summary:    sum,
			Service:    note.Service,
			FirstError: firstErr,
			Safety:     note.Safety,
			Revision:   rev,
			Command:    cmd,
			NeedsHuman: note.Safety == "human_decision",
			Impacted:   append([]string(nil), note.Impacted...),
		})
		marks = append(marks, attn.DeliveredNoteMark{
			Occurrence:    note.Occurrence,
			ID:            note.ID,
			WorldRevision: rev,
			ContentSig:    contentSig,
		})
		summaryBytes += rowBytes
		bucket[note.ID] = delivery
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, marks
}
