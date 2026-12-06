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
		if prev, ok := bucket[note.ID]; ok && prev == rev {
			continue
		}
		sum := truncateUTF8(strings.TrimSpace(note.Summary), maxSingleAlertBytes)
		if sum == "" {
			continue
		}
		firstErr := truncateUTF8(strings.TrimSpace(note.FirstError), maxSingleErrBytes)
		if len(out) >= maxAlertsPerCall {
			break
		}
		if summaryBytes+len(sum)+len(firstErr) > maxAlertSummaryBytes {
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
		})
		summaryBytes += len(sum) + len(firstErr)
		bucket[note.ID] = rev
	}
	if len(out) == 0 {
		return nil
	}
	return out
}