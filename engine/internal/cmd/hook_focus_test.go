package cmd

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/sheathedsharp/option-berth/engine/internal/agenthooks"
	attnengine "github.com/sheathedsharp/option-berth/engine/internal/attn/engine"
	"github.com/sheathedsharp/option-berth/engine/internal/mcp"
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

	// Exact service flag or relative cwd in a test/build command DOES match.
	got = touchedFocusServices(root, agenthooks.NormalizedEvent{
		ToolName: "bash",
		Command:  "pytest services/worker/test_jobs.py --target=api",
	})
	if !reflect.DeepEqual(got, []string{"api", "worker"}) {
		t.Fatalf("command token focus = %v, want [api worker]", got)
	}

	// Read-only tools (Read/Grep/Glob) must NOT churn focus while browsing.
	for _, tool := range []string{"Read", "read_file", "Grep", "Glob"} {
		got = touchedFocusServices(root, agenthooks.NormalizedEvent{
			ToolName:  tool,
			FilePaths: []string{filepath.Join(root, "services/api/main.go")},
		})
		if len(got) != 0 {
			t.Fatalf("read-only tool %q churned focus = %v, want empty", tool, got)
		}
	}

	// Exploratory read-only shell commands must NOT churn focus across services.
	for _, cmd := range []string{
		"cat services/api/main.go && sed -n '1,80p' services/worker/jobs.py",
		"git show HEAD -- services/worker/jobs.py",
		"grep -rn foo services/api services/worker",
		"oberth status --json --brief",
	} {
		got = touchedFocusServices(root, agenthooks.NormalizedEvent{
			ToolName: "Bash",
			Command:  cmd,
		})
		if len(got) != 0 {
			t.Fatalf("read-only shell %q churned focus = %v, want empty", cmd, got)
		}
	}

	// Explicit oberth target commands and test/build/edit commands DO signal focus.
	for _, tc := range []struct {
		cmd  string
		want []string
	}{
		{"oberth logs api --once", []string{"api"}},
		{"oberth logs api --once && cat services/worker/README.md", []string{"api"}},
		{"oberth up --only worker --wait", []string{"worker"}},
		{"go test ./services/api/...", []string{"api"}},
		{"cat > services/api/config.json", []string{"api"}},
	} {
		got = touchedFocusServices(root, agenthooks.NormalizedEvent{
			ToolName: "Bash",
			Command:  tc.cmd,
		})
		if !reflect.DeepEqual(got, tc.want) {
			t.Fatalf("focus for %q = %v, want %v", tc.cmd, got, tc.want)
		}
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

func TestTouchedFocusServicesRootCwdServicesDoNotSwallowUnrelatedFiles(t *testing.T) {
	root := t.TempDir()
	manifest := `name: root-cwd-focus
services:
  - name: gateway
    cwd: .
    sources: [gateway]
    prepare: echo build-gw
    prepare_inputs: [shared/schema.json]
    cmd: echo gw
  - name: worker
    cwd: ""
    sources: [worker]
    prepare: echo build-worker
    prepare_inputs: [shared/schema.json]
    cmd: echo worker
  - name: billing
    cwd: services
    sources: [../contracts/domain.json]
    cmd: echo billing
`
	if err := os.WriteFile(filepath.Join(root, "oberth.yaml"), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}

	// An unrelated root file matches nothing: root-cwd services are not
	// catch-alls that tie on every path in the checkout.
	got := touchedFocusServices(root, agenthooks.NormalizedEvent{
		FilePaths: []string{filepath.Join(root, "README.md")},
	})
	if len(got) != 0 {
		t.Fatalf("unrelated root file focus = %v, want empty", got)
	}

	// Editing a root-cwd service's declared source focuses only that service.
	got = touchedFocusServices(root, agenthooks.NormalizedEvent{
		FilePaths: []string{filepath.Join(root, "gateway", "main.go")},
	})
	if !reflect.DeepEqual(got, []string{"gateway"}) {
		t.Fatalf("gateway source focus = %v, want [gateway]", got)
	}

	// A shared prepare input ties at the longest prefix and focuses both
	// services that declare it.
	got = touchedFocusServices(root, agenthooks.NormalizedEvent{
		FilePaths: []string{filepath.Join(root, "shared", "schema.json")},
	})
	if !reflect.DeepEqual(got, []string{"gateway", "worker"}) {
		t.Fatalf("shared prepare input focus = %v, want [gateway worker]", got)
	}

	// A subdirectory service resolves sources relative to its own cwd, not
	// the repo root; editing that file focuses only it and never makes the
	// repo root a catch-all.
	got = touchedFocusServices(root, agenthooks.NormalizedEvent{
		FilePaths: []string{filepath.Join(root, "contracts", "domain.json")},
	})
	if !reflect.DeepEqual(got, []string{"billing"}) {
		t.Fatalf("billing source focus = %v, want [billing]", got)
	}
	got = touchedFocusServices(root, agenthooks.NormalizedEvent{
		FilePaths: []string{filepath.Join(root, "contracts", "other.json")},
	})
	if len(got) != 0 {
		t.Fatalf("undeclared contract file focus = %v, want empty", got)
	}
	got = touchedFocusServices(root, agenthooks.NormalizedEvent{
		FilePaths: []string{filepath.Join(root, "services", "main.go")},
	})
	if !reflect.DeepEqual(got, []string{"billing"}) {
		t.Fatalf("billing cwd focus = %v, want [billing]", got)
	}
}

func TestRecordWorktreeFocusIsNoOpWithoutRootOrServices(t *testing.T) {
	home := t.TempDir()
	t.Setenv("BERTH_HOME", home)

	recordWorktreeFocus("", []string{"api"})
	recordWorktreeFocus(t.TempDir(), nil)

	entries, err := os.ReadDir(attnengine.NotesDir(home))
	if err != nil {
		if os.IsNotExist(err) {
			return
		}
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("focus recorded with empty input: %v", entries)
	}
}

func TestMCPBackendInspectRecordsWorktreeFocus(t *testing.T) {
	berthHome := t.TempDir()
	t.Setenv("BERTH_HOME", berthHome)
	isolateScan(t)

	root := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(root); err == nil {
		root = resolved
	}
	writeMinimalManifest(t, root, "mcp-focus")
	backend := newCmdMCPBackend(true)
	ctx := context.Background()
	store := attnengine.NoteStore{Home: berthHome}

	if _, err := backend.Inspect(ctx, mcp.InspectRequest{WorktreeRoot: root}); err != nil {
		t.Fatalf("Inspect without services: %v", err)
	}
	doc, err := store.Load(root)
	if err != nil {
		t.Fatal(err)
	}
	if doc.Focus != nil {
		t.Fatalf("focus recorded without named services: %+v", doc.Focus)
	}

	if _, err := backend.Inspect(ctx, mcp.InspectRequest{
		WorktreeRoot: root, Services: []string{"api"},
	}); err != nil {
		t.Fatalf("Inspect with services: %v", err)
	}
	doc, err = store.Load(root)
	if err != nil {
		t.Fatal(err)
	}
	if doc.Focus == nil || !reflect.DeepEqual(doc.Focus.Services, []string{"api"}) {
		t.Fatalf("focus after MCP inspect = %+v, want [api]", doc.Focus)
	}
}
