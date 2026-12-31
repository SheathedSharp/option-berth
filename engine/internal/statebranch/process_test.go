package statebranch

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"testing"
	"time"
)

func TestBranchChild(t *testing.T) {
	if os.Getenv("OBERTH_STATE_TEST_CHILD") == "1" {
		_, _ = io.Copy(io.Discard, os.Stdin)
	}
}

func branchChild(t *testing.T) BranchRecord {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestBranchChild$")
	cmd.Env = append(os.Environ(), "OBERTH_STATE_TEST_CHILD=1")
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	t.Cleanup(func() {
		_ = in.Close()
		_ = cmd.Process.Kill()
		<-done
	})
	var rec BranchRecord
	if err := rec.recordProcess(t.Context(), cmd.Process.Pid); err != nil {
		t.Fatal(err)
	}
	return rec
}

func TestBranchProcessIdentity(t *testing.T) {
	rec := branchChild(t)
	raw, err := json.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}
	var saved BranchRecord
	if err := json.Unmarshal(raw, &saved); err != nil {
		t.Fatal(err)
	}
	if ok, err := saved.processRunning(nil); !ok || err != nil {
		t.Fatalf("round trip: live=%t err=%v", ok, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := saved.processRunning(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled check: %v", err)
	}
	for _, start := range []time.Time{{}, rec.ProcessStartedAt.Add(-time.Second)} {
		saved.ProcessStartedAt = start
		if ok, err := saved.processRunning(t.Context()); ok || err == nil {
			t.Fatalf("accepted start time %v", start)
		}
	}
	saved.clearProcess()
	if live, err := saved.processRunning(t.Context()); live || err != nil {
		t.Fatalf("cleared process: live=%t err=%v", live, err)
	}
}
