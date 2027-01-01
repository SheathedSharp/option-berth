package store

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
)

const testDeclaration = `{"services":[{"name":"api","cwd":"backend","cmd":"go run ."}]}`

func blueprintOwner(t *testing.T) *Store {
	t.Helper()
	s, err := OpenOwned(filepath.Join(t.TempDir(), "ledger.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func TestBlueprintConcurrentPublishAndReopen(t *testing.T) {
	ctx := t.Context()
	s := blueprintOwner(t)
	if _, ok, err := s.LatestBlueprint(ctx, "shop"); err != nil || ok {
		t.Fatalf("unexpected head: %v %v", ok, err)
	}
	first, err := s.PublishBlueprint(ctx, "shop", 0, "manifest", testDeclaration)
	if err != nil || first.Revision != 1 || first.Parent != 0 || first.Declaration != testDeclaration || first.Source != "manifest" || first.Repository != "shop" {
		t.Fatalf("first publication: %+v %v", first, err)
	}
	type publication struct {
		r   BlueprintRevision
		err error
	}
	start := make(chan struct{})
	results := make(chan publication, 2)
	for _, name := range []string{"worker", "web"} {
		go func() {
			<-start
			r, err := s.PublishBlueprint(ctx, "shop", first.Revision, "edit", strings.Replace(testDeclaration, "api", name, 1))
			results <- publication{r, err}
		}()
	}
	close(start)
	a, b := <-results, <-results
	if a.err != nil {
		a, b = b, a
	}
	if a.err != nil || !errors.Is(b.err, ErrBlueprintConflict) || b.r != (BlueprintRevision{}) {
		t.Fatalf("want one winner and one conflict: %+v %+v", a, b)
	}
	if a.r.Revision != 2 || a.r.Parent != first.Revision || a.r.SpecHash == first.SpecHash {
		t.Fatalf("winner: %+v", a.r)
	}
	other, err := s.PublishBlueprint(ctx, "other", 0, "import", testDeclaration)
	if err != nil || other.Revision != 1 || other.SpecHash != first.SpecHash {
		t.Fatalf("other repository: %+v %v", other, err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	ro, err := OpenReadOnly(s.DBPath())
	if err != nil {
		t.Fatal(err)
	}
	defer ro.Close()
	if got, ok, err := ro.LatestBlueprint(ctx, "shop"); err != nil || !ok || got != a.r {
		t.Fatalf("head: %+v %v %v", got, ok, err)
	}
	for _, want := range []BlueprintRevision{first, a.r, other} {
		got, ok, err := ro.BlueprintAt(ctx, want.Repository, want.Revision)
		if err != nil || !ok || got != want {
			t.Fatalf("exact read: %+v %v %v", got, ok, err)
		}
	}
	for _, n := range []int64{0, 3} {
		if _, ok, err := ro.BlueprintAt(ctx, "shop", n); err != nil || ok {
			t.Fatalf("missing revision %d: %v %v", n, ok, err)
		}
	}
	if _, err := ro.PublishBlueprint(ctx, "shop", 2, "edit", testDeclaration); err == nil {
		t.Fatal("read-only publication succeeded")
	}
}

func TestBlueprintPublicationFailuresLeaveHeadUnchanged(t *testing.T) {
	ctx := t.Context()
	if _, err := openTemp(t).PublishBlueprint(ctx, "shop", 0, "edit", testDeclaration); err == nil {
		t.Fatal("unowned publication succeeded")
	}
	s := blueprintOwner(t)
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := s.PublishBlueprint(canceled, "shop", 0, "edit", testDeclaration); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation: %v", err)
	}
	if _, err := s.PublishBlueprint(ctx, "shop", 1, "edit", testDeclaration); !errors.Is(err, ErrBlueprintConflict) {
		t.Fatalf("missing parent: %v", err)
	}
	first, err := s.PublishBlueprint(ctx, "shop", 0, "manifest", testDeclaration)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.PublishBlueprint(ctx, "shop", 0, "edit", testDeclaration); !errors.Is(err, ErrBlueprintConflict) {
		t.Fatalf("second root: %v", err)
	}
	for _, bad := range []string{"", "null", "[]", "{", "{}\x00trailing", "{\"cmd\":\"\xff\"}"} {
		if _, err := s.PublishBlueprint(ctx, "shop", 1, "edit", bad); err == nil || errors.Is(err, ErrBlueprintConflict) {
			t.Fatalf("invalid JSON object: %v", err)
		}
	}
	if _, err := s.DB().Exec(`CREATE TRIGGER reject_publish AFTER INSERT ON blueprint_revisions
 BEGIN SELECT RAISE(ABORT, 'injected write failure'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.PublishBlueprint(ctx, "shop", 1, "edit", testDeclaration); err == nil || !strings.Contains(err.Error(), "injected write failure") {
		t.Fatalf("write failure: %v", err)
	}
	if got, ok, err := s.LatestBlueprint(ctx, "shop"); err != nil || !ok || got != first {
		t.Fatalf("head after failure: %+v %v %v", got, ok, err)
	}
}

func TestBlueprintCorruptFingerprintIsNotMissing(t *testing.T) {
	s := blueprintOwner(t)
	if _, err := s.DB().Exec(`INSERT INTO blueprint_revisions VALUES ('shop',1,0,'edit',?,?)`, testDeclaration, strings.Repeat("a", 64)); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := s.LatestBlueprint(t.Context(), "shop"); err == nil || ok {
		t.Fatalf("corruption hidden: %v %v", ok, err)
	}
}
