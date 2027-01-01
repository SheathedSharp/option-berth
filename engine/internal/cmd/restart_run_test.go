package cmd

import (
	"strings"
	"testing"

	"github.com/sheathedsharp/option-berth/engine/internal/runtimesvc"
	"github.com/sheathedsharp/option-berth/engine/internal/runtimesvc/rpc"
)

func TestBlueprintRunCannotBeReplayedAsAdHoc(t *testing.T) {
	path := runtimesvc.BlueprintOrigin(rpc.BlueprintTarget{Worktree: t.TempDir()}, rpc.BlueprintInfo{Revision: 1, Generation: 3})
	for _, status := range []string{"running", "exited"} {
		rec := rpc.RunRecord{ID: "bound", Name: "api", Group: "demo", Status: status,
			ConfigPath: path, Cmd: "private-command", Argv: []string{"./run"}}
		records := []rpc.RunRecord{rec}
		for _, selector := range []string{rec.ID, rec.Name} {
			if got, err := selectNamedRun(records, rec.Group, selector); err != nil || got.ID != rec.ID {
				t.Fatalf("lost exact-run selection: %+v %v", got, err)
			}
			got, err := selectReplayRun(records, rec.Group, selector)
			if err == nil || got.ID != "" {
				t.Fatalf("replay selected %+v", got)
			}
			code, msg, hint := describe(err)
			if code != "invalid_params" || !strings.Contains(hint, "blueprint show") || strings.Contains(msg+hint, rec.Cmd) {
				t.Fatalf("unexpected refusal: %s %s %s", code, msg, hint)
			}
		}
		if hint := adHocRestartHint(records, []string{rec.Name}, rec.Group); !strings.Contains(hint, "blueprint show") || strings.Contains(hint, rec.Cmd) {
			t.Fatalf("lossy fallback: %s", hint)
		}
		rec.ConfigPath = ""
		if got, err := selectReplayRun([]rpc.RunRecord{rec}, rec.Group, rec.ID); err != nil || got.ID != rec.ID {
			t.Fatalf("ad hoc replay: %+v %v", got, err)
		}
	}
}

func TestSelectNamedRunPrefersAnExactIDOverAName(t *testing.T) {
	records := []rpc.RunRecord{
		{ID: "run-1", Group: "demo", Name: "run-1", Status: "running"},
		{ID: "other", Group: "demo", Name: "web", Status: "running"},
	}
	rec, err := selectNamedRun(records, "demo", "run-1")
	if err != nil || rec.ID != "run-1" {
		t.Fatalf("select = %+v/%v, want the exact id", rec, err)
	}
}

func TestSelectNamedRunRejectsAnAmbiguousLiveName(t *testing.T) {
	records := []rpc.RunRecord{
		{ID: "run-1", Group: "demo", Name: "web", Status: "running"},
		{ID: "run-2", Group: "demo", Name: "web", Status: "running"},
	}
	_, err := selectNamedRun(records, "demo", "web")
	code, msg, hint := describe(err)
	if code != "ambiguous" || msg == "" || hint == "" {
		t.Fatalf("code=%q msg=%q hint=%q, want an ambiguous refusal with the ids", code, msg, hint)
	}
}

func TestSelectNamedRunFallsBackToTheNewestFinishedGeneration(t *testing.T) {
	records := []rpc.RunRecord{
		{ID: "old", Group: "demo", Name: "web", Status: "exited", StartedAt: "2026-11-16T08:00:00Z"},
		{ID: "new", Group: "demo", Name: "web", Status: "exited", StartedAt: "2026-11-16T09:00:00Z"},
	}
	rec, err := selectNamedRun(records, "demo", "web")
	if err != nil || rec.ID != "new" {
		t.Fatalf("select = %+v/%v, want the newest finished generation", rec, err)
	}
}

func TestSelectNamedRunScopesToTheGroup(t *testing.T) {
	records := []rpc.RunRecord{{ID: "elsewhere", Group: "other", Name: "web", Status: "running"}}
	_, err := selectNamedRun(records, "demo", "web")
	code, _, _ := describe(err)
	if code != "not_found" {
		t.Fatalf("code = %q, want not_found in this group", code)
	}
}
