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
	FocusDigest           string   `json:"focus_digest,omitempty"`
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
	Loop               *LiveNoteLoop   `json:"loop,omitempty"`
	Command            string          `json:"command,omitempty"`
	Safety             string          `json:"safety,omitempty"`
	LastSeen           string          `json:"last_seen,omitempty"`
	DeliveredSig       string          `json:"delivered_sig,omitempty"`
	DeliveredTriageSig string          `json:"delivered_triage_sig,omitempty"`
	TriagePendingUntil string          `json:"triage_pending_until,omitempty"`
	Triage             *LiveNoteTriage `json:"triage,omitempty"`
}

// DeliveredNoteMark records that an MCP tool call delivered a note at a
// specific content and triage escalation signature so hooks and MCP share one
// delivery cursor on disk.
type DeliveredNoteMark struct {
	ID            string
	WorldRevision string
	ContentSig    string
	TriageSig     string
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
// world_revision, timestamps, and triage text so an unrelated scan revision
// never re-emits the same alert.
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

// LiveNoteTriageEscalationSignature fingerprints actionable triage escalations
// matching attnengine.NoteTriageDeliverySignature byte-for-byte.
func LiveNoteTriageEscalationSignature(note LiveNote) string {
	if note.Triage == nil || note.Triage.UnavailableReason != "" || note.Triage.Mode == "strict" {
		return ""
	}
	var parts []string
	if note.Triage.NeedsHuman != nil && *note.Triage.NeedsHuman >= 0.5 && note.Safety != "human_decision" {
		parts = append(parts, "human")
	}
	if note.Triage.AutoReconcileEligible {
		parts = append(parts, "reconcile")
	}
	if opt := strings.TrimSpace(note.Triage.NextOption); opt != "" && liveTriageOptionEscalates(note, opt) {
		parts = append(parts, "next:"+opt)
	}
	if len(parts) == 0 {
		return ""
	}
	sort.Strings(parts)
	return strings.Join(parts, "\x00")
}

func liveTriageOptionEscalates(note LiveNote, nextOption string) bool {
	switch nextOption {
	case "continue_without_action":
		return false
	case "inspect_logs":
		return !(note.Safety == "read_only" && strings.HasPrefix(strings.TrimSpace(note.Command), "oberth logs"))
	case "ask_user_for_context":
		return note.Safety != "human_decision"
	default:
		return true
	}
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
