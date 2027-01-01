package runsreg

import (
	"testing"
	"time"

	"github.com/sheathedsharp/option-berth/engine/internal/runs"
)

func TestRunProvenanceSurvivesRecoveryAndExit(t *testing.T) {
	t.Setenv("BERTH_HOME", t.TempDir())
	original := Record{
		ID: "api-1", PID: 424249, Group: "demo", Name: "api", ConfigPath: "/work/demo/oberth.yaml",
		StartID: "batch-1", Origin: "test-client", SpecHash: "spec-1", LogOffset: 71,
		StartedAt: time.Date(2026, 12, 1, 0, 0, 0, 734, time.UTC),
	}
	live := testRegistry(original.PID)
	live.Mirror = true
	live.Register(original)
	for i := 0; i < 2; i++ {
		restored := testRegistry(original.PID)
		restored.Mirror = true
		if n, err := restored.ImportLegacy(); err != nil || n != 1 {
			t.Fatalf("import %d: %d %v", i, n, err)
		}
		got, ok := restored.Lookup(original.PID)
		if !ok || !sameRun(got, original) || got.ConfigPath != original.ConfigPath || got.StartID != original.StartID ||
			got.Origin != original.Origin || got.SpecHash != original.SpecHash || got.LogOffset != original.LogOffset {
			t.Fatalf("lost run provenance on import %d: %+v", i, got)
		}
	}

	history := openExitStore(t)
	ended := testRegistry()
	ended.Mirror = true
	ended.SetHistoryStore(history)
	if n, err := ended.ImportLegacy(); err != nil || n != 0 {
		t.Fatalf("end: %d %v", n, err)
	}
	row, ok, err := history.RunExitByID(original.ID)
	if err != nil || !ok || row.ConfigPath != original.ConfigPath || row.StartID != original.StartID ||
		row.Origin != original.Origin || row.LogOffset != original.LogOffset {
		t.Fatalf("lost exit provenance: %+v, %v", row, err)
	}
}

func TestLegacyMirrorLeavesUnrecordedProvenanceUnknown(t *testing.T) {
	t.Setenv("BERTH_HOME", t.TempDir())
	entry := runs.Entry{ID: "legacy", PID: 424250, Tag: "api", Cwd: "/work/demo"}
	if err := runs.Add(entry); err != nil {
		t.Fatal(err)
	}
	reg := testRegistry(entry.PID)
	reg.Mirror = true
	if n, err := reg.ImportLegacy(); err != nil || n != 1 {
		t.Fatalf("import: %d %v", n, err)
	}
	got, _ := reg.Lookup(entry.PID)
	if got.ConfigPath != "" || got.StartID != "" || got.Origin != "" || got.Group != "api" {
		t.Fatalf("unexpected legacy provenance: %+v", got)
	}
}
