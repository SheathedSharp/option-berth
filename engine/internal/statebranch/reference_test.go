package statebranch

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/sheathedsharp/option-berth/engine/internal/groups"
)

func TestInventoryDistinguishesSiblingDataFromProvenance(t *testing.T) {
	m, source := pruneFixture(t)
	b := source.Branches["files"]
	for _, rec := range []BranchRecord{
		{Mode: ModeBranch, Compute: ComputeShared, StorageStrategy: StrategyLogicalDB, ForkedFrom: source.WorktreeID},
		{Mode: ModeEphemeral, ForkedFrom: source.WorktreeID},
		{Mode: ModeReadonly, StorageStrategy: StrategySharedReference, ForkedFrom: source.WorktreeID},
		{Mode: ModeBranch, StorageStrategy: StrategyExternal, BaseSnapshotID: "provider:opaque", ForkedFrom: source.WorktreeID},
		{Mode: ModeBranch, BaseSnapshotID: source.WorktreeID, BaseSnapshotDir: b.DataDir},
	} {
		child := UnitRecord{WorktreeID: "wt_child", Branches: map[string]BranchRecord{"files": rec}}
		if err := m.checkSiblingReferences([]UnitRecord{child, source}); err != nil {
			t.Fatalf("valid %s/%s: %v", rec.Mode, rec.StorageStrategy, err)
		}
		if rec.BaseSnapshotDir != "" && m.checkSiblingReferences([]UnitRecord{child}) == nil {
			t.Error("accepted missing physical source")
		}
	}
}

func TestInventoryRefusesConflictingSiblingEvidence(t *testing.T) {
	for _, scenario := range []string{"missing source ID", "wrong source ID", "wrong checkpoint", "wrong resource", "missing directory", "mismatched provenance", "lost pair"} {
		t.Run(scenario, func(t *testing.T) {
			m, source := pruneFixture(t)
			resource := []groups.StateResource{{Name: "files", Driver: "fs"}}
			cfg := &groups.Config{Dir: source.WorktreeRoot, State: resource}
			from := source.WorktreeID
			if scenario == "wrong checkpoint" {
				if _, _, err := m.CheckpointUnit(t.Context(), cfg.Dir, cfg, "seed"); err != nil {
					t.Fatal(err)
				}
				from += ":seed"
			}
			cfg.Dir = t.TempDir()
			child, err := m.ForkUnit(t.Context(), cfg.Dir, cfg, ForkOptions{From: from})
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(source.WorktreeRoot); err != nil {
				t.Fatal(err)
			}
			if report, err := m.PruneGone(t.Context(), true); err != nil || len(report.Items) != 0 {
				t.Fatalf("valid reference: %+v %v", report, err)
			}
			original := child.Branches["files"]
			r := original
			switch scenario {
			case "lost pair":
				r.BaseSnapshotID, r.BaseSnapshotDir = "", ""
			case "missing source ID":
				r.BaseSnapshotID = ""
			case "wrong source ID":
				r.BaseSnapshotID = "wt_other"
				r.ForkedFrom = r.BaseSnapshotID
			case "wrong checkpoint":
				r.BaseSnapshotID = source.WorktreeID + ":missing"
				r.ForkedFrom = r.BaseSnapshotID
			case "wrong resource":
				r.BaseSnapshotDir = filepath.Join(m.UnitDir(source.WorktreeID), "other", "data")
			case "missing directory":
				r.BaseSnapshotDir = ""
			case "mismatched provenance":
				r.ForkedFrom = "wt_other"
			}
			child.Branches["files"] = r
			if err := m.saveUnit(child); err != nil {
				t.Fatal(err)
			}
			if units, err := m.ListAllUnits(); err == nil || len(units) != 0 {
				t.Fatal("inventory published an inconsistent sibling reference")
			}
			for _, dry := range []bool{true, false} {
				if rep, err := m.PruneGone(t.Context(), dry); err == nil || len(rep.Items) != 0 {
					t.Errorf("dry=%v: accepted conflicting reference, removed %d units, error %v", dry, rep.RemovedUnits, err)
				}
			}
			assertPruneData(t, source)
			child.Branches["files"] = original
			assertPruneData(t, child)
			if err := m.saveUnit(child); err != nil {
				t.Fatal(err)
			}
			if rep, err := m.PruneGone(t.Context(), false); err != nil || len(rep.Items) != 0 {
				t.Fatalf("retry after repair: %+v, %v", rep, err)
			}
		})
	}
}
