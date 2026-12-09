package cmd

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/sheathedsharp/option-berth/engine/internal/agenthooks"
	attnengine "github.com/sheathedsharp/option-berth/engine/internal/attn/engine"
)

func TestTouchedFocusServicesMatchesPathsAndTokensPrecisely(t *testing.T) {
	root := t.TempDir()
	manifest := `name: focus-test
services:
  - name: gateway
    cwd: .
    cmd: echo gw
  - name: api
    cwd: services/api
    sources: [src, ../../shared]
    cmd: echo api
  - name: worker
    cwd: services/worker
    sources: [src, ../../shared]
    cmd: echo worker
`
	if err := os.WriteFile(filepath.Join(root, "oberth.yaml"), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}

	// Specific service dir beats root `cwd: .` service.
	got := touchedFocusServices(root, agenthooks.NormalizedEvent{
		FilePaths: []string{filepath.Join(root, "services/api/main.go")},
	})
	if !reflect.DeepEqual(got, []string{"api"}) {
		t.Fatalf("api edit focus = %v, want [api]", got)
	}

	// Shared source path tied at longest prefix includes all matching services.
	got = touchedFocusServices(root, agenthooks.NormalizedEvent{
		FilePaths: []string{filepath.Join(root, "shared/types.go")},
	})
	if !reflect.DeepEqual(got, []string{"api", "worker"}) {
		t.Fatalf("shared edit focus = %v, want [api worker]", got)
	}

	// Path outside worktree is ignored.
	outside := filepath.Join(filepath.Dir(root), "other-repo", "services/api/main.go")
	got = touchedFocusServices(root, agenthooks.NormalizedEvent{
		FilePaths: []string{outside},
	})
	if len(got) != 0 {
		t.Fatalf("outside path focus = %v, want empty", got)
	}

	// Substring inside another word ("rapid", "fastapi") must NOT match "api".
	got = touchedFocusServices(root, agenthooks.NormalizedEvent{
		Command: "pip install fastapi && echo rapid",
	})
	if len(got) != 0 {
		t.Fatalf("substring false positive focus = %v, want empty", got)
	}

	// Exact service flag or relative cwd in command DOES match.
	got = touchedFocusServices(root, agenthooks.NormalizedEvent{
		Command: "pytest services/worker/test_jobs.py --target=api",
	})
	if !reflect.DeepEqual(got, []string{"api", "worker"}) {
		t.Fatalf("command token focus = %v, want [api worker]", got)
	}
}

func TestNotesObservedForRootDistinguishesFocusOnlyFromObservedWorld(t *testing.T) {
	home := t.TempDir()
	t.Setenv("BERTH_HOME", home)
	root := t.TempDir()

	store := attnengine.NoteStore{Home: home}
	if err := store.RecordFocus(root, []string{"api"}, time.Now()); err != nil {
		t.Fatal(err)
	}
	if notesObservedForRoot(root) {
		t.Fatal("focus-only notes file without world_revision reported as observed")
	}

	doc, err := store.Load(root)
	if err != nil {
		t.Fatal(err)
	}
	doc.WorldRevision = "rev-1"
	if err := store.Save(doc); err != nil {
		t.Fatal(err)
	}
	if !notesObservedForRoot(root) {
		t.Fatal("notes file with world_revision was not reported as observed")
	}
}
