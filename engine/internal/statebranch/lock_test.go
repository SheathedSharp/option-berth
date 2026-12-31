package statebranch

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/sheathedsharp/option-berth/engine/internal/groups"
)

// TestStatebranchLockHelperProcess is invoked as a separate OS process by
// TestCrossProcessUnitLockContentionAndCancel to hold an OS advisory lock on
// the target lock path until its stdin closes.
func TestStatebranchLockHelperProcess(t *testing.T) {
	lockPath := os.Getenv("OBERTH_TEST_HOLD_LOCK")
	if lockPath == "" {
		return
	}
	lk, err := acquireFileLock(context.Background(), lockPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "helper acquire lock failed: %v\n", err)
		os.Exit(2)
	}
	defer lk.Release()

	// Signal readiness to parent process.
	fmt.Println("LOCKED")
	// Block until parent closes stdin.
	_, _ = bufio.NewReader(os.Stdin).ReadBytes('\n')
}

func TestCrossProcessUnitLockContentionAndCancel(t *testing.T) {
	tmp := t.TempDir()
	mgr := NewManager(filepath.Join(tmp, "branches"), filepath.Join(tmp, "bases"), nil)
	lockPath := mgr.unitLockPath("wt_crossproc01")

	cmd := exec.Command(os.Args[0], "-test.run=^TestStatebranchLockHelperProcess$")
	cmd.Env = append(os.Environ(), "OBERTH_TEST_HOLD_LOCK="+lockPath)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start lock helper: %v", err)
	}
	t.Cleanup(func() {
		_ = stdin.Close()
		_ = cmd.Wait()
	})

	line, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil || line != "LOCKED\n" {
		t.Fatalf("helper readiness line = %q (err=%v), want LOCKED", line, err)
	}

	// While child process holds OS lock, parent acquire must honor ctx deadline
	// rather than blocking forever.
	ctx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
	defer cancel()
	if lk, err := mgr.lockUnit(ctx, "wt_crossproc01"); err == nil {
		lk.Release()
		t.Fatal("acquired lock while another OS process still held it")
	} else if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("lock error = %v, want context.DeadlineExceeded", err)
	}

	// Release child process lock and verify parent acquires cleanly.
	_ = stdin.Close()
	if err := cmd.Wait(); err != nil {
		t.Fatalf("helper exit error: %v", err)
	}

	ctx2, cancel2 := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel2()
	lk, err := mgr.lockUnit(ctx2, "wt_crossproc01")
	if err != nil {
		t.Fatalf("acquire lock after child exit: %v", err)
	}
	lk.Release()
}

func TestConcurrentCheckpointsAndSuspendIdlePreserveUnitJSON(t *testing.T) {
	tmp := t.TempDir()
	master := filepath.Join(tmp, "master")
	wt := filepath.Join(tmp, "wt-concurrent")
	if err := os.MkdirAll(master, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(wt, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(master, "seed.txt"), []byte("v0"), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := &groups.Config{
		Name: "conc",
		Dir:  wt,
		State: []groups.StateResource{
			{
				Name:   "data",
				Driver: "fs",
				Mode:   groups.StateModeBranch,
				Source: groups.StateSource{DataDir: master},
			},
		},
	}

	mgr := NewManager(filepath.Join(tmp, "branches"), filepath.Join(tmp, "bases"), nil)
	ctx := context.Background()
	if _, err := mgr.ForkUnit(ctx, wt, cfg, ForkOptions{}); err != nil {
		t.Fatalf("initial ForkUnit: %v", err)
	}

	const workers = 6
	var wg sync.WaitGroup
	errCh := make(chan error, workers*2)
	for i := 0; i < workers; i++ {
		i := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			label := fmt.Sprintf("cp-%d", i)
			if _, _, err := mgr.CheckpointUnit(ctx, wt, cfg, label); err != nil {
				errCh <- fmt.Errorf("checkpoint %s: %w", label, err)
			}
		}()
	}
	// Run concurrent ForkUnit (re-entry) and SuspendIdle passes alongside checkpoints.
	for i := 0; i < 3; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := mgr.ForkUnit(ctx, wt, cfg, ForkOptions{}); err != nil {
				errCh <- fmt.Errorf("concurrent ForkUnit: %w", err)
			}
			if _, err := mgr.SuspendIdle(ctx, time.Now().UTC().Add(time.Hour), time.Minute, noConsumers); err != nil {
				errCh <- fmt.Errorf("concurrent SuspendIdle: %w", err)
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Error(err)
	}

	unit, err := mgr.StatusUnit(ctx, wt, cfg)
	if err != nil {
		t.Fatalf("StatusUnit after concurrency: %v", err)
	}
	br := unit.Branches["data"]
	if len(br.Checkpoints) != workers {
		t.Fatalf("checkpoints recorded = %d, want %d (lost update on unit.json!)", len(br.Checkpoints), workers)
	}
}

func TestSuspendUnitByIdentityAndDestroyReFork(t *testing.T) {
	tmp := t.TempDir()
	wt := filepath.Join(tmp, "wt-id")
	if err := os.MkdirAll(wt, 0o700); err != nil {
		t.Fatal(err)
	}

	// Custom in-memory Suspender provider so we test SuspendUnit via `wt_...`
	// identity directly without spawning external DB servers.
	reg := NewRegistry()
	prov := &fakeSuspendProvider{}
	reg.Register(prov)

	mgr := NewManager(filepath.Join(tmp, "branches"), filepath.Join(tmp, "bases"), reg)
	cfg := &groups.Config{
		Name: "id-test",
		Dir:  wt,
		State: []groups.StateResource{
			{
				Name:    "db",
				Driver:  "fake-susp",
				Mode:    groups.StateModeBranch,
				Compute: groups.StateComputeDedicated,
			},
		},
	}

	ctx := context.Background()
	unit, err := mgr.ForkUnit(ctx, wt, cfg, ForkOptions{})
	if err != nil {
		t.Fatalf("ForkUnit: %v", err)
	}
	if unit.Branches["db"].State != StateRunning {
		t.Fatalf("state after fork = %s, want running", unit.Branches["db"].State)
	}

	// Suspend by wt_... identity (regression test: previously hashed wt_... as path).
	suspended, err := mgr.SuspendUnit(ctx, unit.WorktreeID, nil)
	if err != nil {
		t.Fatalf("SuspendUnit by identity: %v", err)
	}
	if suspended.Branches["db"].State != StateSuspended {
		t.Fatalf("state after SuspendUnit(wt_id) = %s, want suspended", suspended.Branches["db"].State)
	}
	if prov.suspendCalls != 1 {
		t.Fatalf("suspendCalls = %d, want 1", prov.suspendCalls)
	}

	// DestroyUnit removes unitDir while keeping lock inode outside unitDir,
	// allowing an immediate clean re-fork.
	if _, err := mgr.DestroyUnit(ctx, unit.WorktreeID, cfg); err != nil {
		t.Fatalf("DestroyUnit: %v", err)
	}
	if _, err := os.Stat(mgr.UnitDir(unit.WorktreeID)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unitDir still exists after DestroyUnit: err=%v", err)
	}
	reforked, err := mgr.ForkUnit(ctx, wt, cfg, ForkOptions{})
	if err != nil {
		t.Fatalf("ForkUnit after DestroyUnit: %v", err)
	}
	if reforked.Branches["db"].State != StateRunning {
		t.Fatalf("state after re-fork = %s, want running", reforked.Branches["db"].State)
	}
}

func TestSuspendUnitFastPathLeavesNoLockOnStatelessWorktree(t *testing.T) {
	tmp := t.TempDir()
	mgr := NewManager(filepath.Join(tmp, "branches"), filepath.Join(tmp, "bases"), nil)
	if _, err := mgr.SuspendUnit(context.Background(), filepath.Join(tmp, "no-state-wt"), nil); err != nil {
		t.Fatalf("SuspendUnit stateless: %v", err)
	}
	if _, err := os.Stat(filepath.Join(tmp, "branches", ".locks")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stateless SuspendUnit unexpectedly created .locks dir: err=%v", err)
	}
}

func TestBasePoolEnsureCtxHonorsLockAndSerializesPopulate(t *testing.T) {
	tmp := t.TempDir()
	pool := NewBasePool(filepath.Join(tmp, "bases"))

	var mu sync.Mutex
	populateCalls := 0
	const callers = 6
	var wg sync.WaitGroup
	errCh := make(chan error, callers)
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, dataDir, err := pool.EnsureCtx(context.Background(), "fs", "same-source", false, func(target string) (StorageStrategy, error) {
				mu.Lock()
				populateCalls++
				mu.Unlock()
				time.Sleep(15 * time.Millisecond)
				if err := os.WriteFile(filepath.Join(target, "a.txt"), []byte("ok"), 0o600); err != nil {
					return "", err
				}
				return StrategyRegularCopy, nil
			})
			if err != nil {
				errCh <- err
				return
			}
			if _, err := os.Stat(filepath.Join(dataDir, "a.txt")); err != nil {
				errCh <- fmt.Errorf("missing file in golden base: %w", err)
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Error(err)
	}
	if populateCalls != 1 {
		t.Fatalf("populateCalls = %d, want 1 (pool lock should serialize cold populate)", populateCalls)
	}
}

type fakeSuspendProvider struct {
	mu           sync.Mutex
	suspendCalls int
}

func (f *fakeSuspendProvider) Name() string { return "fake-susp" }
func (f *fakeSuspendProvider) Capabilities() Capabilities {
	return Capabilities{Suspend: true}
}
func (f *fakeSuspendProvider) Snapshot(_ context.Context, req SnapshotRequest) (SnapshotResult, error) {
	return SnapshotResult{Path: req.TargetDir, Strategy: StrategyNone}, nil
}
func (f *fakeSuspendProvider) Fork(_ context.Context, req ForkRequest) (ForkResult, error) {
	return ForkResult{Record: BranchRecord{
		WorktreeID:      req.WorktreeID,
		WorktreeRoot:    req.WorktreeRoot,
		Resource:        req.Resource.Name,
		Driver:          f.Name(),
		Mode:            ModeBranch,
		Compute:         ComputeDedicated,
		State:           StateRunning,
		StorageStrategy: StrategyNone,
		BranchDir:       req.BranchDir,
		PID:             os.Getpid(),
	}}, nil
}
func (f *fakeSuspendProvider) Status(_ context.Context, req StatusRequest) (StatusResult, error) {
	return StatusResult{Record: req.Record}, nil
}
func (f *fakeSuspendProvider) Rewind(_ context.Context, req RewindRequest) (RewindResult, error) {
	return RewindResult{Record: req.Record}, nil
}
func (f *fakeSuspendProvider) Destroy(_ context.Context, _ DestroyRequest) (DestroyResult, error) {
	return DestroyResult{Destroyed: true}, nil
}
func (f *fakeSuspendProvider) Suspend(_ context.Context, req SuspendRequest) (BranchRecord, error) {
	f.mu.Lock()
	f.suspendCalls++
	f.mu.Unlock()
	rec := req.Record
	rec.PID = 0
	rec.State = StateSuspended
	return rec, nil
}
func (f *fakeSuspendProvider) Wake(_ context.Context, req SuspendRequest) (BranchRecord, error) {
	rec := req.Record
	rec.PID = os.Getpid()
	rec.State = StateRunning
	return rec, nil
}

// An in-flight reader can still hold the previous inode when fork publishes
// a new marker. A hard link makes that reader deterministic across platforms.
func TestOwnerMarkerReplacementPreservesPreviousInode(t *testing.T) {
	dir, previous := t.TempDir(), t.TempDir()
	first := OwnerMarker{WorktreeID: "wt_example", CreatedAt: time.Now().UTC()}
	if err := WriteOwnerMarker(dir, first); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(filepath.Join(dir, OwnerMarkerFile), filepath.Join(previous, OwnerMarkerFile)); err != nil {
		t.Fatal(err)
	}
	next := first
	next.CreatedAt = first.CreatedAt.Add(time.Hour)
	if err := WriteOwnerMarker(dir, next); err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]OwnerMarker{previous: first, dir: next} {
		got, err := VerifyOwnerMarker(path)
		if err != nil || got.WorktreeID != want.WorktreeID || !got.CreatedAt.Equal(want.CreatedAt) {
			t.Fatalf("read %s: got %+v, err %v; want %+v", path, got, err, want)
		}
	}
}

func noConsumers(context.Context, string, string) (bool, error) { return false, nil }

func TestIdleBudgetPriorityAndManagedActivity(t *testing.T) {
	mgr := NewManager(t.TempDir(), t.TempDir(), nil)
	mgr.Registry.Register(&fakeSuspendProvider{})
	root := t.TempDir()
	cfg := &groups.Config{Dir: root, State: []groups.StateResource{{Name: "db", Driver: "fake-susp", Budget: &groups.StateBudget{IdleSuspend: "2m"}}}}
	u, err := mgr.ForkUnit(t.Context(), root, cfg, ForkOptions{})
	if err != nil {
		t.Fatal(err)
	}
	u, err = mgr.ForkUnit(t.Context(), root, cfg, ForkOptions{})
	if err != nil {
		t.Fatal(err)
	}
	rec := u.Branches["db"]
	start := rec.LastActiveAt
	if _, due := idleDue(rec, start.Add(time.Minute), time.Second); due {
		t.Fatal("host budget overrode resource")
	}
	active := func(_ context.Context, id, resource string) (bool, error) {
		return id == u.WorktreeID && resource == "db", nil
	}
	rep, err := mgr.SuspendIdle(t.Context(), start.Add(2*time.Minute), 0, active)
	if err != nil || len(rep.Items) != 1 || rep.Items[0].Error != "" || rep.Items[0].Suspended {
		t.Fatalf("active: %+v %v", rep, err)
	}
	rep, err = mgr.SuspendIdle(t.Context(), start.Add(3*time.Minute), 0, noConsumers)
	if err != nil || len(rep.Items) != 0 {
		t.Fatalf("grace: %+v %v", rep, err)
	}
	cfg.State[0].Budget = nil
	u, err = mgr.ForkUnit(t.Context(), root, cfg, ForkOptions{})
	if err != nil {
		t.Fatal(err)
	}
	rec = u.Branches["db"]
	if _, due := idleDue(rec, start.Add(time.Hour), time.Minute); !due || rec.IdleSuspend != "" {
		t.Fatal("removed budget did not revert to host")
	}
	if _, due := idleDue(rec, start.Add(time.Hour), 0); due {
		t.Fatal("disabled host budget")
	}
}
