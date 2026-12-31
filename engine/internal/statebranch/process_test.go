package statebranch

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/sheathedsharp/option-berth/engine/internal/groups"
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

func TestRedisStopsOnlyRecordedChild(t *testing.T) {
	rec := branchChild(t)
	driver := NewRedisDriver()
	for _, start := range []time.Time{{}, rec.ProcessStartedAt.Add(-time.Second)} {
		stale := rec
		stale.ProcessStartedAt = start
		if _, err := driver.Suspend(t.Context(), SuspendRequest{Record: stale}); err == nil {
			t.Fatal("suspended unverified process")
		}
		if _, err := driver.Destroy(t.Context(), DestroyRequest{Record: stale}); err == nil {
			t.Fatal("destroyed unverified process")
		}
		if !IsProcessAlive(rec.PID) {
			t.Fatal("signaled unverified child")
		}
	}
	stopped, err := driver.Suspend(t.Context(), SuspendRequest{Record: rec})
	if err != nil || stopped.State != StateSuspended || stopped.PID != 0 || !stopped.ProcessStartedAt.IsZero() || IsProcessAlive(rec.PID) {
		t.Fatalf("suspend did not stop and clear the recorded child: %+v err=%v", stopped, err)
	}
	if _, err := driver.Destroy(t.Context(), DestroyRequest{Record: rec}); err != nil {
		t.Fatalf("retry after exit: %v", err)
	}
}

func TestPostgresRejectsUnverifiedStop(t *testing.T) {
	rec := branchChild(t)
	rec.DataDir = t.TempDir()
	path := filepath.Join(rec.DataDir, "postmaster.pid")
	driver := NewPostgresDriver()
	options := map[string]string{"pg_ctl_bin": filepath.Join(t.TempDir(), "missing-pg-ctl")}
	for _, value := range []string{"", "invalid", strconv.Itoa(rec.PID + 1), strconv.Itoa(rec.PID)} {
		if value != "" {
			if err := os.WriteFile(path, []byte(value+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		_, err := driver.stopPG(t.Context(), options, &rec)
		if err == nil || !IsProcessAlive(rec.PID) || rec.State != StateRunning {
			t.Fatalf("pidfile %q: stop changed the running process or record: %v", value, err)
		}
		if called := strings.Contains(err.Error(), "pg_ctl stop failed"); called != (value == strconv.Itoa(rec.PID)) {
			t.Fatalf("pidfile %q: unexpected pg_ctl invocation: %v", value, err)
		}
	}
	rec.ProcessStartedAt = time.Time{}
	if _, err := driver.Status(t.Context(), StatusRequest{Record: rec}); err == nil {
		t.Fatal("adopted postmaster.pid without launch evidence")
	}
}

func TestManagerKeepsUnverifiedBranch(t *testing.T) {
	for _, driver := range []string{"redis", "command"} {
		t.Run(driver, func(t *testing.T) {
			root := t.TempDir()
			mgr := NewManager(t.TempDir(), t.TempDir(), nil)
			mgr.Registry.Register(&fakeSuspendProvider{})
			cfg := &groups.Config{Dir: root, State: []groups.StateResource{{Name: "db", Driver: "fake-susp"}}}
			unit, err := mgr.ForkUnit(t.Context(), root, cfg, ForkOptions{})
			if err != nil {
				t.Fatal(err)
			}
			child := branchChild(t)
			rec := unit.Branches["db"]
			rec.PID = child.PID
			rec.ProcessStartedAt = child.ProcessStartedAt.Add(-time.Second)
			rec.Driver = driver
			rec.DataDir = rec.BranchDir
			rec.IdleSuspend = "1m"
			cfg.State[0].Driver = driver
			unit.Branches["db"] = rec
			if err := WriteOwnerMarker(rec.BranchDir, OwnerMarker{WorktreeID: unit.WorktreeID, Worktree: unit.WorktreeRoot, Resource: "db", Driver: driver}); err != nil {
				t.Fatal(err)
			}
			if err := mgr.saveUnit(unit); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(rec.DataDir, "sentinel")
			if err := os.WriteFile(path, []byte("keep"), 0600); err != nil {
				t.Fatal(err)
			}
			status, err := mgr.StatusUnit(t.Context(), root, cfg)
			if err != nil || status.Branches["db"].State != StateBroken {
				t.Fatalf("status=%+v err=%v", status, err)
			}
			for _, force := range []bool{false, true} {
				if _, err := mgr.ForkUnit(t.Context(), root, cfg, ForkOptions{ForceRecreate: force}); err == nil {
					t.Fatalf("reforked with force=%t", force)
				}
			}
			if _, err := mgr.SuspendUnit(t.Context(), root, cfg); err == nil {
				t.Fatal("suspend accepted")
			}
			report, err := mgr.SuspendIdle(t.Context(), time.Now().Add(time.Hour), 0, noConsumers)
			if err != nil || len(report.Items) != 1 || report.Items[0].Suspended || report.Items[0].Error == "" {
				t.Fatalf("idle=%+v err=%v", report, err)
			}
			if _, err := mgr.DestroyUnit(t.Context(), root, cfg); err == nil {
				t.Fatal("destroy accepted")
			}
			if data, err := os.ReadFile(path); err != nil || string(data) != "keep" || !IsProcessAlive(child.PID) {
				t.Fatalf("lost data or child: %v", err)
			}
		})
	}
}
