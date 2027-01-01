package attn

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// LiveNoteLoop mirrors runtimecore.LoopSignal without importing internal/attn/engine.
type LiveNoteLoop struct {
	Kind  string `json:"kind,omitempty"`
	Count int    `json:"count,omitempty"`
}

// LiveWorktreeFocus mirrors the persisted worktree focus without importing internal/attn/engine.
type LiveWorktreeFocus struct {
	Services  []string `json:"services,omitempty"`
	UpdatedAt string   `json:"updated_at,omitempty"`
}

// LiveNote is one attention note row the Runtime Service persists on disk.
type LiveNote struct {
	Occurrence    string        `json:"occurrence,omitempty"`
	ID            string        `json:"id"`
	WorldRevision string        `json:"world_revision,omitempty"`
	Status        string        `json:"status"`
	Severity      string        `json:"severity"`
	Service       string        `json:"service,omitempty"`
	Kind          string        `json:"kind,omitempty"`
	Summary       string        `json:"summary"`
	Impacted      []string      `json:"impacted,omitempty"`
	FirstError    string        `json:"first_error,omitempty"`
	Loop          *LiveNoteLoop `json:"loop,omitempty"`
	Command       string        `json:"command,omitempty"`
	Safety        string        `json:"safety,omitempty"`
	LastSeen      string        `json:"last_seen,omitempty"`
	DeliveredSig  string        `json:"delivered_sig,omitempty"`
}

// DeliveredNoteMark records that an MCP tool call delivered a note at a
// specific content signature so hooks and MCP share one delivery cursor on disk.
type DeliveredNoteMark struct {
	Occurrence    string
	ID            string
	WorldRevision string
	ContentSig    string
}

// LiveNotesDocument is the owner-only notes file for one worktree.
type LiveNotesDocument struct {
	WorktreeRoot  string             `json:"worktree_root,omitempty"`
	Group         string             `json:"group,omitempty"`
	WorldRevision string             `json:"world_revision,omitempty"`
	WorldHealth   string             `json:"world_health,omitempty"`
	Focus         *LiveWorktreeFocus `json:"focus,omitempty"`
	Notes         []LiveNote         `json:"notes"`
}

// LiveNoteContentSignature fingerprints the substantive finding fields of a
// note, matching attnengine.NoteDeliverySignature byte-for-byte. It ignores
// world_revision and timestamps so an unrelated scan revision never re-emits
// the same alert.
func LiveNoteContentSignature(note LiveNote) string {
	loop := ""
	if note.Loop != nil {
		loop = note.Loop.Kind + ":" + fmt.Sprint(note.Loop.Count)
	}
	return strings.Join([]string{
		note.Severity, note.Service, note.Kind,
		note.Summary, note.FirstError, note.Command, note.Safety,
		strings.Join(note.Impacted, ","), loop,
	}, "\x00")
}

// LiveNoteFocusRelation classifies one note against the persisted worktree
// focus using the same categories as attnengine.noteFocusDigest.
func LiveNoteFocusRelation(note LiveNote, focus *LiveWorktreeFocus) string {
	if focus == nil || len(focus.Services) == 0 {
		return ""
	}
	focused := make(map[string]bool, len(focus.Services))
	for _, svc := range focus.Services {
		svc = strings.TrimSpace(svc)
		if svc != "" {
			focused[svc] = true
		}
	}
	if len(focused) == 0 {
		return ""
	}
	if note.Service != "" && focused[note.Service] {
		return "direct"
	}
	var overlap []string
	seen := map[string]bool{}
	for _, imp := range note.Impacted {
		if focused[imp] && !seen[imp] {
			seen[imp] = true
			overlap = append(overlap, imp)
		}
	}
	if len(overlap) > 0 {
		sort.Strings(overlap)
		return "impacted:" + strings.Join(overlap, ",")
	}
	return "unrelated"
}

// ReadLiveNotes reads open/delivered notes from home/attention/notes/<WorktreeID(root)>.json.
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
