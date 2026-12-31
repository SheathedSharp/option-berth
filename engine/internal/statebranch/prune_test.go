package statebranch

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/sheathedsharp/option-berth/engine/internal/groups"
)

func pruneFixture(t *testing.T) (*Manager, UnitRecord) {
	t.Helper()
	root := t.TempDir()
	wt := filepath.Join(root, "parent", "checkout")
	src := filepath.Join(root, "source")
	for _, path := range []string{wt, src} {
		if err := os.MkdirAll(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(src, "data"), []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	m := NewManager(filepath.Join(root, "branches"), filepath.Join(root, "bases"), nil)
	cfg := &groups.Config{Dir: wt, State: []groups.StateResource{{Name: "files", Driver: "fs", Source: groups.StateSource{DataDir: src}}}}
	u, err := m.ForkUnit(t.Context(), wt, cfg, ForkOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return m, u
}

func assertPruneData(t *testing.T, u UnitRecord) {
	t.Helper()
	r := u.Branches["files"]
	for _, dir := range []string{r.DataDir, r.BaseSnapshotDir} {
		if data, err := os.ReadFile(filepath.Join(dir, "data")); err != nil || string(data) != "keep" {
			t.Errorf("lost data under %s: %q, %v", dir, data, err)
		}
	}
}

func TestPruneRefusesIncompleteEvidence(t *testing.T) {
	for _, tc := range []string{"parent is file", "missing parent", "corrupt unit", "missing unit", "wrong id", "wrong owner", "dangling link", "foreign branch", "lost branch", "lost reference", "missing inventory", "wrong base owner"} {
		t.Run(tc, func(t *testing.T) {
			m, u := pruneFixture(t)
			wt := u.WorktreeRoot
			dir := m.UnitDir(u.WorktreeID)
			if err := os.Remove(wt); err != nil {
				t.Fatal(err)
			}
			var err error
			switch tc {
			case "parent is file", "missing parent":
				if err = os.Remove(filepath.Dir(wt)); err != nil {
					t.Fatal(err)
				}
				if tc == "parent is file" {
					err = os.WriteFile(filepath.Dir(wt), nil, 0o600)
				}
			case "corrupt unit":
				err = os.WriteFile(filepath.Join(dir, unitMetaFile), []byte("{"), 0o600)
			case "missing unit":
				err = os.Remove(filepath.Join(dir, unitMetaFile))
			case "wrong id":
				altered := u
				altered.WorktreeID = "wt_someoneelse"
				data, e := json.Marshal(altered)
				if e != nil {
					t.Fatal(e)
				}
				err = os.WriteFile(filepath.Join(dir, unitMetaFile), data, 0o600)
			case "wrong owner":
				err = WriteOwnerMarker(dir, OwnerMarker{WorktreeID: "wt_other", Worktree: wt})
			case "dangling link":
				if err = os.Symlink("unavailable", wt); err != nil {
					t.Skip(err)
				}
			case "missing inventory":
				err = os.Rename(m.BranchesRoot, m.BranchesRoot+"-offline")
				defer func() {
					if e := os.Rename(m.BranchesRoot+"-offline", m.BranchesRoot); e != nil {
						t.Error(e)
					}
				}()
			case "wrong base owner":
				err = WriteOwnerMarker(filepath.Dir(u.Branches["files"].BaseSnapshotDir), OwnerMarker{WorktreeID: "other"})
			case "lost branch":
				copy := u
				copy.Branches = map[string]BranchRecord{}
				err = m.saveUnit(copy)
			case "lost reference":
				r := u.Branches["files"]
				r.BaseSnapshotID = ""
				u.Branches["files"] = r
				err = m.saveUnit(u)
			case "foreign branch":
				r := u.Branches["files"]
				r.WorktreeID = "wt_other"
				u.Branches["files"] = r
				err = m.saveUnit(u)
			}
			if err != nil {
				t.Fatal(err)
			}
			for _, dry := range []bool{true, false} {
				if rep, err := m.PruneGone(t.Context(), dry); err == nil || len(rep.Items) != 0 {
					t.Errorf("dry=%v: expected refusal, got %+v, %v", dry, rep, err)
				}
				if tc != "missing inventory" {
					assertPruneData(t, u)
				} else if _, err := os.Stat(u.Branches["files"].BaseSnapshotDir); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

type pausedFork struct {
	*FSDriver
	ready   chan string
	release chan struct{}
}

func (f *pausedFork) Fork(ctx context.Context, req ForkRequest) (ForkResult, error) {
	result, err := f.FSDriver.Fork(ctx, req)
	if err == nil {
		f.ready <- result.Record.BaseSnapshotDir
		<-f.release
	}
	return result, err
}

func TestPruneWaitsForPendingBaseReference(t *testing.T) {
	m, u := pruneFixture(t)
	f := &pausedFork{NewFSDriver(), make(chan string, 1), make(chan struct{})}
	m.Registry.Register(f)
	other := t.TempDir()
	cfg := &groups.Config{Dir: other, State: []groups.StateResource{{Name: "files", Driver: "fs", Source: groups.StateSource{DataDir: u.Branches["files"].DataDir}}}}
	done := make(chan error, 1)
	go func() {
		_, err := m.ForkUnit(t.Context(), other, cfg, ForkOptions{})
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatalf("expected pending fork, got %v", err)
	case dir := <-f.ready:
		defer func() {
			close(f.release)
			if err := <-done; err != nil {
				t.Error(err)
			}
		}()
		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		defer cancel()
		if _, err := m.PruneGone(ctx, false); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("expected cancellable wait, got %v", err)
		}
		if _, err := os.Stat(filepath.Join(dir, "data")); err != nil {
			t.Fatal(err)
		}
	}
}

type restoringDriver struct {
	*FSDriver
	restore string
}

func (f *restoringDriver) Destroy(ctx context.Context, req DestroyRequest) (DestroyResult, error) {
	if err := os.MkdirAll(f.restore, 0o700); err != nil {
		return DestroyResult{}, err
	}
	return f.FSDriver.Destroy(ctx, req)
}

func TestPruneRechecksRestoredCheckout(t *testing.T) {
	m, u := pruneFixture(t)
	other := t.TempDir()
	cfg := &groups.Config{Dir: other, State: []groups.StateResource{{Name: "files", Driver: "fs", Source: groups.StateSource{DataDir: u.Branches["files"].DataDir}}}}
	v, err := m.ForkUnit(t.Context(), other, cfg, ForkOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, wt := range []string{u.WorktreeRoot, v.WorktreeRoot} {
		if err := os.Remove(wt); err != nil {
			t.Fatal(err)
		}
	}
	// The first destroy restores the second checkout after the inventory scan.
	if u.WorktreeID > v.WorktreeID {
		u, v = v, u
	}
	m.Registry.Register(&restoringDriver{NewFSDriver(), v.WorktreeRoot})
	rep, err := m.PruneGone(t.Context(), false)
	if err != nil || rep.RemovedUnits != 1 || rep.ActiveUnitsKept != 1 {
		t.Errorf("got %+v, %v", rep, err)
	}
	assertPruneData(t, v)
}

type refusingDriver struct{ *FSDriver }

func (f *refusingDriver) Destroy(context.Context, DestroyRequest) (DestroyResult, error) {
	return DestroyResult{}, errors.New("provider unavailable")
}

func TestPrunePreservesFailedDestroyForRetry(t *testing.T) {
	m, u := pruneFixture(t)
	if err := os.Remove(u.WorktreeRoot); err != nil {
		t.Fatal(err)
	}
	m.Registry.Register(&refusingDriver{NewFSDriver()})
	if rep, err := m.PruneGone(t.Context(), false); err == nil || rep.RemovedUnits != 0 || rep.RemovedBases != 0 {
		t.Errorf("expected refusal, got %+v, %v", rep, err)
	}
	assertPruneData(t, u)
	m.Registry.Register(NewFSDriver())
	if rep, err := m.PruneGone(t.Context(), false); err != nil || rep.RemovedUnits != 1 || rep.RemovedBases != 1 {
		t.Errorf("retry: %+v, %v", rep, err)
	}
}

func TestPruneKeepsLiveSiblingBase(t *testing.T) {
	m, u := pruneFixture(t)
	wt := t.TempDir()
	cfg := &groups.Config{Dir: wt, State: []groups.StateResource{{Name: "files", Driver: "fs"}}}
	sibling, err := m.ForkUnit(t.Context(), wt, cfg, ForkOptions{From: u.WorktreeID})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(u.WorktreeRoot); err != nil {
		t.Fatal(err)
	}
	for _, dry := range []bool{true, false} {
		if rep, err := m.PruneGone(t.Context(), dry); err != nil || len(rep.Items) != 0 {
			t.Errorf("dry=%v: %+v, %v", dry, rep, err)
		}
		assertPruneData(t, sibling)
		assertPruneData(t, u)
	}
	if err := os.Remove(wt); err != nil {
		t.Fatal(err)
	}
	if rep, err := m.PruneGone(t.Context(), false); err != nil || rep.RemovedUnits != 2 {
		t.Errorf("all gone: %+v, %v", rep, err)
	}
}
