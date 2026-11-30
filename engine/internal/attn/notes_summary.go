package attn

// `oberth status` is the entry point an agent runs before it knows whether
// Attention is relevant at all, so it needs one line that says whether the
// worktree has open notes. Reading that line must not pull the note store, the
// Runtime World or the model client into the control path, so this file reads
// the same owner-only document the Runtime Service writes and reduces it to
// counts.
//
// It is stdlib only on purpose: status and the runtime pipeline already depend
// on package attn, and `engine/internal/cmd/attention_boundary_test.go` pins
// that they never reach the optional model client through it.

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
)

// maxNotesSummaryBytes bounds the document this reader will parse. A larger
// file is not one this build wrote, and a status read must stay cheap.
const maxNotesSummaryBytes = 1 << 20

// WorktreeID is the stable, non-reversible identity a worktree's notes are
// filed under. It must stay byte-identical to model.WorktreeID: the note
// document is stored under that hash, and this reader cannot import the model
// package to ask.
func WorktreeID(root string) string {
	sum := sha256.Sum256([]byte(filepath.Clean(root)))
	return hex.EncodeToString(sum[:])[:24]
}

// NotesSummary is how many live notes one worktree carries and how severe the
// worst of them is. Resolved and suppressed notes are history, not open work,
// so they are not counted.
type NotesSummary struct {
	Active          int
	Critical        int
	High            int
	Warning         int
	Info            int
	HighestSeverity string
}

// SummarizeNotes reads one worktree's note document under home. Every failure
// is the zero summary: status must never fail, or slow down, because a note
// file is missing, oversized or was edited by hand.
func SummarizeNotes(home, root string) NotesSummary {
	home = strings.TrimSpace(home)
	root = filepath.Clean(strings.TrimSpace(root))
	if home == "" || root == "" || root == "." {
		return NotesSummary{}
	}
	path := filepath.Join(home, AttentionDir, "notes", WorktreeID(root)+".json")
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxNotesSummaryBytes {
		return NotesSummary{}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return NotesSummary{}
	}
	// Only the two fields this reader needs are decoded: the rest of a note
	// carries service names, an error line and a command, none of which
	// belongs in a status summary.
	var document struct {
		Notes []struct {
			Status   string `json:"status"`
			Severity string `json:"severity"`
		} `json:"notes"`
	}
	if err := json.Unmarshal(data, &document); err != nil {
		return NotesSummary{}
	}
	var summary NotesSummary
	for _, note := range document.Notes {
		if !liveNoteStatus(note.Status) {
			continue
		}
		summary.Active++
		switch strings.ToLower(strings.TrimSpace(note.Severity)) {
		case "critical":
			summary.Critical++
		case "high":
			summary.High++
		case "warning":
			summary.Warning++
		case "info":
			summary.Info++
		}
	}
	switch {
	case summary.Critical > 0:
		summary.HighestSeverity = "critical"
	case summary.High > 0:
		summary.HighestSeverity = "high"
	case summary.Warning > 0:
		summary.HighestSeverity = "warning"
	case summary.Info > 0:
		summary.HighestSeverity = "info"
	}
	return summary
}

// liveNoteStatus is the open half of the note lifecycle. A delivered note is
// still open work: delivery says an agent saw it, not that it went away.
func liveNoteStatus(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "open", "triaged", "delivered":
		return true
	default:
		return false
	}
}
