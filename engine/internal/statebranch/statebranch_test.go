package statebranch

import (
	"bufio"
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sheathedsharp/option-berth/engine/internal/groups"
)

func TestCoWCloneAndDiffTrees(t *testing.T) {
	tmp := t.TempDir()
	src := filepath.Join(tmp, "master")
	dst := filepath.Join(tmp, "branch")

	if err := os.MkdirAll(filepath.Join(src, "nested"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "seed.txt"), []byte("hello master"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "nested", "data.bin"), []byte("0123456789"), 0o600); err != nil {
		t.Fatal(err)
	}

	rep, err := CloneTree(src, dst)
	if err != nil {
		t.Fatalf("CloneTree failed: %v", err)
	}
	if rep.Files != 2 || rep.Bytes != 22 {
		t.Fatalf("CloneReport = %+v, want files=2 bytes=22", rep)
	}
	if runtime.GOOS == "darwin" && rep.Strategy != StrategyAPFSClonefile && rep.Strategy != StrategyRegularCopy {
		t.Fatalf("unexpected darwin strategy: %q", rep.Strategy)
	}

	// Mutate branch without touching master.
	if err := os.WriteFile(filepath.Join(dst, "seed.txt"), []byte("mutated in worktree"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dst, "extra.txt"), []byte("new file"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(dst, "nested", "data.bin")); err != nil {
		t.Fatal(err)
	}

	masterContent, err := os.ReadFile(filepath.Join(src, "seed.txt"))
	if err != nil || string(masterContent) != "hello master" {
		t.Fatalf("master was mutated! got %q err=%v", string(masterContent), err)
	}

	changes, delta, err := DiffTrees(src, dst)
	if err != nil {
		t.Fatalf("DiffTrees failed: %v", err)
	}
	if len(changes) != 3 {
		t.Fatalf("changes = %+v, want 3 entries", changes)
	}
	if delta <= 0 {
		t.Fatalf("delta = %d, want > 0", delta)
	}
}

func TestConfigDeltaOverlayAndPromotePatch(t *testing.T) {
	tmp := t.TempDir()
	baseRedis := filepath.Join(tmp, "master.redis.conf")
	if err := os.WriteFile(baseRedis, []byte("maxmemory 128mb\nappendonly no\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	override := filepath.Join(tmp, "branch.redis.conf")
	res, err := RenderConfigOverlay(ConfigFormatRedis, baseRedis, override, map[string]string{
		"maxmemory":              "64mb",
		"notify-keyspace-events": "Ex",
		"appendonly":             "no",
	})
	if err != nil {
		t.Fatalf("RenderConfigOverlay failed: %v", err)
	}
	data, err := os.ReadFile(override)
	if err != nil {
		t.Fatal(err)
	}
	text := string(data)
	if !strings.Contains(text, `include "`+baseRedis+`"`) {
		t.Fatalf("override missing base include:\n%s", text)
	}
	if !strings.Contains(text, "maxmemory 64mb") || !strings.Contains(text, "notify-keyspace-events Ex") {
		t.Fatalf("override missing delta keys:\n%s", text)
	}
	kinds := map[string]string{}
	for _, c := range res.Changes {
		kinds[c.Key] = c.Kind
	}
	if kinds["maxmemory"] != "modified" || kinds["notify-keyspace-events"] != "added" || kinds["appendonly"] != "unchanged" {
		t.Fatalf("unexpected change kinds: %+v", kinds)
	}
	patch := RenderPromotePatch(ConfigFormatPostgres, "pg", map[string]string{"work_mem": "16MB"})
	if !strings.Contains(patch, "work_mem = '16MB'") {
		t.Fatalf("unexpected postgres promote patch:\n%s", patch)
	}
}

func TestSafetyGuardsRefuseHotPGDataAndUnmarkedDeletes(t *testing.T) {
	tmp := t.TempDir()

	// 1. Refuse live postmaster.pid (current test process PID is guaranteed alive).
	hotPG := filepath.Join(tmp, "hot-pgdata")
	if err := os.MkdirAll(hotPG, 0o700); err != nil {
		t.Fatal(err)
	}
	pidBody := strconv.Itoa(os.Getpid()) + "\n" + hotPG + "\n"
	if err := os.WriteFile(filepath.Join(hotPG, "postmaster.pid"), []byte(pidBody), 0o600); err != nil {
		t.Fatal(err)
	}
	err := CheckPGDataSafeToClone(hotPG)
	if !errors.Is(err, ErrUnsafeHotPGData) {
		t.Fatalf("CheckPGDataSafeToClone(hot) = %v, want ErrUnsafeHotPGData", err)
	}

	// 2. Clean stopped snapshot (no postmaster.pid) passes.
	cleanPG := filepath.Join(tmp, "clean-pgdata")
	if err := os.MkdirAll(cleanPG, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cleanPG, "PG_VERSION"), []byte("16\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := CheckPGDataSafeToClone(cleanPG); err != nil {
		t.Fatalf("CheckPGDataSafeToClone(clean) = %v, want nil", err)
	}

	// 3. SafeRemoveOwnedDir refuses directories outside branches root OR unmarked directories.
	branchesRoot := filepath.Join(tmp, "branches")
	outside := filepath.Join(tmp, "master-important")
	unmarked := filepath.Join(branchesRoot, "wt_unmarked")
	if err := os.MkdirAll(outside, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(unmarked, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := SafeRemoveOwnedDir(branchesRoot, outside); err == nil {
		t.Fatal("SafeRemoveOwnedDir allowed deletion outside branchesRoot")
	}
	if err := SafeRemoveOwnedDir(branchesRoot, unmarked); err == nil {
		t.Fatal("SafeRemoveOwnedDir allowed deletion of unmarked directory")
	}
	if err := SafeRemoveOwnedDir(branchesRoot, branchesRoot); err == nil {
		t.Fatal("SafeRemoveOwnedDir allowed deleting root itself")
	}
	// Stamped directory inside branchesRoot IS safely deleted.
	owned := filepath.Join(branchesRoot, "wt_owned")
	if err := WriteOwnerMarker(owned, OwnerMarker{WorktreeID: "wt_owned", Worktree: "/tmp/wt"}); err != nil {
		t.Fatal(err)
	}
	if err := SafeRemoveOwnedDir(branchesRoot, owned); err != nil {
		t.Fatalf("SafeRemoveOwnedDir(owned) failed: %v", err)
	}
	if _, err := os.Stat(owned); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("owned dir still exists after SafeRemoveOwnedDir")
	}
}

func TestCoordinatedUnitLifecycleSiblingForkAndGonePrune(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	branchesRoot := filepath.Join(tmp, "branches")
	basesRoot := filepath.Join(tmp, "bases")
	mgr := NewManager(branchesRoot, basesRoot, nil)

	// Shared master baselines (must remain completely untouched!).
	masterBlobs := filepath.Join(tmp, "master-blobs")
	masterPG := filepath.Join(tmp, "master-pg-snapshot")
	masterRedis := filepath.Join(tmp, "master-redis-snapshot")
	masterRedisConf := filepath.Join(tmp, "master-redis.conf")
	for _, d := range []string{masterBlobs, masterPG, masterRedis} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(masterBlobs, "seed.json"), []byte(`{"version":1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(masterPG, "PG_VERSION"), []byte("16\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(masterRedis, "dump.rdb"), []byte("REDIS0011"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(masterRedisConf, []byte("maxmemory 256mb\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	wtA := filepath.Join(tmp, "worktree-a")
	wtB := filepath.Join(tmp, "worktree-b")
	if err := os.MkdirAll(wtA, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(wtB, 0o700); err != nil {
		t.Fatal(err)
	}

	cfgA := &groups.Config{
		Name: "shop",
		Dir:  wtA,
		State: []groups.StateResource{
			{
				Name:   "blobs",
				Driver: "fs",
				Mode:   groups.StateModeBranch,
				Source: groups.StateSource{DataDir: masterBlobs},
				Budget: &groups.StateBudget{MaxDeltaBytes: 1024 * 1024},
			},
			{
				Name:    "cache",
				Driver:  "redis",
				Mode:    groups.StateModeBranch,
				Compute: groups.StateComputeDedicated,
				Source:  groups.StateSource{SnapshotDir: masterRedis, ConfigFile: masterRedisConf},
				ConfigDelta: map[string]string{
					"maxmemory": "64mb",
				},
				Options: map[string]string{"skip_process_start": "true"},
			},
			{
				Name:    "db",
				Driver:  "postgres",
				Mode:    groups.StateModeBranch,
				Compute: groups.StateComputeDedicated,
				Source:  groups.StateSource{SnapshotDir: masterPG, URL: "postgres://localhost:5432/shop"},
				ConfigDelta: map[string]string{
					"max_connections": "32",
				},
				Options: map[string]string{"skip_process_start": "true"},
			},
		},
	}

	// 1. Fork coordinated unit for Worktree A.
	unitA, err := mgr.ForkUnit(ctx, wtA, cfgA, ForkOptions{})
	if err != nil {
		t.Fatalf("ForkUnit(A) failed: %v", err)
	}
	if len(unitA.Branches) != 3 {
		t.Fatalf("unitA branches = %d, want 3", len(unitA.Branches))
	}
	bindingsA := UnitBindings(unitA)
	if bindingsA["blobs"]["dir"] == "" || bindingsA["cache"]["url"] == "" || bindingsA["db"]["url"] == "" {
		t.Fatalf("incomplete bindings: %+v", bindingsA)
	}
	// Verify postgresql.auto.conf references minimal override inside branch without touching master.
	autoConf, err := os.ReadFile(filepath.Join(unitA.Branches["db"].DataDir, "postgresql.auto.conf"))
	if err != nil || !strings.Contains(string(autoConf), "oberth.override.conf") {
		t.Fatalf("postgresql.auto.conf missing include: %q err=%v", string(autoConf), err)
	}

	// 2. Mutate blobs in Worktree A, create checkpoint "after-seed", mutate again, then rewind!
	seedPathA := filepath.Join(unitA.Branches["blobs"].DataDir, "seed.json")
	if err := os.WriteFile(seedPathA, []byte(`{"version":2}`), 0o600); err != nil {
		t.Fatal(err)
	}
	unitA, cpName, err := mgr.CheckpointUnit(ctx, wtA, cfgA, "after-seed")
	if err != nil || cpName != "after-seed" {
		t.Fatalf("CheckpointUnit failed: cp=%q err=%v", cpName, err)
	}
	if err := os.WriteFile(seedPathA, []byte(`{"version":999,"corrupt":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.RewindUnit(ctx, wtA, cfgA, "after-seed"); err != nil {
		t.Fatalf("RewindUnit(after-seed) failed: %v", err)
	}
	gotAfterRewind, err := os.ReadFile(seedPathA)
	if err != nil || string(gotAfterRewind) != `{"version":2}` {
		t.Fatalf("after rewind got %q, want version 2", string(gotAfterRewind))
	}

	// 3. Sibling fork: Worktree B forks directly from Worktree A's checkpoint!
	cfgB := *cfgA
	cfgB.Dir = wtB
	unitB, err := mgr.ForkUnit(ctx, wtB, &cfgB, ForkOptions{From: unitA.WorktreeID + ":after-seed"})
	if err != nil {
		t.Fatalf("ForkUnit(B from A:after-seed) failed: %v", err)
	}
	gotB, err := os.ReadFile(filepath.Join(unitB.Branches["blobs"].DataDir, "seed.json"))
	if err != nil || string(gotB) != `{"version":2}` {
		t.Fatalf("Worktree B sibling fork got %q, want version 2", string(gotB))
	}
	// Verify Worktree A & Worktree B got distinct dedicated ports!
	if unitA.Branches["db"].Port == unitB.Branches["db"].Port {
		t.Fatalf("Worktree A and B collided on postgres port %d", unitA.Branches["db"].Port)
	}

	// 4. Diff & read-only Promote on Worktree A.
	diffs, err := mgr.DiffUnit(ctx, wtA, cfgA, "")
	if err != nil || len(diffs) != 3 {
		t.Fatalf("DiffUnit failed: len=%d err=%v", len(diffs), err)
	}
	promotes, err := mgr.PromoteUnit(ctx, wtA, cfgA, "cache")
	if err != nil || len(promotes) != 1 || !promotes[0].ReadOnly || !strings.Contains(promotes[0].ConfigPatch, "maxmemory 64mb") {
		t.Fatalf("PromoteUnit(cache) = %+v err=%v", promotes, err)
	}

	// 5. Golden Base Pool deduplication check (3 bases shared across worktrees).
	bases, err := mgr.BasePool.List()
	if err != nil || len(bases) != 3 {
		t.Fatalf("BasePool.List = %d bases, want 3 (err=%v)", len(bases), err)
	}

	// 6. Delete Worktree B checkout directory -> PruneGone reclaims ONLY Worktree B while keeping Worktree A!
	if err := os.RemoveAll(wtB); err != nil {
		t.Fatal(err)
	}
	dryRep, err := mgr.PruneGone(ctx, true)
	if err != nil || !dryRep.DryRun || dryRep.ActiveUnitsKept != 1 || len(dryRep.Items) == 0 {
		t.Fatalf("PruneGone(dryRun=true) = %+v err=%v", dryRep, err)
	}
	pruneRep, err := mgr.PruneGone(ctx, false)
	if err != nil || pruneRep.RemovedUnits != 1 || pruneRep.ActiveUnitsKept != 1 {
		t.Fatalf("PruneGone(dryRun=false) = %+v err=%v", pruneRep, err)
	}
	// Worktree A must still be intact, and master must still be intact!
	if _, err := os.Stat(unitA.Branches["blobs"].DataDir); err != nil {
		t.Fatalf("Worktree A branch was wrongly deleted: %v", err)
	}
	masterSeed, err := os.ReadFile(filepath.Join(masterBlobs, "seed.json"))
	if err != nil || string(masterSeed) != `{"version":1}` {
		t.Fatalf("master was modified: %q err=%v", string(masterSeed), err)
	}

	// Delete Worktree A too -> PruneGone reclaims Worktree A AND all 3 unreferenced golden bases!
	if err := os.RemoveAll(wtA); err != nil {
		t.Fatal(err)
	}
	pruneRep2, err := mgr.PruneGone(ctx, false)
	if err != nil || pruneRep2.RemovedUnits != 1 || pruneRep2.RemovedBases != 3 {
		t.Fatalf("PruneGone(all gone) = %+v err=%v", pruneRep2, err)
	}
}

func TestOpenExternalCommandProviderProtocol(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell test plugin")
	}
	ctx := context.Background()
	tmp := t.TempDir()
	wt := filepath.Join(tmp, "wt")
	if err := os.MkdirAll(wt, 0o700); err != nil {
		t.Fatal(err)
	}

	// Write a tiny external plugin implementing the open 5-primitive JSON protocol.
	pluginPath := filepath.Join(wt, "mock-mq-provider.sh")
	script := `#!/bin/sh
set -eu
verb="$1"
case "$verb" in
  capabilities)
    echo '{"cow":true,"checkpoint":true,"diff":true,"promote":true}'
    ;;
  fork)
    echo '{"record":{"driver":"command","mode":"branch","compute":"dedicated","state":"running","storage_strategy":"external","bindings":{"broker_url":"nats://127.0.0.1:42299","port":"42299"}}}'
    ;;
  status)
    echo '{"record":{"driver":"command","mode":"branch","compute":"dedicated","state":"running","storage_strategy":"external","bindings":{"broker_url":"nats://127.0.0.1:42299","port":"42299"}}}'
    ;;
  diff)
    echo '{"resource":"mq","driver":"command","mode":"branch","delta_bytes":128,"summary":"1 stream created"}'
    ;;
  destroy)
    echo '{"destroyed":true,"reclaimed_bytes":128}'
    ;;
  *)
    echo '{}'
    ;;
esac
`
	if err := os.WriteFile(pluginPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	mgr := NewManager(filepath.Join(tmp, "branches"), filepath.Join(tmp, "bases"), nil)
	cfg := &groups.Config{
		Name: "demo",
		Dir:  wt,
		State: []groups.StateResource{
			{
				Name:   "mq",
				Driver: "command",
				Provider: &groups.StateProvider{
					Exec: "./mock-mq-provider.sh",
				},
			},
		},
	}

	unit, err := mgr.ForkUnit(ctx, wt, cfg, ForkOptions{})
	if err != nil {
		t.Fatalf("external provider ForkUnit failed: %v", err)
	}
	if got := unit.Branches["mq"].Bindings["broker_url"]; got != "nats://127.0.0.1:42299" {
		t.Fatalf("broker_url = %q, want nats://127.0.0.1:42299", got)
	}
	diffs, err := mgr.DiffUnit(ctx, wt, cfg, "mq")
	if err != nil || len(diffs) != 1 || diffs[0].Summary != "1 stream created" {
		t.Fatalf("external DiffUnit = %+v err=%v", diffs, err)
	}
	if _, err := mgr.DestroyUnit(ctx, wt, cfg); err != nil {
		t.Fatalf("external DestroyUnit failed: %v", err)
	}
}

func TestPostgresRefusesHotLivePGDataOnFork(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	hotPG := filepath.Join(tmp, "live-pgdata")
	wt := filepath.Join(tmp, "wt")
	if err := os.MkdirAll(hotPG, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(wt, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(hotPG, "postmaster.pid"), []byte(strconv.Itoa(os.Getpid())+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	mgr := NewManager(filepath.Join(tmp, "branches"), filepath.Join(tmp, "bases"), nil)
	cfg := &groups.Config{
		Name: "demo",
		Dir:  wt,
		State: []groups.StateResource{
			{
				Name:    "db",
				Driver:  "postgres",
				Mode:    groups.StateModeBranch,
				Compute: groups.StateComputeDedicated,
				Source:  groups.StateSource{DataDir: hotPG},
				Options: map[string]string{"skip_process_start": "true"},
			},
		},
	}
	_, err := mgr.ForkUnit(ctx, wt, cfg, ForkOptions{})
	if !errors.Is(err, ErrUnsafeHotPGData) {
		t.Fatalf("ForkUnit(hot PGDATA) = %v, want ErrUnsafeHotPGData", err)
	}
}

func TestBudgetEvaluationAndIdleSuspendSelection(t *testing.T) {
	if got := EvaluateBudget(999999, 0); got != BudgetUnlimited {
		t.Fatalf("EvaluateBudget(0 max) = %q, want unlimited", got)
	}
	if got := EvaluateBudget(500, 1000); got != BudgetOK {
		t.Fatalf("EvaluateBudget(500/1000) = %q, want ok", got)
	}
	if got := EvaluateBudget(850, 1000); got != BudgetWarning {
		t.Fatalf("EvaluateBudget(850/1000) = %q, want warning", got)
	}
	if got := EvaluateBudget(1200, 1000); got != BudgetExceeded {
		t.Fatalf("EvaluateBudget(1200/1000) = %q, want exceeded", got)
	}
	// Sanity-check SuspendIdle on empty manager.
	tmp := t.TempDir()
	mgr := NewManager(filepath.Join(tmp, "branches"), filepath.Join(tmp, "bases"), nil)
	rep, err := mgr.SuspendIdle(context.Background(), time.Now().UTC(), 15*time.Minute, noConsumers)
	if err != nil || len(rep.Items) != 0 {
		t.Fatalf("SuspendIdle(empty) = %+v err=%v", rep, err)
	}
}

func TestRedisSharedComputeIsolatesDBAndFlushesOnlyBranchDBOnDestroy(t *testing.T) {
	// Spin up an in-process mock RESP2 server on loopback to record SELECT/FLUSHDB commands.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	var mu sync.Mutex
	var cmds []string
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				r := bufio.NewReader(c)
				for {
					line, err := r.ReadString('\n')
					if err != nil {
						return
					}
					if !strings.HasPrefix(line, "*") {
						continue
					}
					n, _ := strconv.Atoi(strings.TrimSpace(line[1:]))
					var parts []string
					for i := 0; i < n; i++ {
						_, _ = r.ReadString('\n')
						arg, _ := r.ReadString('\n')
						parts = append(parts, strings.TrimSpace(arg))
					}
					mu.Lock()
					cmds = append(cmds, strings.Join(parts, " "))
					mu.Unlock()
					_, _ = c.Write([]byte("+OK\r\n"))
				}
			}(conn)
		}
	}()

	tmp := t.TempDir()
	wt := filepath.Join(tmp, "wt-redis")
	if err := os.MkdirAll(wt, 0o700); err != nil {
		t.Fatal(err)
	}
	mgr := NewManager(filepath.Join(tmp, "branches"), filepath.Join(tmp, "bases"), nil)
	cfg := &groups.Config{
		Name: "demo",
		Dir:  wt,
		State: []groups.StateResource{
			{
				Name:    "cache",
				Driver:  "redis",
				Mode:    groups.StateModeBranch,
				Compute: groups.StateComputeShared,
				Source:  groups.StateSource{URL: "redis://" + ln.Addr().String() + "/0"},
			},
		},
	}

	unit, err := mgr.ForkUnit(context.Background(), wt, cfg, ForkOptions{})
	if err != nil {
		t.Fatalf("ForkUnit(redis shared) failed: %v", err)
	}
	dbStr := unit.Branches["cache"].Bindings["db"]
	if dbStr == "" || dbStr == "0" {
		t.Fatalf("shared redis picked master DB 0 or empty: %q", dbStr)
	}
	if _, err := mgr.DestroyUnit(context.Background(), wt, cfg); err != nil {
		t.Fatalf("DestroyUnit(redis shared) failed: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	joined := strings.Join(cmds, "; ")
	if !strings.Contains(joined, "SELECT "+dbStr) || !strings.Contains(joined, "FLUSHDB") {
		t.Fatalf("expected scoped SELECT %s + FLUSHDB, got commands: %q", dbStr, joined)
	}
	if strings.Contains(joined, "FLUSHALL") || strings.Contains(joined, "SELECT 0") {
		t.Fatalf("unsafe command touched master DB 0 or FLUSHALL: %q", joined)
	}
}

func TestPostgresBranchDBNameAndDedicatedURLHelpers(t *testing.T) {
	longBase := strings.Repeat("production_orders_", 5) // 90 chars
	branchDB := buildPGBranchDBName(longBase, "wt_0123456789ab")
	if len(branchDB) > 60 {
		t.Fatalf("branchDB len = %d (%q), want <= 60", len(branchDB), branchDB)
	}
	if !strings.Contains(branchDB, "_wt_0123456789ab") {
		t.Fatalf("branchDB %q lost worktree suffix required by dropLogicalDB", branchDB)
	}

	gotURL := buildDedicatedPGURL("postgres://appuser:s3cret@db.internal:5432/shop?sslmode=require", 34567, "shop")
	wantURL := "postgres://appuser:s3cret@127.0.0.1:34567/shop?sslmode=disable"
	if gotURL != wantURL {
		t.Fatalf("buildDedicatedPGURL = %q, want %q", gotURL, wantURL)
	}
	noUserURL := buildDedicatedPGURL("", 34567, "postgres")
	if noUserURL != "postgres://127.0.0.1:34567/postgres?sslmode=disable" {
		t.Fatalf("buildDedicatedPGURL(empty) = %q", noUserURL)
	}
}

func TestRedisSaveWaitCompletesViaInfoPersistenceWithoutSpinning(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	var infoCalls int
	var mu sync.Mutex
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				r := bufio.NewReader(c)
				for {
					line, err := r.ReadString('\n')
					if err != nil || !strings.HasPrefix(line, "*") {
						return
					}
					n, _ := strconv.Atoi(strings.TrimSpace(line[1:]))
					var parts []string
					for i := 0; i < n; i++ {
						_, _ = r.ReadString('\n')
						arg, _ := r.ReadString('\n')
						parts = append(parts, strings.TrimSpace(arg))
					}
					switch strings.ToUpper(parts[0]) {
					case "BGSAVE":
						_, _ = c.Write([]byte("+Background saving started\r\n"))
					case "INFO":
						mu.Lock()
						infoCalls++
						inProg := "0"
						if infoCalls == 1 {
							inProg = "1"
						}
						mu.Unlock()
						body := "# Persistence\r\nrdb_bgsave_in_progress:" + inProg + "\r\nrdb_last_bgsave_status:ok\r\n"
						_, _ = c.Write([]byte("$" + strconv.Itoa(len(body)) + "\r\n" + body + "\r\n"))
					default:
						_, _ = c.Write([]byte("+OK\r\n"))
					}
				}
			}(conn)
		}
	}()

	start := time.Now()
	if err := redisSaveWait(context.Background(), ln.Addr().String(), "", 3*time.Second); err != nil {
		t.Fatalf("redisSaveWait failed: %v", err)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("redisSaveWait took %s, expected fast completion via INFO persistence", elapsed)
	}
}
