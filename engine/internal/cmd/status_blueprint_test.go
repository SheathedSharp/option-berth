package cmd

import (
	"context"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/sheathedsharp/option-berth/engine/internal/blueprint"
	"github.com/sheathedsharp/option-berth/engine/internal/runtimesvc"
	"github.com/sheathedsharp/option-berth/engine/internal/runtimesvc/rpc"
	"github.com/sheathedsharp/option-berth/engine/internal/state"
	"github.com/sheathedsharp/option-berth/engine/internal/store"
)

func TestStatusBlueprintBinding(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	if err := exec.Command("git", "init", "-q", root).Run(); err != nil {
		t.Fatal(err)
	}
	t.Setenv("BERTH_DB", filepath.Join(t.TempDir(), "ledger.db"))
	target, err := blueprintTarget(ctx, root)
	if err != nil {
		t.Fatal(err)
	}
	db, err := store.OpenOwned(target.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if db != nil {
			db.Close()
		}
	})
	c, err := blueprint.Compile(root, []byte("services:\n  - name: api\n    cmd: ./run\n"))
	if err != nil {
		t.Fatal(err)
	}
	for i := int64(0); i < 2; i++ {
		if _, err := db.PublishBlueprint(ctx, target.Repository, i, "native", c.Declaration); err != nil {
			t.Fatal(err)
		}
	}
	pin, err := db.BlueprintBinding(ctx, target.Repository, target.Checkout)
	if err != nil {
		t.Fatal(err)
	}
	bind := func(revision int64) {
		t.Helper()
		if db == nil {
			db, err = store.OpenOwned(target.DBPath)
			if err != nil {
				t.Fatal(err)
			}
		}
		pin, err = db.BindBlueprint(ctx, pin, revision)
		if err != nil {
			t.Fatal(err)
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
		db = nil
	}
	bind(1)
	info, err := readBlueprint(ctx, target, true)
	if err != nil {
		t.Fatal(err)
	}
	path := runtimesvc.BlueprintOrigin(target, info)
	pid, id := 301, "exact"
	g := state.Group{Name: "project", ConfigPath: &path, Services: []state.Service{{Name: "api", RunID: &id, PID: &pid, Running: true}}}
	run := rpc.RunRecord{ID: id, PID: pid, Name: "api", Group: g.Name, ConfigPath: path, Status: "running"}
	check := func(record rpc.RunRecord, want string) {
		t.Helper()
		annotateBlueprintRuns(ctx, root, true, &g, []rpc.RunRecord{record})
		got := g.Services[0].Blueprint
		if got == nil || got.Status != want || got.Generation != pin.Generation || got.Revision != pin.Revision {
			t.Fatalf("comparison = %+v, want %s at %+v", got, want, pin)
		}
	}
	db, err = store.OpenOwned(target.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	annotateBlueprintRuns(ctx, root, true, &g, []rpc.RunRecord{run})
	if got := g.Services[0].Blueprint; got == nil || got.Status != state.BlueprintUnknown {
		t.Fatalf("offline reader trusted locked store: %+v", got)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db = nil
	check(run, state.BlueprintCurrent)
	other := run
	other.ID = "other"
	check(other, state.BlueprintUnknown)
	other = run
	other.ConfigPath = ""
	check(other, state.BlueprintUnknown)
	other = run
	other.PID++
	check(other, state.BlueprintUnknown)
	other = run
	other.Status = "exited"
	check(other, state.BlueprintUnknown)
	other = run
	foreign := target
	foreign.Checkout += "another"
	other.ConfigPath = runtimesvc.BlueprintOrigin(foreign, info)
	check(other, state.BlueprintDifferent)
	bind(2)
	check(run, state.BlueprintDifferent)
	bind(1)
	check(run, state.BlueprintDifferent)
	if got := g.Services[0].Blueprint; got.RunRevision != 1 || got.RunGeneration != 1 || got.Generation != 3 {
		t.Fatalf("lost binding history: %+v", got)
	}
	restored := state.Group{Name: g.Name}
	unmatched := annotateBlueprintRuns(ctx, root, true, &restored, []rpc.RunRecord{run})
	if len(unmatched) != 1 || unmatched[0].RunID != id || unmatched[0].Blueprint != *g.Services[0].Blueprint || len(restored.Services) != 0 {
		t.Fatalf("missing service row: %+v", unmatched)
	}
	annotateBlueprintRuns(ctx, t.TempDir(), true, &g, []rpc.RunRecord{run})
	if got := g.Services[0].Blueprint; got.Status != state.BlueprintUnknown || got.Generation != 0 {
		t.Fatalf("unreadable checkout inherited selection: %+v", got)
	}
	g.ConfigPath = nil
	run.ConfigPath = filepath.Join(root, "oberth.yaml")
	annotateBlueprintRuns(ctx, root, true, &g, []rpc.RunRecord{run})
	if g.Services[0].Blueprint != nil {
		t.Fatal("ordinary file acquired a blueprint comparison")
	}
}
