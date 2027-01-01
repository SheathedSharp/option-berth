package git

import (
	"os"
	"path/filepath"
	"testing"
)

func TestCheckoutIdentityUsesRepositoryAndPhysicalWorktree(t *testing.T) {
	requireGit(t)
	root := newRepo(t)
	run(t, root, "commit", "--allow-empty", "-qm", "base")
	linked := filepath.Join(t.TempDir(), "linked checkout")
	run(t, root, "worktree", "add", "--detach", "-q", linked, "HEAD")
	ctx := t.Context()
	main, err := IdentifyCheckout(ctx, root)
	if err != nil {
		t.Fatal(err)
	}
	first, err := IdentifyCheckout(ctx, linked)
	if err != nil {
		t.Fatal(err)
	}
	if first.Repository == "" || main.Repository != first.Repository || main.Checkout == first.Checkout || first.Checkout == "" {
		t.Fatalf("main=%+v linked=%+v", main, first)
	}
	write(t, linked, "edit", "working changes")
	if after, err := IdentifyCheckout(ctx, linked); err != nil || after != first {
		t.Fatalf("ordinary edit: %+v %v", after, err)
	}
	// The same Git registration and path can point at a new physical checkout.
	dotGit, err := os.ReadFile(filepath.Join(linked, ".git"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(linked, linked+".old"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(linked, 0700); err != nil {
		t.Fatal(err)
	}
	write(t, linked, ".git", string(dotGit))
	next, err := IdentifyCheckout(ctx, linked)
	if err != nil || next.Repository != first.Repository || next.Checkout == first.Checkout {
		t.Fatalf("replaced checkout: %+v %v", next, err)
	}
	if _, err := IdentifyCheckout(ctx, linked+".old"); err == nil {
		t.Fatal("accepted a copied .git pointer outside the registered checkout")
	}
}

func TestCheckoutIdentityRejectsAmbiguousEvidence(t *testing.T) {
	requireGit(t)
	ctx := t.Context()
	if _, err := IdentifyCheckout(ctx, t.TempDir()); err == nil {
		t.Fatal("accepted a non-repository")
	}
	root := newRepo(t)
	if _, err := IdentifyCheckout(ctx, filepath.Join(root, "removed")); err == nil {
		t.Fatal("a missing directory inherited its parent checkout")
	}
	t.Setenv("GIT_DIR", filepath.Join(newRepo(t), ".git"))
	if _, err := IdentifyCheckout(ctx, root); err == nil {
		t.Fatal("accepted an ambient GIT_DIR")
	}
}
