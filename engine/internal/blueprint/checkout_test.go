package blueprint

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/sheathedsharp/option-berth/engine/internal/store"
	"github.com/sheathedsharp/option-berth/engine/internal/testenv"
)

func TestMain(m *testing.M) { os.Exit(testenv.Run(m)) }

func TestLinkedCheckoutPinSurvivesPublishAndReopen(t *testing.T) {
	ctx := t.Context()
	repo := t.TempDir()
	linked := filepath.Join(t.TempDir(), "linked")
	run := func(args ...string) {
		t.Helper()
		cmd := exec.CommandContext(ctx, "git", append([]string{"-C", repo, "-c", "user.name=Test", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false"}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	run("init", "-q")
	run("commit", "--allow-empty", "-qm", "base")
	run("worktree", "add", "--detach", "-q", linked, "HEAD")
	db, err := store.OpenOwned(filepath.Join(t.TempDir(), "ledger.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	main, err := Inspect(ctx, db, repo)
	if err != nil {
		t.Fatal(err)
	}
	a, err := db.PublishBlueprint(ctx, main.Binding.Repository, 0, "edit", `{"services":[{"name":"api"}]}`)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Bind(ctx, db, repo, main.Binding, a.Revision); err != nil {
		t.Fatal(err)
	}
	empty, err := Inspect(ctx, db, linked)
	if err != nil || empty.Binding.Generation != 0 || empty.Declaration.Revision != 0 {
		t.Fatalf("linked checkout implicitly followed head: %+v %v", empty, err)
	}
	pin, err := Bind(ctx, db, linked, empty.Binding, a.Revision)
	if err != nil {
		t.Fatal(err)
	}
	b, err := db.PublishBlueprint(ctx, a.Repository, a.Revision, "edit", `{"services":[{"name":"web"}]}`)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.PublishBlueprint(ctx, a.Repository, a.Revision, "conflict", a.Declaration); !errors.Is(err, store.ErrBlueprintConflict) {
		t.Fatalf("publish conflict: %v", err)
	}
	if _, err := Bind(ctx, db, repo, pin, b.Revision); !errors.Is(err, store.ErrBindingConflict) {
		t.Fatalf("accepted a sibling binding: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	ro, err := store.OpenReadOnly(db.DBPath())
	if err != nil {
		t.Fatal(err)
	}
	defer ro.Close()
	view, err := Inspect(ctx, ro, linked)
	if err != nil || view.Binding != pin || view.Declaration != a {
		t.Fatalf("pinned revision: %+v %v", view, err)
	}
	if err := ro.Close(); err != nil {
		t.Fatal(err)
	}

	original := linked + ".original"
	if err := os.Rename(linked, original); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(linked, 0700); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(original, ".git"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(linked, ".git"), data, 0600); err != nil {
		t.Fatal(err)
	}
	reopened, err := store.OpenOwned(db.DBPath())
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if _, err := Bind(ctx, reopened, linked, pin, b.Revision); !errors.Is(err, store.ErrBindingConflict) {
		t.Fatalf("reused old binding: %v", err)
	}
	fresh, err := Inspect(ctx, reopened, linked)
	if err != nil || fresh.Binding.Generation != 0 || fresh.Declaration.Revision != 0 {
		t.Fatalf("inherited binding: %+v %v", fresh, err)
	}
	if kept, err := reopened.BlueprintBinding(ctx, pin.Repository, pin.Checkout); err != nil || kept != pin {
		t.Fatalf("changed old record: %+v %v", kept, err)
	}
}
