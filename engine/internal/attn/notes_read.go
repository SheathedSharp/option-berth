package attn

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// LiveNoteTriage is the persisted triage recommendation on a note, without
// importing the attention engine package.
type LiveNoteTriage struct {
	Mode                  string   `json:"mode,omitempty"`
	Model                 string   `json:"model,omitempty"`
	TaskRelevant          *float64 `json:"task_relevant,omitempty"`
	NeedsHuman            *float64 `json:"needs_human,omitempty"`
	Urgency               *float64 `json:"urgency,omitempty"`
	NextOption            string   `json:"next_option,omitempty"`
	Confidence            *float64 `json:"confidence,omitempty"`
	Summary               string   `json:"summary,omitempty"`
	UnavailableReason     string   `json:"unavailable_reason,omitempty"`
	AutoReconcileEligible bool     `json:"auto_reconcile_eligible,omitempty"`
}

// LiveNote is one attention note row the Runtime Service persists on disk.
type LiveNote struct {
	ID                 string          `json:"id"`
	WorldRevision      string          `json:"world_revision,omitempty"`
	Status             string          `json:"status"`
	Severity           string          `json:"severity"`
	Service            string          `json:"service,omitempty"`
	Kind               string          `json:"kind,omitempty"`
	Summary            string          `json:"summary"`
	Impacted           []string        `json:"impacted,omitempty"`
	FirstError         string          `json:"first_error,omitempty"`
	Command            string          `json:"command,omitempty"`
	Safety             string          `json:"safety,omitempty"`
	LastSeen           string          `json:"last_seen,omitempty"`
	TriagePendingUntil string          `json:"triage_pending_until,omitempty"`
	Triage             *LiveNoteTriage `json:"triage,omitempty"`
}

// LiveNotesDocument is the owner-only notes file for one worktree.
type LiveNotesDocument struct {
	WorktreeRoot  string     `json:"worktree_root,omitempty"`
	Group         string     `json:"group,omitempty"`
	WorldRevision string     `json:"world_revision,omitempty"`
	WorldHealth   string     `json:"world_health,omitempty"`
	Notes         []LiveNote `json:"notes"`
}

// ReadLiveNotes reads open/triaged/delivered notes from home/attention/notes/<WorktreeID(root)>.json.
// Missing, unreadable, non-regular, oversized (> maxNotesSummaryBytes), or malformed files return an empty document with nil error.
func ReadLiveNotes(home, root string) LiveNotesDocument {
	home = strings.TrimSpace(home)
	root = filepath.Clean(strings.TrimSpace(root))
	if home == "" || root == "" || root == "." {
		return LiveNotesDocument{}
	}
	path := filepath.Join(home, AttentionDir, "notes", WorktreeID(root)+".json")
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxNotesSummaryBytes {
		return LiveNotesDocument{}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return LiveNotesDocument{}
	}
	var document LiveNotesDocument
	if err := json.Unmarshal(data, &document); err != nil {
		return LiveNotesDocument{}
	}
	live := make([]LiveNote, 0, len(document.Notes))
	for _, note := range document.Notes {
		if !liveNoteStatus(note.Status) {
			continue
		}
		live = append(live, note)
	}
	sort.Slice(live, func(i, j int) bool {
		ri, rj := liveSeverityRank(live[i].Severity), liveSeverityRank(live[j].Severity)
		if ri != rj {
			return ri > rj
		}
		return live[i].ID < live[j].ID
	})
	document.Notes = live
	return document
}

func liveSeverityRank(severity string) int {
	switch strings.ToLower(strings.TrimSpace(severity)) {
	case "critical":
		return 4
	case "high":
		return 3
	case "warning":
		return 2
	case "info":
		return 1
	default:
		return 0
	}
}
