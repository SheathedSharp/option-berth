package workplace

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/sheathedsharp/option-berth/engine/internal/runtimesvc"
	"github.com/sheathedsharp/option-berth/engine/internal/runtimesvc/rpc"
	"github.com/sheathedsharp/option-berth/engine/internal/runtimesvc/runsreg"
	"github.com/sheathedsharp/option-berth/engine/internal/store"
)

// A run the CLI did not wait for — `oberth start -d` — is closed by the runtime service
// when it records how the run ended. Without this the block would say `running`
// for good, which is a record that outlives the truth.

func serveStore(t *testing.T, s *store.Store) {
	t.Helper()
	prev := runtime.Load()
	runtime.Store(&runtimesvc.HostContext{
		Store:  s,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	t.Cleanup(func() { runtime.Store(prev) })
}

func TestRunExitClosesTheBlockThatRecordedIt(t *testing.T) {
	s := testStore(t)
	serveStore(t, s)
	root := "/home/dev/code/demo"
	wp, err := Create(s, root, "default")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	started := time.Date(2026, 10, 28, 9, 0, 0, 0, time.UTC)
	if _, err := s.Workplaces().AppendBlock(store.BlockRow{
		ID: "b1", Workplace: wp.ID, Kind: "shell", Source: "engine",
		Input: "npm test", Status: "running", RunID: "run-1", PID: 42, StartedAt: started,
	}); err != nil {
		t.Fatalf("AppendBlock: %v", err)
	}

	runtimesvc.NotifyRunExit(runtimesvc.RunExit{
		RunID: "run-1", PID: 42, Code: 2, Reason: runsreg.ReasonCrashed,
		ExitedAt: started.Add(30 * time.Second),
	})

	blocks, err := s.Workplaces().Blocks(wp.ID, 0)
	if err != nil {
		t.Fatalf("Blocks: %v", err)
	}
	if len(blocks) != 1 {
		t.Fatalf("got %d blocks", len(blocks))
	}
	got := blocks[0]
	if got.Status != "failed" || got.ExitCode == nil || *got.ExitCode != 2 {
		t.Fatalf("the block was not closed with the run's outcome: %+v", got)
	}
	if got.EndedAt.IsZero() {
		t.Fatal("the closed block has no end time")
	}
	// What the start observation recorded is still there: closing a block adds
	// the outcome, it does not replace the record.
	if got.Input != "npm test" || got.RunID != "run-1" || got.PID != 42 {
		t.Fatalf("closing the block lost the run evidence: %+v", got)
	}
}

func TestRunExitIgnoresWhatItCannotAttribute(t *testing.T) {
	s := testStore(t)
	serveStore(t, s)
	root := "/home/dev/code/demo"
	wp, err := Create(s, root, "default")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	// A block with no run behind it, and a run with no block: neither is an
	// error, and neither may be closed by the other.
	if _, err := s.Workplaces().AppendBlock(store.BlockRow{
		ID: "reported", Workplace: wp.ID, Kind: "shell", Source: "reported", Status: "running",
	}); err != nil {
		t.Fatalf("AppendBlock: %v", err)
	}
	runtimesvc.NotifyRunExit(runtimesvc.RunExit{RunID: "", PID: 7, Code: 0, Reason: runsreg.ReasonExited})
	runtimesvc.NotifyRunExit(runtimesvc.RunExit{RunID: "run-unknown", PID: 8, Code: 0, Reason: runsreg.ReasonExited})

	blocks, err := s.Workplaces().Blocks(wp.ID, 0)
	if err != nil {
		t.Fatalf("Blocks: %v", err)
	}
	if len(blocks) != 1 || blocks[0].Status != "running" {
		t.Fatalf("a block with no run was closed: %+v", blocks)
	}
}

func TestRunExitWithNoRuntimeServiceIsIgnored(t *testing.T) {
	prev := runtime.Load()
	runtime.Store(nil)
	t.Cleanup(func() { runtime.Store(prev) })
	// The hook runs on the reaper's path, where there is no error to return to:
	// an exit arriving with no store behind it must do nothing at all.
	runtimesvc.NotifyRunExit(runtimesvc.RunExit{RunID: "run-1", Code: 0, Reason: runsreg.ReasonExited})
}

func TestRecordClosesBlockWhenRunAlreadyExited(t *testing.T) {
	s := testStore(t)
	root := t.TempDir()
	started := time.Date(2026, 12, 20, 5, 0, 0, 0, time.UTC)
	exitedAt := started.Add(3 * time.Millisecond)

	// Simulate a fast detached run exiting before workplace.record arrives.
	if err := s.AppendRunExit(store.RunExitRow{
		ID:        "run-fast",
		PID:       77,
		Group:     "demo",
		Name:      "echo",
		Cmd:       "/bin/echo hello",
		StartedAt: started,
		Code:      0,
		Reason:    runsreg.ReasonExited,
		ExitedAt:  exitedAt,
	}); err != nil {
		t.Fatalf("AppendRunExit: %v", err)
	}

	rawParams, err := json.Marshal(rpc.WorkplaceRecordParams{
		Worktree: root,
		Block: rpc.WorkplaceBlockInput{
			ID:        "blk-fast",
			Kind:      string(KindShell),
			Source:    string(SourceEngine),
			Input:     "/bin/echo hello",
			Status:    string(StatusRunning),
			RunID:     "run-fast",
			PID:       77,
			StartedAt: started.Format(time.RFC3339),
		},
	})
	if err != nil {
		t.Fatalf("marshal params: %v", err)
	}
	resAny, err := handleRecord(context.Background(), &runtimesvc.Request{
		HostContext: &runtimesvc.HostContext{Store: s},
		Params:      rawParams,
	})
	if err != nil {
		t.Fatalf("handleRecord: %v", err)
	}
	res, ok := resAny.(rpc.WorkplaceRecordResult)
	if !ok {
		t.Fatalf("unexpected result type %T", resAny)
	}
	if res.Block.Status != string(StatusCompleted) {
		t.Fatalf("returned block status = %q, want %q", res.Block.Status, StatusCompleted)
	}
	if res.Block.ExitCode == nil || *res.Block.ExitCode != 0 {
		t.Fatalf("returned block exit_code = %v, want 0", res.Block.ExitCode)
	}
	if res.Block.EndedAt == "" {
		t.Fatal("returned block ended_at is empty")
	}

	blocks, err := s.Workplaces().Blocks(res.Workplace.ID, 0)
	if err != nil {
		t.Fatalf("Blocks: %v", err)
	}
	if len(blocks) != 1 || blocks[0].Status != string(StatusCompleted) || blocks[0].ExitCode == nil || *blocks[0].ExitCode != 0 {
		t.Fatalf("persisted block was not reconciled to completed: %+v", blocks)
	}
}
