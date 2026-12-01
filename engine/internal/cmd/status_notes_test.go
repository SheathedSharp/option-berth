package cmd

// `oberth status` is where an agent starts, so it has to answer one question
// about Attention without a second command: does this worktree have open
// notes? The line is silent when there is nothing open, and it names the exact
// read behind the count instead of describing the notes itself.

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sheathedsharp/option-berth/engine/internal/attn"
	"github.com/sheathedsharp/option-berth/engine/internal/display"
	"github.com/sheathedsharp/option-berth/engine/internal/groups"
	"github.com/sheathedsharp/option-berth/engine/internal/state"
)

func writeStatusNotes(t *testing.T, home, root, notes string) {
	t.Helper()
	path := filepath.Join(home, attn.AttentionDir, "notes", attn.WorktreeID(root)+".json")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	body := `{"schema":"oberth.attn.notes/v1","worktree_id":"` + attn.WorktreeID(root) + `","notes":[` + notes + `]}`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// statusNotesFixture is a status document whose only interesting fact is its
// notes summary, read from an isolated home.
func statusNotesFixture(t *testing.T, notes string) statusDocument {
	t.Helper()
	home := t.TempDir()
	t.Setenv("BERTH_HOME", home)
	root := t.TempDir()
	if notes != "" {
		writeStatusNotes(t, home, root, notes)
	}
	return statusDocument{
		Scope:        display.Scope{Kind: "worktree", Name: "shop", Root: root},
		Worktree:     state.Group{Name: "shop", Branch: "main"},
		notesSummary: attn.SummarizeNotes(home, root),
	}
}

func TestStatusPrintsOneLineForAnOpenNote(t *testing.T) {
	noColor(t)
	doc := statusNotesFixture(t, `{"id":"drift:web:code_stale","status":"open","severity":"high"}`)

	for name, render := range map[string]func(){
		"status": func() { printStatus(doc) },
		"brief":  func() { printStatusBrief(doc) },
	} {
		t.Run(name, func(t *testing.T) {
			out := captureStdout(t, render)
			if !strings.Contains(out, "1 high note open") {
				t.Fatalf("%s output is missing the open-note line:\n%s", name, out)
			}
			if !strings.Contains(out, "`oberth attn notes --json`") {
				t.Fatalf("%s output does not point at the exact read:\n%s", name, out)
			}
		})
	}
}

// No open note means no line: the entry point must not add a row that says
// nothing, and resolved history is not open work.
func TestStatusStaysSilentWithoutOpenNotes(t *testing.T) {
	noColor(t)
	for name, notes := range map[string]string{
		"no document":     "",
		"resolved only":   `{"id":"cause:api","status":"resolved","severity":"critical","resolved_at":"2026-01-02T03:04:05Z"}`,
		"suppressed only": `{"id":"cause:api","status":"suppressed","severity":"critical"}`,
	} {
		t.Run(name, func(t *testing.T) {
			doc := statusNotesFixture(t, notes)
			out := captureStdout(t, func() { printStatusBrief(doc) })
			if strings.Contains(out, "note open") || strings.Contains(out, "notes open") {
				t.Fatalf("output carries a notes line with nothing open:\n%s", out)
			}
		})
	}
}

// The count in the document is the same read the line prints; buildStatusDocument
// is what connects the worktree to its notes file.
func TestStatusDocumentReadsOpenNotes(t *testing.T) {
	dir := demoManifest(t)
	home := os.Getenv("BERTH_HOME")
	prev := noRuntimeServiceFlag
	noRuntimeServiceFlag = true
	t.Cleanup(func() { noRuntimeServiceFlag = prev })
	blindObservation(t)
	// The document is keyed by the canonical checkout root, the same root
	// status reads: a temporary directory on macOS is reached through a
	// symlink, and the note store and this reader must agree on one path.
	writeStatusNotes(t, home, groups.Canonical(dir),
		`{"id":"cause:api","status":"open","severity":"critical"},{"id":"drift:web:code_stale","status":"open","severity":"high"}`)

	doc, err := buildStatusDocument(t.Context(), dir, false, nil)
	if err != nil {
		t.Fatalf("status failed: %v", err)
	}
	if doc.notesSummary.Active != 2 || doc.notesSummary.Critical != 1 || doc.notesSummary.High != 1 {
		t.Fatalf("notes summary = %+v, want the two open notes", doc.notesSummary)
	}
	if doc.notesSummary.HighestSeverity != "critical" {
		t.Fatalf("highest severity = %q, want critical", doc.notesSummary.HighestSeverity)
	}

	noColor(t)
	out := captureStdout(t, func() { printStatusBrief(doc) })
	if !strings.Contains(out, "2 notes open (1 critical, 1 high)") {
		t.Fatalf("brief output is missing the breakdown:\n%s", out)
	}
}
