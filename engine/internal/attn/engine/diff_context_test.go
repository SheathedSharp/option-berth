package attnengine

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sheathedsharp/option-berth/engine/internal/runtimecore"
)

func TestExtractSemanticDiffTokensAndRecordFocusSignal(t *testing.T) {
	repo := t.TempDir()
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", repo}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v (%s)", args, err, string(out))
		}
	}
	runGit("init", "-q")
	srcPath := filepath.Join(repo, "services", "orders", "events.py")
	if err := os.MkdirAll(filepath.Dir(srcPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(srcPath, []byte("payload = {'order_total': 10}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit("add", ".")
	runGit("commit", "-q", "-m", "init")

	// Modify file to introduce a new event schema field and an error code.
	updated := "payload = {'order_total': 10, 'receipt_template': 'v2', 'E_RECEIPT_SCHEMA': True}\napi_secret = 'sk-live-1234567890abcdef'\n"
	if err := os.WriteFile(srcPath, []byte(updated), 0o600); err != nil {
		t.Fatal(err)
	}

	home := t.TempDir()
	store := NoteStore{Home: home}
	err := store.RecordFocusSignal(repo, FocusSignal{
		Services: []string{"svc-orders"},
		Files:    []string{srcPath, "/etc/passwd"},
		TaskHint: "Update receipt_template payload for checkout emails",
	}, time.Now().UTC())
	if err != nil {
		t.Fatalf("RecordFocusSignal: %v", err)
	}
	doc, err := store.Load(repo)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if doc.Focus == nil {
		t.Fatal("expected focus to be recorded")
	}
	if !slices.Contains(doc.Focus.TouchedFiles, "services/orders/events.py") {
		t.Fatalf("TouchedFiles = %v, want relative services/orders/events.py", doc.Focus.TouchedFiles)
	}
	for _, f := range doc.Focus.TouchedFiles {
		if strings.HasPrefix(f, "/") {
			t.Fatalf("absolute host path stored in TouchedFiles: %q", f)
		}
	}

	world := runtimecore.World{Worktree: runtimecore.WorldIdentity{Root: repo, Branch: "feat/receipts"}}
	task := taskContextForTriage(context.Background(), repo, world, doc.Focus)
	if !strings.Contains(task.Task, "Update receipt_template payload") {
		t.Fatalf("Task = %q, want TaskHint preserved", task.Task)
	}
	if !slices.Contains(task.ChangedSymbols, "receipt_template") || !slices.Contains(task.ChangedSymbols, "E_RECEIPT_SCHEMA") {
		t.Fatalf("ChangedSymbols = %v, want receipt_template and E_RECEIPT_SCHEMA", task.ChangedSymbols)
	}
	for _, tok := range task.ChangedSymbols {
		if strings.Contains(tok, "1234567890") || strings.Contains(strings.ToLower(tok), "secret") {
			t.Fatalf("secret leaked into ChangedSymbols: %q", tok)
		}
	}
}
