package statebranch

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/sheathedsharp/option-berth/engine/internal/groups"
	"github.com/sheathedsharp/option-berth/engine/internal/state"
)

func TestObserveGroupFactsReportsUnknownOnUnreadableUnit(t *testing.T) {
	root := t.TempDir()
	mgr := NewManager(t.TempDir(), t.TempDir(), nil)
	path := filepath.Join(root, groups.ConfigName)
	group := state.Group{RootDir: &root, ConfigPath: &path, Services: []state.Service{{Name: "api", StateRefs: []string{"data"}}, {Name: "worker", StateRefs: []string{"data"}}}}
	check := func(want string) {
		t.Helper()
		got := ObserveGroupFacts(t.Context(), mgr, group)
		if len(got) != 1 || got[0].Name != "data" || got[0].State != want {
			t.Fatalf("want %s: %+v", want, got)
		}
	}
	check("unknown")
	if err := os.WriteFile(path, []byte("name: demo\nstate:\n  - name: data\n    driver: fs\n    mode: ephemeral\nservices: []\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := groups.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	check("not_created")
	u, err := mgr.ForkUnit(t.Context(), root, cfg, ForkOptions{})
	if err != nil {
		t.Fatal(err)
	}
	check("ready")
	if err := os.WriteFile(filepath.Join(mgr.UnitDir(u.WorktreeID), unitMetaFile), []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	check("unknown")
	if err := mgr.saveUnit(u); err != nil {
		t.Fatal(err)
	}
	check("ready")
}
