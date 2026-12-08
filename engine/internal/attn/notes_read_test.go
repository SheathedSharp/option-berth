package attn_test

import (
	"strings"
	"testing"

	"github.com/sheathedsharp/option-berth/engine/internal/attn"
)

func TestReadLiveNotesMissingFile(t *testing.T) {
	root := "/tmp/oberth-notes-read/missing"
	if got := attn.ReadLiveNotes(t.TempDir(), root); len(got.Notes) != 0 {
		t.Fatalf("notes = %+v, want empty", got.Notes)
	}
}

func TestReadLiveNotesMalformedJSON(t *testing.T) {
	home := t.TempDir()
	root := "/tmp/oberth-notes-read/malformed"
	writeNotesDocument(t, home, root, `{"notes":[{"status":"open",`)
	if got := attn.ReadLiveNotes(home, root); len(got.Notes) != 0 {
		t.Fatalf("notes = %+v, want empty", got.Notes)
	}
}

func TestReadLiveNotesOversized(t *testing.T) {
	home := t.TempDir()
	root := "/tmp/oberth-notes-read/oversized"
	body := `{"notes":[]}` + strings.Repeat(" ", 1<<20)
	writeNotesDocument(t, home, root, body)
	if got := attn.ReadLiveNotes(home, root); len(got.Notes) != 0 {
		t.Fatalf("notes = %+v, want empty", got.Notes)
	}
}

func TestReadLiveNotesFiltersResolvedAndSuppressed(t *testing.T) {
	home := t.TempDir()
	root := "/tmp/oberth-notes-read/filter"
	writeNotesDocument(t, home, root, `{
		"worktree_root":"`+root+`",
		"notes":[
			{"id":"a","status":"open","severity":"info","summary":"one"},
			{"id":"b","status":"resolved","severity":"critical","summary":"gone"},
			{"id":"c","status":"suppressed","severity":"critical","summary":"muted"},
			{"id":"d","status":"delivered","severity":"warning","summary":"seen"}
		]
	}`)
	got := attn.ReadLiveNotes(home, root)
	if len(got.Notes) != 2 {
		t.Fatalf("len(notes) = %d, want 2 live notes", len(got.Notes))
	}
	if got.Notes[0].ID != "d" || got.Notes[1].ID != "a" {
		t.Fatalf("notes = %+v, want warning before info by severity then id", got.Notes)
	}
}

func TestReadLiveNotesSeveritySortDeterministic(t *testing.T) {
	home := t.TempDir()
	root := "/tmp/oberth-notes-read/sort"
	writeNotesDocument(t, home, root, `{
		"notes":[
			{"id":"z-info","status":"open","severity":"info","summary":"i"},
			{"id":"m-high","status":"triaged","severity":"high","summary":"h"},
			{"id":"a-critical","status":"open","severity":"critical","summary":"c"},
			{"id":"b-high","status":"open","severity":"high","summary":"h2"}
		]
	}`)
	got := attn.ReadLiveNotes(home, root)
	if len(got.Notes) != 4 {
		t.Fatalf("len = %d", len(got.Notes))
	}
	want := []string{"a-critical", "b-high", "m-high", "z-info"}
	for i, id := range want {
		if got.Notes[i].ID != id {
			t.Fatalf("notes[%d].ID = %q, want %q (full=%+v)", i, got.Notes[i].ID, id, got.Notes)
		}
	}
}

func TestReadLiveNotesUnmarshalsTriage(t *testing.T) {
	home := t.TempDir()
	root := "/tmp/oberth-notes-read/triage"
	needs := 0.6
	writeNotesDocument(t, home, root, `{
		"notes":[{
			"id":"a","status":"triaged","severity":"high","summary":"boom",
			"command":"oberth logs api --once",
			"triage":{"mode":"assist","model":"m","summary":"check logs","needs_human":0.6}
		}]
	}`)
	got := attn.ReadLiveNotes(home, root)
	if len(got.Notes) != 1 || got.Notes[0].Triage == nil {
		t.Fatalf("notes = %+v, want triage", got.Notes)
	}
	if got.Notes[0].Triage.Summary != "check logs" || got.Notes[0].Triage.Mode != "assist" {
		t.Fatalf("triage = %+v", got.Notes[0].Triage)
	}
	if got.Notes[0].Triage.NeedsHuman == nil || *got.Notes[0].Triage.NeedsHuman != needs {
		t.Fatalf("needs_human = %+v", got.Notes[0].Triage.NeedsHuman)
	}
}
