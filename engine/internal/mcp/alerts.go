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
	// worktree -> noteID -> delivered revision
	delivered map[string]map[string]string
}

func newAlertSession() *alertSession {
	return &alertSession{delivered: map[string]map[string]string{}}
}

// Alert is a compact live-note piggyback row.
type Alert struct {
	ID         string `json:"id"`
	Severity   string `json:"severity"`
	Summary    string `json:"summary"`
	Service    string `json:"service,omitempty"`
	FirstError string `json:"first_error,omitempty"`
	Safety     string `json:"safety,omitempty"`
	Revision   string `json:"revision,omitempty"`
	Command    string `json:"command,omitempty"`
	Assessment string `json:"assessment,omitempty"`
	NeedsHuman bool   `json:"needs_human,omitempty"`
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
		rev := strings.TrimSpace(note.WorldRevision)
		if rev == "" {
			rev = docRev
		}
		dedupeKey := rev
		if note.Triage != nil && strings.TrimSpace(note.Triage.Summary) != "" {
			dedupeKey = rev + "\x00" + strings.TrimSpace(note.Triage.Summary)
		}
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
		needsHuman := false
		if note.Triage != nil {
			assessment = truncateUTF8(strings.TrimSpace(note.Triage.Summary), 160)
			if note.Triage.NeedsHuman != nil && *note.Triage.NeedsHuman >= 0.5 {
				needsHuman = true
			}
		}
		if len(out) >= maxAlertsPerCall {
			break
		}
		rowBytes := len(sum) + len(firstErr) + len(cmd) + len(assessment)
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
			Assessment: assessment,
			NeedsHuman: needsHuman,
		})
		summaryBytes += rowBytes
		bucket[note.ID] = dedupeKey
	}
	if len(out) == 0 {
		return nil
	}
	return out
}