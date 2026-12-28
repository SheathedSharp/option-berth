package statebranch

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/sheathedsharp/option-berth/engine/internal/groups"
)

func TestSQLiteDriverForkCheckpointRewindDestroyLeavesMasterUntouched(t *testing.T) {
	srcDir := t.TempDir()
	srcDB := filepath.Join(srcDir, "dev.db")
	origBytes := []byte("SQLite format 3\x00initial-master-data")
	if err := os.WriteFile(srcDB, origBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(srcDB+"-wal", []byte("wal-v0"), 0o644); err != nil {
		t.Fatal(err)
	}

	mgr := NewManager(filepath.Join(t.TempDir(), "branches"), filepath.Join(t.TempDir(), "bases"), nil)
	cfg := &groups.Config{
		Name: "app",
		Dir:  srcDir,
		State: []groups.StateResource{
			{
				Name:   "maindb",
				Driver: "sqlite",
				Mode:   "branch",
				Source: groups.StateSource{DataDir: "dev.db"},
			},
		},
	}

	wtRoot := t.TempDir()
	unit, err := mgr.ForkUnit(context.Background(), wtRoot, cfg, ForkOptions{})
	if err != nil {
		t.Fatalf("ForkUnit(sqlite) failed: %v", err)
	}
	br := unit.Branches["maindb"]
	clonedPath := br.Bindings["path"]
	if clonedPath == "" || clonedPath == srcDB {
		t.Fatalf("expected isolated sqlite clone path, got %q", clonedPath)
	}
	got, err := os.ReadFile(clonedPath)
	if err != nil || string(got) != string(origBytes) {
		t.Fatalf("cloned sqlite mismatch: err=%v got=%q", err, string(got))
	}

	// Mutate branch copy and verify master file is 100% untouched.
	if err := os.WriteFile(clonedPath, []byte("mutated-v1"), 0o644); err != nil {
		t.Fatal(err)
	}
	masterAfter, _ := os.ReadFile(srcDB)
	if string(masterAfter) != string(origBytes) {
		t.Fatalf("master sqlite was mutated!")
	}

	// Checkpoint v1, mutate to v2, then rewind to v1.
	if _, _, err := mgr.CheckpointUnit(context.Background(), wtRoot, cfg, "v1"); err != nil {
		t.Fatalf("CheckpointUnit failed: %v", err)
	}
	if err := os.WriteFile(clonedPath, []byte("corrupted-v2"), 0o644); err != nil {
		t.Fatal(err)
	}
	rewound, err := mgr.RewindUnit(context.Background(), wtRoot, cfg, "v1")
	if err != nil {
		t.Fatalf("RewindUnit failed: %v", err)
	}
	restored, _ := os.ReadFile(rewound.Branches["maindb"].Bindings["path"])
	if string(restored) != "mutated-v1" {
		t.Fatalf("expected rewound sqlite content 'mutated-v1', got %q", string(restored))
	}

	if _, err := mgr.DestroyUnit(context.Background(), wtRoot, cfg); err != nil {
		t.Fatalf("DestroyUnit failed: %v", err)
	}
	if _, err := os.Stat(clonedPath); !os.IsNotExist(err) {
		t.Fatalf("expected cloned sqlite removed on destroy")
	}
}
