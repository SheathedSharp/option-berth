package attn_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sheathedsharp/option-berth/engine/internal/attn"
	"github.com/sheathedsharp/option-berth/engine/internal/attn/model"
)

// notesPath is where the model-free reader and the note store must agree a
// worktree's document lives.
func notesPath(home, root string) string {
	return filepath.Join(home, attn.AttentionDir, "notes", attn.WorktreeID(root)+".json")
}

func writeNotesDocument(t *testing.T, home, root, body string) {
	t.Helper()
	path := notesPath(home, root)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// The one decision `oberth status` makes from a notes document: how many notes
// are still open, and how bad the worst one is. Resolved and suppressed notes
// are history and must not raise the count or the severity.
func TestSummarizeNotesCountsOnlyLiveNotes(t *testing.T) {
	home := t.TempDir()
	root := "/tmp/oberth-notes-summary/worktree"
	writeNotesDocument(t, home, root, `{
		"schema":"oberth.attn.notes/v1",
		"worktree_id":"`+attn.WorktreeID(root)+`",
		"notes":[
			{"id":"cause:api","status":"open","severity":"critical"},
			{"id":"drift:web","status":"triaged","severity":"high"},
			{"id":"drift:db","status":"delivered","severity":"warning"},
			{"id":"cause:cache","status":"open","severity":"info"},
			{"id":"cause:old","status":"resolved","severity":"critical"},
			{"id":"cause:muted","status":"suppressed","severity":"critical"}
		]
	}`)

	got := attn.SummarizeNotes(home, root)
	if got.Active != 4 || got.Critical != 1 || got.High != 1 || got.Warning != 1 || got.Info != 1 {
		t.Fatalf("summary = %+v, want four live notes counted once each", got)
	}
	if got.HighestSeverity != "critical" {
		t.Fatalf("highest severity = %q, want critical", got.HighestSeverity)
	}
}

// A document that is missing, unreadable, oversized or malformed is "nothing
// to report": a status read never fails because of the notes file.
func TestSummarizeNotesTreatsUnreadableDocumentsAsEmpty(t *testing.T) {
	root := "/tmp/oberth-notes-summary/unreadable"
	t.Run("missing", func(t *testing.T) {
		if got := attn.SummarizeNotes(t.TempDir(), root); got != (attn.NotesSummary{}) {
			t.Fatalf("summary = %+v, want zero", got)
		}
	})
	t.Run("malformed", func(t *testing.T) {
		home := t.TempDir()
		writeNotesDocument(t, home, root, `{"notes":[{"status":"open",`)
		if got := attn.SummarizeNotes(home, root); got != (attn.NotesSummary{}) {
			t.Fatalf("summary = %+v, want zero", got)
		}
	})
	t.Run("not a regular file", func(t *testing.T) {
		home := t.TempDir()
		if err := os.MkdirAll(notesPath(home, root), 0o700); err != nil {
			t.Fatal(err)
		}
		if got := attn.SummarizeNotes(home, root); got != (attn.NotesSummary{}) {
			t.Fatalf("summary = %+v, want zero", got)
		}
	})
	t.Run("oversized", func(t *testing.T) {
		home := t.TempDir()
		path := notesPath(home, root)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		// One byte past the reader's bound; the content is irrelevant because
		// the size is checked before anything is decoded.
		body := `{"notes":[]}` + strings.Repeat(" ", 1<<20)
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if got := attn.SummarizeNotes(home, root); got != (attn.NotesSummary{}) {
			t.Fatalf("summary = %+v, want zero", got)
		}
	})
}

// The reader in the control path and the writer in the Runtime Service must
// agree on the file name, or `oberth status` silently reports zero notes for a
// worktree that has some.
func TestWorktreeIDMatchesTheModelIdentity(t *testing.T) {
	for _, root := range []string{
		"/Users/alice/work/repo",
		"/tmp/oberth-notes-summary/worktree",
		"/tmp/oberth-notes-summary/worktree/../worktree",
	} {
		if got, want := attn.WorktreeID(root), model.WorktreeID(root); got != want {
			t.Errorf("WorktreeID(%q) = %q, model = %q", root, got, want)
		}
	}
}
