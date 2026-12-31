package statebranch

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/sheathedsharp/option-berth/engine/internal/groups"
)

func TestReplacementCheckoutCannotControlStoredUnit(t *testing.T) {
	m, u := pruneFixture(t)
	root := u.WorktreeRoot
	cfg := &groups.Config{Dir: root, State: []groups.StateResource{{Name: "files", Driver: "fs", Source: groups.StateSource{DataDir: u.Branches["files"].BaseSnapshotDir}}}}
	if err := os.WriteFile(filepath.Join(root, "edit"), []byte("ordinary change"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := m.ForkUnit(t.Context(), root, cfg, ForkOptions{}); err != nil {
		t.Fatalf("ordinary edit: %v", err)
	}
	if err := os.Rename(root, root+".original"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	if groups.WorktreeToken(root) != u.WorktreeID {
		t.Fatal("public path token changed")
	}
	ctx := t.Context()
	if _, err := m.ForkUnit(ctx, root, cfg, ForkOptions{ForceRecreate: true}); err == nil {
		t.Error("replacement overwrote original ownership")
	}
	if _, err := m.SuspendUnit(ctx, u.WorktreeID, nil); err == nil {
		t.Error("suspended via path token")
	}
	if _, _, err := m.CheckpointUnit(ctx, root, cfg, "x"); err == nil {
		t.Error("checkpointed foreign checkout")
	}
	if _, err := m.RewindUnit(ctx, root, cfg, "base"); err == nil {
		t.Error("rewound foreign checkout")
	}
	if _, err := m.DestroyUnit(ctx, root, cfg); err == nil {
		t.Error("destroyed via path")
	}
	if _, err := m.DestroyUnit(ctx, u.WorktreeID, nil); err == nil {
		t.Error("destroyed via token")
	}
	assertPruneData(t, u)
	if err := os.Remove(root); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(root+".original", root); err != nil {
		t.Fatal(err)
	}
	if _, err := m.DestroyUnit(ctx, root, cfg); err != nil {
		t.Fatalf("original checkout refused: %v", err)
	}
}

func TestForkPreservesUnverifiableCheckoutMarker(t *testing.T) {
	for _, missing := range []bool{false, true} {
		m, u := pruneFixture(t)
		dir := m.UnitDir(u.WorktreeID)
		marker, err := VerifyOwnerMarker(dir)
		if err != nil {
			t.Fatal(err)
		}
		marker.CheckoutID = ""
		if err := WriteOwnerMarker(dir, marker); err != nil {
			t.Fatal(err)
		}
		if missing {
			if err := os.Remove(filepath.Join(dir, OwnerMarkerFile)); err != nil {
				t.Fatal(err)
			}
		}
		cfg := &groups.Config{Dir: u.WorktreeRoot, State: []groups.StateResource{{Name: "files", Driver: "fs"}}}
		if _, err := m.ForkUnit(t.Context(), cfg.Dir, cfg, ForkOptions{}); err == nil {
			t.Fatal("adopted unverifiable checkout")
		}
		if _, err := m.DestroyUnit(t.Context(), u.WorktreeID, nil); err == nil {
			t.Fatal("destroyed unverifiable checkout")
		}
		got, err := VerifyOwnerMarker(dir)
		if missing && err == nil || !missing && (err != nil || got.CheckoutID != "") {
			t.Fatalf("fork rewrote ownership marker: %+v err=%v", got, err)
		}
		assertPruneData(t, u)
	}
}

func TestPruneStopsWhenCheckoutReappearsBetweenResources(t *testing.T) {
	m, cfg, u := rewindFixture(t)
	if err := os.Remove(cfg.Dir); err != nil {
		t.Fatal(err)
	}
	m.Registry.Register(&restoringDriver{NewFSDriver(), cfg.Dir})
	if report, err := m.PruneGone(t.Context(), false); err == nil || report.RemovedUnits != 0 {
		t.Fatalf("ignored recreated checkout: %+v, %v", report, err)
	}
	remaining, err := m.inspectUnit(u.WorktreeID)
	if err != nil {
		t.Fatal(err)
	}
	if len(remaining.Branches) != 1 || !remaining.Exists {
		t.Fatalf("want one retained resource, got %+v", remaining)
	}
	assertOldUnit(t, m, remaining)
	if _, err := m.DestroyUnit(t.Context(), cfg.Dir, cfg); err == nil {
		t.Fatal("replacement gained authority over remaining branch")
	}
}

func TestOwnedRemovalViaAliasedParentIsIdempotent(t *testing.T) {
	root := t.TempDir()
	real := filepath.Join(root, "real")
	alias := filepath.Join(root, "alias")
	if err := os.Mkdir(real, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(real, alias); err != nil {
		t.Skipf("symlink required: %v", err)
	}
	dir := filepath.Join(alias, "branch")
	if err := WriteOwnerMarker(dir, OwnerMarker{WorktreeID: "wt_test"}); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(real, "other")
	if err := os.Symlink(dir, link); err != nil {
		t.Fatal(err)
	}
	if err := SafeRemoveOwnedDir(alias, link); err == nil {
		t.Fatal("followed a leaf symlink to a different branch")
	}
	if _, err := os.Stat(dir); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err := SafeRemoveOwnedDir(alias, dir); err != nil {
			t.Fatalf("attempt %d: %v", i+1, err)
		}
	}
	if err := SafeRemoveOwnedDir(alias, filepath.Join(root, "unrelated")); err == nil {
		t.Fatal("accepted an outside target")
	}
}
