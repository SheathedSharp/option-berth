package store

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestBlueprintBindingPinsAndSerializes(t *testing.T) {
	s := blueprintOwner(t)
	ctx := t.Context()
	publish := func(repo string, parent int64) int64 {
		t.Helper()
		r, err := s.PublishBlueprint(ctx, repo, parent, "manifest", strings.Replace(testDeclaration, "api", repo, 1))
		if err != nil {
			t.Fatal(err)
		}
		return r.Revision
	}
	read := func(db *Store, checkout string) BlueprintBinding {
		t.Helper()
		b, err := db.BlueprintBinding(ctx, "shop", checkout)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	a := publish("shop", 0)
	empty := read(s, "left")
	if empty.Generation != 0 || empty.Revision != 0 || empty.Checkout != "left" || empty.Repository != "shop" {
		t.Fatalf("unbound: %+v", empty)
	}
	first, err := s.BindBlueprint(ctx, empty, a)
	if err != nil || first.Generation != 1 || first.Revision != a {
		t.Fatalf("first: %+v %v", first, err)
	}
	if again, err := s.BindBlueprint(ctx, first, a); err != nil || again != first {
		t.Fatalf("no-op: %+v %v", again, err)
	}
	if _, err := s.BindBlueprint(ctx, empty, a); !errors.Is(err, ErrBindingConflict) {
		t.Fatalf("stale initial bind: %v", err)
	}
	b := publish("shop", a)
	c := publish("shop", b)
	if got := read(s, "left"); got != first {
		t.Fatalf("publication repointed checkout: %+v", got)
	}
	sibling, err := s.BindBlueprint(ctx, read(s, "right"), a)
	if err != nil {
		t.Fatal(err)
	}
	type result struct {
		binding BlueprintBinding
		err     error
	}
	results := make(chan result, 2)
	start := make(chan struct{})
	for _, rev := range []int64{b, c} {
		go func() {
			<-start
			value, err := s.BindBlueprint(ctx, first, rev)
			results <- result{value, err}
		}()
	}
	close(start)
	win, lose := <-results, <-results
	if win.err != nil {
		win, lose = lose, win
	}
	if win.err != nil || win.binding.Generation != 2 || (win.binding.Revision != b && win.binding.Revision != c) || !errors.Is(lose.err, ErrBindingConflict) {
		t.Fatalf("want one winner: %+v %+v", win, lose)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	ro, err := OpenReadOnly(s.DBPath())
	if err != nil {
		t.Fatal(err)
	}
	defer ro.Close()
	if got := read(ro, "left"); got != win.binding {
		t.Fatalf("wrong winner: %+v", got)
	}
	if got := read(ro, "right"); got != sibling {
		t.Fatalf("sibling moved: %+v", got)
	}
	if _, err := ro.BindBlueprint(ctx, win.binding, a); err == nil {
		t.Fatal("read-only handle bound a checkout")
	}
}

func TestBlueprintBindingReturningToRevisionKeepsNewGeneration(t *testing.T) {
	s := blueprintOwner(t)
	ctx := t.Context()
	for _, parent := range []int64{0, 1} {
		if _, err := s.PublishBlueprint(ctx, "shop", parent, "edit", testDeclaration); err != nil {
			t.Fatal(err)
		}
	}
	b := BlueprintBinding{Repository: "shop", Checkout: "left"}
	var original BlueprintBinding
	for i, revision := range []int64{1, 2, 1} {
		next, err := s.BindBlueprint(ctx, b, revision)
		if err != nil || next.Generation != int64(i+1) || next.Revision != revision {
			t.Fatalf("switch %d: %+v %v", i, next, err)
		}
		if i == 0 {
			original = next
		}
		b = next
	}
	if _, err := s.BindBlueprint(ctx, original, 2); !errors.Is(err, ErrBindingConflict) {
		t.Fatalf("stale A to B: %v", err)
	}
	if _, err := s.DB().Exec(`CREATE TRIGGER reject_switch AFTER UPDATE ON blueprint_bindings
 BEGIN SELECT RAISE(ABORT,'failed switch'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.BindBlueprint(ctx, b, 2); err == nil || !strings.Contains(err.Error(), "failed switch") {
		t.Fatalf("switch error: %v", err)
	}
	if got, err := s.BlueprintBinding(ctx, "shop", "left"); err != nil || got != b {
		t.Fatalf("failed switch changed binding: %+v %v", got, err)
	}
}

func TestBlueprintBindingRejectsInvalidTargets(t *testing.T) {
	ctx := t.Context()
	s := blueprintOwner(t)
	unbound := BlueprintBinding{Repository: "shop", Checkout: "left"}
	if _, err := openTemp(t).BindBlueprint(ctx, unbound, 1); err == nil {
		t.Fatal("non-owner bound a checkout")
	}
	if _, err := s.PublishBlueprint(ctx, "elsewhere", 0, "edit", testDeclaration); err != nil {
		t.Fatal(err)
	}
	if _, err := s.BindBlueprint(ctx, unbound, 1); err == nil {
		t.Fatal("bound another repository's revision")
	}
	if _, err := s.PublishBlueprint(ctx, "shop", 0, "edit", testDeclaration); err != nil {
		t.Fatal(err)
	}
	bound, err := s.BindBlueprint(ctx, unbound, 1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.BindBlueprint(ctx, bound, 2); err == nil {
		t.Fatal("bound missing version")
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := s.BindBlueprint(canceled, bound, 1); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel: %v", err)
	}
	if _, err := s.DB().Exec(`INSERT INTO blueprint_revisions VALUES ('shop',2,1,'edit',?,?)`, testDeclaration, strings.Repeat("0", 64)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.BindBlueprint(ctx, bound, 2); err == nil {
		t.Fatal("bound corrupt revision")
	}
	if got, err := s.BlueprintBinding(ctx, "shop", "left"); err != nil || got != bound {
		t.Fatalf("failed operation changed binding: %+v %v", got, err)
	}
}
