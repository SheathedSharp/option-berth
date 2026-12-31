//go:build integration

package statebranch

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/sheathedsharp/option-berth/engine/internal/groups"
)

func requireBinary(t *testing.T, name string) string {
	t.Helper()
	bin, err := exec.LookPath(name)
	if err != nil {
		t.Fatalf("required integration binary %q not found on PATH: %v", name, err)
	}
	return bin
}

func requireDocker(t *testing.T) string {
	t.Helper()
	bin := requireBinary(t, "docker")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if out, err := exec.CommandContext(ctx, bin, "info", "--format", "{{.ServerVersion}}").CombinedOutput(); err != nil {
		t.Fatalf("docker engine unavailable: %v (%s)", err, strings.TrimSpace(string(out)))
	}
	return bin
}

// startDockerContainer starts a detached container published on an ephemeral
// 127.0.0.1 host port and guarantees container + anonymous volume removal in t.Cleanup.
func startDockerContainer(t *testing.T, prefix, image, containerPort string, extraArgs ...string) (hostPort string) {
	t.Helper()
	dockerBin := requireDocker(t)
	name := fmt.Sprintf("oberth-sb-%s-%d-%d", prefix, os.Getpid(), time.Now().UnixNano())
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_ = exec.CommandContext(ctx, dockerBin, "rm", "-f", "-v", name).Run()
	})

	args := []string{"run", "-d", "--name", name, "-p", "127.0.0.1::" + containerPort}
	args = append(args, extraArgs...)
	args = append(args, image)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	if out, err := exec.CommandContext(ctx, dockerBin, args...).CombinedOutput(); err != nil {
		t.Fatalf("docker run %s failed: %v (%s)", image, err, strings.TrimSpace(string(out)))
	}

	portOut, err := exec.CommandContext(ctx, dockerBin, "port", name, containerPort+"/tcp").CombinedOutput()
	if err != nil {
		t.Fatalf("docker port %s failed: %v (%s)", name, err, strings.TrimSpace(string(portOut)))
	}
	firstLine := strings.TrimSpace(strings.Split(string(portOut), "\n")[0])
	_, port, err := net.SplitHostPort(firstLine)
	if err != nil || port == "" {
		t.Fatalf("unexpected docker port output %q: %v", string(portOut), err)
	}
	return port
}

func runPSQL(t *testing.T, psqlBin, dsn, sql string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, psqlBin, dsn, "-v", "ON_ERROR_STOP=1", "-tAc", sql)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("psql %q failed: %v (%s)", sql, err, strings.TrimSpace(string(out)))
	}
	return strings.TrimSpace(string(out))
}

func waitPSQLReady(t *testing.T, psqlBin, dsn string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var lastOut string
	for time.Now().Before(deadline) {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		out, err := exec.CommandContext(ctx, psqlBin, dsn, "-tAc", "SELECT 1").CombinedOutput()
		cancel()
		if err == nil && strings.TrimSpace(string(out)) == "1" {
			return
		}
		lastOut = strings.TrimSpace(string(out))
		time.Sleep(250 * time.Millisecond)
	}
	t.Fatalf("postgres at %s did not become ready within %s (last output: %s)", dsn, timeout, lastOut)
}

func testRedisCmd(t *testing.T, addr string, db int, args ...string) string {
	t.Helper()
	d := net.Dialer{Timeout: 2 * time.Second}
	conn, err := d.Dial("tcp", addr)
	if err != nil {
		t.Fatalf("dial redis %s: %v", addr, err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
	r := bufio.NewReader(conn)

	if db > 0 {
		if _, err := writeRESP(conn, "SELECT", strconv.Itoa(db)); err != nil {
			t.Fatalf("redis SELECT %d write: %v", db, err)
		}
		if _, err := readRESPReply(r); err != nil {
			t.Fatalf("redis SELECT %d reply: %v", db, err)
		}
	}
	if _, err := writeRESP(conn, args...); err != nil {
		t.Fatalf("redis %v write: %v", args, err)
	}
	reply, err := readRESPTestValue(r)
	if err != nil {
		t.Fatalf("redis %v reply: %v", args, err)
	}
	return reply
}

func readRESPTestValue(r *bufio.Reader) (string, error) {
	line, err := r.ReadString('\n')
	if err != nil {
		return "", err
	}
	line = strings.TrimRight(line, "\r\n")
	if line == "" {
		return "", errors.New("empty RESP reply")
	}
	switch line[0] {
	case '+', ':':
		return line[1:], nil
	case '-':
		return "", errors.New(line[1:])
	case '$':
		n, err := strconv.Atoi(line[1:])
		if err != nil {
			return "", err
		}
		if n < 0 {
			return "<nil>", nil
		}
		buf := make([]byte, n+2)
		if _, err := io.ReadFull(r, buf); err != nil {
			return "", err
		}
		return string(buf[:n]), nil
	case '*':
		n, err := strconv.Atoi(line[1:])
		if err != nil {
			return "", err
		}
		parts := make([]string, 0, n)
		for i := 0; i < n; i++ {
			v, err := readRESPTestValue(r)
			if err != nil {
				return "", err
			}
			parts = append(parts, v)
		}
		return strings.Join(parts, "="), nil
	default:
		return line, nil
	}
}

func waitRedisReady(t *testing.T, addr string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		reply, err := redisRoundTrip(ctx, addr, "", "PING")
		cancel()
		if err == nil && reply == "PONG" {
			return
		}
		time.Sleep(150 * time.Millisecond)
	}
	t.Fatalf("redis at %s did not respond PONG within %s", addr, timeout)
}

func freeLoopbackPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("allocate free loopback port: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port
}

// Older versions could record a label even though a shared logical database
// had no restorable snapshot. Exercise that path before checking actual data.
func rejectLogicalCheckpoint(t *testing.T, mgr *Manager, cfg *groups.Config, unit UnitRecord, name string) {
	t.Helper()
	ctx := t.Context()
	if _, _, err := mgr.CheckpointUnit(ctx, cfg.Dir, cfg, "new"); err == nil {
		t.Fatal("accepted a checkpoint for a logical database")
	}
	rec := unit.Branches[name]
	rec.Checkpoints = []CheckpointRecord{{Name: "legacy"}}
	unit.Branches[name] = rec
	if err := mgr.saveUnit(unit); err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{"legacy", ""} {
		if _, err := mgr.RewindUnit(ctx, cfg.Dir, cfg, target); err == nil || !strings.Contains(err.Error(), "compute=shared") {
			t.Fatalf("rewind logical database to %q: %v", target, err)
		}
	}
}

func TestIntegrationPostgresSharedContainer(t *testing.T) {
	psqlBin := requireBinary(t, "psql")
	hostPort := startDockerContainer(
		t,
		"pg-shared",
		"postgres:16-alpine",
		"5432",
		"-e", "POSTGRES_USER=postgres",
		"-e", "POSTGRES_DB=app",
		"-e", "POSTGRES_HOST_AUTH_METHOD=trust",
	)

	masterURL := fmt.Sprintf("postgres://postgres@127.0.0.1:%s/app?sslmode=disable", hostPort)
	adminURL := fmt.Sprintf("postgres://postgres@127.0.0.1:%s/postgres?sslmode=disable", hostPort)
	waitPSQLReady(t, psqlBin, masterURL, 30*time.Second)

	runPSQL(t, psqlBin, masterURL, "CREATE TABLE items (id INT PRIMARY KEY, label TEXT); INSERT INTO items VALUES (1, 'master-seed');")

	ctx := context.Background()
	tmp := t.TempDir()
	mgr := NewManager(filepath.Join(tmp, "branches"), filepath.Join(tmp, "bases"), nil)
	wtA := filepath.Join(tmp, "wt-a")
	wtB := filepath.Join(tmp, "wt-b")
	if err := os.MkdirAll(wtA, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(wtB, 0o700); err != nil {
		t.Fatal(err)
	}

	makeCfg := func(dir string) *groups.Config {
		return &groups.Config{
			Name: "shop",
			Dir:  dir,
			State: []groups.StateResource{
				{
					Name:    "db",
					Driver:  "postgres",
					Mode:    groups.StateModeBranch,
					Compute: groups.StateComputeShared,
					Source:  groups.StateSource{URL: masterURL},
				},
			},
		}
	}
	cfgA, cfgB := makeCfg(wtA), makeCfg(wtB)
	t.Cleanup(func() {
		_, _ = mgr.DestroyUnit(context.Background(), wtA, cfgA)
		_, _ = mgr.DestroyUnit(context.Background(), wtB, cfgB)
	})

	unitA, err := mgr.ForkUnit(ctx, wtA, cfgA, ForkOptions{})
	if err != nil {
		t.Fatalf("ForkUnit(A) failed: %v", err)
	}
	unitB, err := mgr.ForkUnit(ctx, wtB, cfgB, ForkOptions{})
	if err != nil {
		t.Fatalf("ForkUnit(B) failed: %v", err)
	}

	brA, brB := unitA.Branches["db"], unitB.Branches["db"]
	if brA.StorageStrategy != StrategyLogicalDB || brB.StorageStrategy != StrategyLogicalDB {
		t.Fatalf("unexpected strategies: A=%q B=%q", brA.StorageStrategy, brB.StorageStrategy)
	}
	if brA.Bindings["database"] == brB.Bindings["database"] || brA.Bindings["database"] == "app" {
		t.Fatalf("branch DBs not isolated: A=%q B=%q", brA.Bindings["database"], brB.Bindings["database"])
	}

	// Write divergent rows into wtA and wtB; master must stay untouched.
	runPSQL(t, psqlBin, brA.Bindings["url"], "INSERT INTO items VALUES (2, 'only-a');")
	runPSQL(t, psqlBin, brB.Bindings["url"], "INSERT INTO items VALUES (2, 'only-b');")

	rejectLogicalCheckpoint(t, mgr, cfgA, unitA, "db")
	if got := runPSQL(t, psqlBin, masterURL, "SELECT string_agg(label, ',' ORDER BY id) FROM items;"); got != "master-seed" {
		t.Fatalf("master DB was mutated: got %q, want master-seed", got)
	}
	if got := runPSQL(t, psqlBin, brA.Bindings["url"], "SELECT string_agg(label, ',' ORDER BY id) FROM items;"); got != "master-seed,only-a" {
		t.Fatalf("wtA rows = %q, want master-seed,only-a", got)
	}
	if got := runPSQL(t, psqlBin, brB.Bindings["url"], "SELECT string_agg(label, ',' ORDER BY id) FROM items;"); got != "master-seed,only-b" {
		t.Fatalf("wtB rows = %q, want master-seed,only-b", got)
	}

	// Rewind wtA to base -> resets ONLY wtA back to master template baseline.
	if _, err := mgr.RewindUnit(ctx, wtA, cfgA, "base"); err != nil {
		t.Fatalf("RewindUnit(A, base) failed: %v", err)
	}
	if got := runPSQL(t, psqlBin, brA.Bindings["url"], "SELECT string_agg(label, ',' ORDER BY id) FROM items;"); got != "master-seed" {
		t.Fatalf("wtA after rewind = %q, want master-seed", got)
	}
	if got := runPSQL(t, psqlBin, brB.Bindings["url"], "SELECT string_agg(label, ',' ORDER BY id) FROM items;"); got != "master-seed,only-b" {
		t.Fatalf("wtB was affected by wtA rewind: %q", got)
	}

	// Destroy wtA -> drops ONLY wtA's logical DB, leaving wtB and master intact.
	if _, err := mgr.DestroyUnit(ctx, wtA, cfgA); err != nil {
		t.Fatalf("DestroyUnit(A) failed: %v", err)
	}
	existsA := runPSQL(t, psqlBin, adminURL, fmt.Sprintf("SELECT count(*) FROM pg_database WHERE datname = '%s';", brA.Bindings["database"]))
	if existsA != "0" {
		t.Fatalf("wtA branch DB %q still exists after DestroyUnit", brA.Bindings["database"])
	}
	if got := runPSQL(t, psqlBin, brB.Bindings["url"], "SELECT string_agg(label, ',' ORDER BY id) FROM items;"); got != "master-seed,only-b" {
		t.Fatalf("wtB damaged after DestroyUnit(A): %q", got)
	}
	if got := runPSQL(t, psqlBin, masterURL, "SELECT string_agg(label, ',' ORDER BY id) FROM items;"); got != "master-seed" {
		t.Fatalf("master damaged after DestroyUnit(A): %q", got)
	}
}

func TestIntegrationPostgresDedicatedLifecycle(t *testing.T) {
	psqlBin := requireBinary(t, "psql")
	initdbBin := requireBinary(t, "initdb")
	pgCtlBin := requireBinary(t, "pg_ctl")
	_ = requireBinary(t, "pg_basebackup")

	ctx := context.Background()
	tmp := t.TempDir()

	// 1. Start a real live local master PostgreSQL cluster with role `postgres`
	// (distinct from host OS user to verify dedicated branch URLs preserve credentials).
	masterData := filepath.Join(tmp, "master-pgdata")
	masterLog := filepath.Join(tmp, "master-pg.log")
	masterPort := freeLoopbackPort(t)
	if out, err := exec.Command(initdbBin, "-D", masterData, "-U", "postgres", "--auth=trust", "--no-locale", "--encoding=UTF8").CombinedOutput(); err != nil {
		t.Fatalf("initdb master failed: %v (%s)", err, strings.TrimSpace(string(out)))
	}
	masterConf := fmt.Sprintf("listen_addresses = '127.0.0.1'\nport = %d\nunix_socket_directories = ''\n", masterPort)
	if err := os.WriteFile(filepath.Join(masterData, "postgresql.auto.conf"), []byte(masterConf), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = exec.Command(pgCtlBin, "-D", masterData, "-m", "immediate", "-w", "stop").Run()
	})
	if out, err := exec.Command(pgCtlBin, "-D", masterData, "-l", masterLog, "-w", "start").CombinedOutput(); err != nil {
		logBytes, _ := os.ReadFile(masterLog)
		t.Fatalf("pg_ctl start master failed: %v (%s)\nlog:\n%s", err, strings.TrimSpace(string(out)), string(logBytes))
	}

	adminURL := fmt.Sprintf("postgres://postgres@127.0.0.1:%d/postgres?sslmode=disable", masterPort)
	masterURL := fmt.Sprintf("postgres://postgres@127.0.0.1:%d/app?sslmode=disable", masterPort)
	waitPSQLReady(t, psqlBin, adminURL, 15*time.Second)
	runPSQL(t, psqlBin, adminURL, `CREATE DATABASE "app";`)
	runPSQL(t, psqlBin, masterURL, "CREATE TABLE items (id INT PRIMARY KEY, label TEXT); INSERT INTO items VALUES (1, 'master-seed');")

	mgr := NewManager(filepath.Join(tmp, "branches"), filepath.Join(tmp, "bases"), nil)
	wtA := filepath.Join(tmp, "wt-a")
	wtB := filepath.Join(tmp, "wt-b")
	wtC := filepath.Join(tmp, "wt-c")
	wtEph := filepath.Join(tmp, "wt-ephemeral")
	for _, d := range []string{wtA, wtB, wtC, wtEph} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	// 2. Real live hot PGDATA safety guard: raw data_dir clone must be refused.
	hotCfg := &groups.Config{
		Name: "shop",
		Dir:  wtA,
		State: []groups.StateResource{
			{
				Name:    "db",
				Driver:  "postgres",
				Mode:    groups.StateModeBranch,
				Compute: groups.StateComputeDedicated,
				Source:  groups.StateSource{DataDir: masterData},
			},
		},
	}
	if _, err := mgr.ForkUnit(ctx, wtA, hotCfg, ForkOptions{}); !errors.Is(err, ErrUnsafeHotPGData) {
		t.Fatalf("ForkUnit(live hot PGDATA) = %v, want ErrUnsafeHotPGData", err)
	}

	// 3. Dedicated branch via real pg_basebackup -> shared golden base pool -> CoW clones.
	makeCfg := func(dir string) *groups.Config {
		return &groups.Config{
			Name: "shop",
			Dir:  dir,
			State: []groups.StateResource{
				{
					Name:        "db",
					Driver:      "postgres",
					Mode:        groups.StateModeBranch,
					Compute:     groups.StateComputeDedicated,
					Source:      groups.StateSource{URL: masterURL},
					ConfigDelta: map[string]string{"work_mem": "8MB"},
				},
			},
		}
	}
	cfgA, cfgB, cfgC := makeCfg(wtA), makeCfg(wtB), makeCfg(wtC)
	t.Cleanup(func() {
		_, _ = mgr.DestroyUnit(context.Background(), wtA, cfgA)
		_, _ = mgr.DestroyUnit(context.Background(), wtB, cfgB)
		_, _ = mgr.DestroyUnit(context.Background(), wtC, cfgC)
	})

	unitA, err := mgr.ForkUnit(ctx, wtA, cfgA, ForkOptions{})
	if err != nil {
		t.Fatalf("ForkUnit(A dedicated) failed: %v", err)
	}
	unitB, err := mgr.ForkUnit(ctx, wtB, cfgB, ForkOptions{})
	if err != nil {
		t.Fatalf("ForkUnit(B dedicated) failed: %v", err)
	}

	brA, brB := unitA.Branches["db"], unitB.Branches["db"]
	if brA.State != StateRunning || brB.State != StateRunning {
		t.Fatalf("dedicated branches not running: A=%q B=%q", brA.State, brB.State)
	}
	if brA.Port == brB.Port || brA.Port == masterPort || brB.Port == masterPort {
		t.Fatalf("port collision across master=%d A=%d B=%d", masterPort, brA.Port, brB.Port)
	}
	if bases, err := mgr.BasePool.List(); err != nil || len(bases) != 1 {
		t.Fatalf("expected 1 deduplicated golden base in pool, got %d (err=%v)", len(bases), err)
	}

	// Verify config_delta took effect in real PostgreSQL and seeded rows exist.
	if got := runPSQL(t, psqlBin, brA.Bindings["url"], "SHOW work_mem;"); got != "8MB" {
		t.Fatalf("wtA SHOW work_mem = %q, want 8MB", got)
	}
	runPSQL(t, psqlBin, brA.Bindings["url"], "INSERT INTO items VALUES (2, 'from-a');")
	runPSQL(t, psqlBin, brB.Bindings["url"], "INSERT INTO items VALUES (2, 'from-b');")

	if got := runPSQL(t, psqlBin, masterURL, "SELECT string_agg(label, ',' ORDER BY id) FROM items;"); got != "master-seed" {
		t.Fatalf("master PG mutated: %q", got)
	}
	if got := runPSQL(t, psqlBin, brA.Bindings["url"], "SELECT string_agg(label, ',' ORDER BY id) FROM items;"); got != "master-seed,from-a" {
		t.Fatalf("wtA rows = %q", got)
	}
	if got := runPSQL(t, psqlBin, brB.Bindings["url"], "SELECT string_agg(label, ',' ORDER BY id) FROM items;"); got != "master-seed,from-b" {
		t.Fatalf("wtB rows = %q", got)
	}

	// A failed clone still restarts the postmaster. The persisted record must
	// identify that child without advertising a checkpoint that never finished.
	blocker := filepath.Join(brA.BranchDir, "checkpoints")
	if err := os.WriteFile(blocker, []byte("block clone"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := mgr.CheckpointUnit(ctx, wtA, cfgA, "failed"); err == nil {
		t.Fatal("checkpoint succeeded despite blocked parent")
	}
	if err := os.Remove(blocker); err != nil {
		t.Fatal(err)
	}
	saved, err := mgr.loadUnit(unitA.WorktreeID)
	if err != nil {
		t.Fatal(err)
	}
	restarted := saved.Branches["db"]
	if live, err := postgresRunning(ctx, restarted); err != nil || !live || restarted.PID == brA.PID || len(restarted.Checkpoints) != 0 {
		t.Fatalf("failed checkpoint: live=%t pid=%d checkpoints=%d err=%v", live, restarted.PID, len(restarted.Checkpoints), err)
	}

	// Rewind a filesystem resource alongside PostgreSQL. The old file and row
	// must both survive a postmaster failure after all directories were swapped.
	cfgA.State = append([]groups.StateResource{{Name: "files", Driver: "fs", Mode: groups.StateModeEphemeral}}, cfgA.State...)
	if _, err := mgr.ForkUnit(ctx, wtA, cfgA, ForkOptions{Only: []string{"files"}}); err != nil {
		t.Fatal(err)
	}

	// 4. Checkpoint (must refresh restarted postmaster PID in unit.json!) -> mutate -> Rewind.
	unitA, _, err = mgr.CheckpointUnit(ctx, wtA, cfgA, "cp1")
	if err != nil {
		t.Fatalf("CheckpointUnit(A, cp1) failed: %v", err)
	}
	pidAfterCP := unitA.Branches["db"].PID
	if pidAfterCP <= 0 || !IsProcessAlive(pidAfterCP) {
		t.Fatalf("unitA PID after checkpoint is not live: %d", pidAfterCP)
	}

	runPSQL(t, psqlBin, brA.Bindings["url"], "INSERT INTO items VALUES (3, 'corrupt-migration');")
	if got := runPSQL(t, psqlBin, brA.Bindings["url"], "SELECT count(*) FROM items;"); got != "3" {
		t.Fatalf("wtA row count before rewind = %q, want 3", got)
	}

	sentinel := filepath.Join(unitA.Branches["files"].DataDir, "live")
	if err := os.WriteFile(sentinel, []byte("before rewind"), 0o600); err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(unitA.Branches["db"].Checkpoints[0].Path, "postgresql.conf")
	valid, err := os.ReadFile(config)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(config, []byte("invalid option for test\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.RewindUnit(ctx, wtA, cfgA, "cp1"); err == nil || !strings.Contains(err.Error(), "pg_ctl start failed") {
		t.Fatalf("expected postmaster failure during rewind: %v", err)
	}
	if raw, err := os.ReadFile(sentinel); err != nil || string(raw) != "before rewind" {
		t.Fatalf("lost file after failed restart: %q, %v", raw, err)
	}
	if got := runPSQL(t, psqlBin, brA.Bindings["url"], "SELECT count(*) FROM items;"); got != "3" {
		t.Fatalf("row count after failed restart = %q, want 3", got)
	}
	if err := os.WriteFile(config, valid, 0o600); err != nil {
		t.Fatal(err)
	}

	unitA, err = mgr.RewindUnit(ctx, wtA, cfgA, "cp1")
	if err != nil {
		t.Fatalf("RewindUnit(A, cp1) failed: %v", err)
	}
	if _, err := os.Stat(sentinel); !os.IsNotExist(err) {
		t.Fatalf("file survived successful retry: %v", err)
	}
	if unitA.Branches["db"].State != StateRunning || !IsProcessAlive(unitA.Branches["db"].PID) {
		t.Fatalf("wtA not running after rewind: state=%q pid=%d", unitA.Branches["db"].State, unitA.Branches["db"].PID)
	}
	if got := runPSQL(t, psqlBin, unitA.Branches["db"].Bindings["url"], "SELECT string_agg(label, ',' ORDER BY id) FROM items;"); got != "master-seed,from-a" {
		t.Fatalf("wtA rows after rewind = %q, want master-seed,from-a", got)
	}

	// 5. Sibling fork wtC directly from wtA's checkpoint cp1.
	unitC, err := mgr.ForkUnit(ctx, wtC, cfgC, ForkOptions{From: unitA.WorktreeID + ":cp1"})
	if err != nil {
		t.Fatalf("ForkUnit(C from A:cp1) failed: %v", err)
	}
	if got := runPSQL(t, psqlBin, unitC.Branches["db"].Bindings["url"], "SELECT string_agg(label, ',' ORDER BY id) FROM items;"); got != "master-seed,from-a" {
		t.Fatalf("wtC sibling fork rows = %q, want master-seed,from-a", got)
	}

	// 6. Suspend -> verify PID stopped -> Wake -> verify data preserved.
	pidBeforeSuspend := unitA.Branches["db"].PID
	unitA = verifyIdleSuspend(t, mgr, cfgA, "db")
	if unitA.Branches["db"].State != StateSuspended || IsProcessAlive(pidBeforeSuspend) {
		t.Fatalf("wtA still alive after suspend: state=%q oldPID=%d", unitA.Branches["db"].State, pidBeforeSuspend)
	}

	unitA, err = mgr.WakeUnit(ctx, wtA, cfgA)
	if err != nil {
		t.Fatalf("WakeUnit(A) failed: %v", err)
	}
	if unitA.Branches["db"].State != StateRunning || !IsProcessAlive(unitA.Branches["db"].PID) {
		t.Fatalf("wtA failed to wake: state=%q pid=%d", unitA.Branches["db"].State, unitA.Branches["db"].PID)
	}
	if got := runPSQL(t, psqlBin, unitA.Branches["db"].Bindings["url"], "SELECT string_agg(label, ',' ORDER BY id) FROM items;"); got != "master-seed,from-a" {
		t.Fatalf("wtA rows after wake = %q, want master-seed,from-a", got)
	}

	// 7. Destroy all branches and verify child PIDs are gone while master stays healthy.
	pidA, pidB, pidC := unitA.Branches["db"].PID, brB.PID, unitC.Branches["db"].PID
	for _, pair := range []struct {
		wt  string
		cfg *groups.Config
	}{{wtA, cfgA}, {wtB, cfgB}, {wtC, cfgC}} {
		if _, err := mgr.DestroyUnit(ctx, pair.wt, pair.cfg); err != nil {
			t.Fatalf("DestroyUnit(%s) failed: %v", pair.wt, err)
		}
	}
	for name, pid := range map[string]int{"A": pidA, "B": pidB, "C": pidC} {
		if IsProcessAlive(pid) {
			t.Fatalf("child postgres %s (pid %d) leaked after DestroyUnit", name, pid)
		}
	}
	if got := runPSQL(t, psqlBin, masterURL, "SELECT string_agg(label, ',' ORDER BY id) FROM items;"); got != "master-seed" {
		t.Fatalf("master corrupted after branch destruction: %q", got)
	}

	// 8. Ephemeral dedicated Postgres branch (fresh initdb).
	cfgEph := &groups.Config{
		Name: "shop",
		Dir:  wtEph,
		State: []groups.StateResource{
			{
				Name:    "db",
				Driver:  "postgres",
				Mode:    groups.StateModeEphemeral,
				Compute: groups.StateComputeDedicated,
			},
		},
	}
	t.Cleanup(func() { _, _ = mgr.DestroyUnit(context.Background(), wtEph, cfgEph) })
	unitEph, err := mgr.ForkUnit(ctx, wtEph, cfgEph, ForkOptions{})
	if err != nil {
		t.Fatalf("ForkUnit(ephemeral) failed: %v", err)
	}
	eph := unitEph.Branches["db"]
	runPSQL(t, psqlBin, eph.Bindings["url"], "CREATE TABLE scratch (v INT); INSERT INTO scratch VALUES (42);")
	if got := runPSQL(t, psqlBin, eph.Bindings["url"], "SELECT v FROM scratch;"); got != "42" {
		t.Fatalf("ephemeral query = %q, want 42", got)
	}
	if _, err := mgr.DestroyUnit(ctx, wtEph, cfgEph); err != nil {
		t.Fatalf("DestroyUnit(ephemeral) failed: %v", err)
	}
	if IsProcessAlive(eph.PID) {
		t.Fatalf("ephemeral postgres pid %d leaked after DestroyUnit", eph.PID)
	}
}

func TestIntegrationRedisSharedContainer(t *testing.T) {
	hostPort := startDockerContainer(t, "redis-shared", "redis:7-alpine", "6379")
	addr := "127.0.0.1:" + hostPort
	masterURL := "redis://" + addr + "/0"
	waitRedisReady(t, addr, 20*time.Second)

	// Seed master DB 0.
	if got := testRedisCmd(t, addr, 0, "SET", "master_key", "original"); got != "OK" {
		t.Fatalf("seed master redis DB 0: %q", got)
	}

	ctx := context.Background()
	tmp := t.TempDir()
	mgr := NewManager(filepath.Join(tmp, "branches"), filepath.Join(tmp, "bases"), nil)
	wtA := filepath.Join(tmp, "wt-a")
	wtB := filepath.Join(tmp, "wt-b")
	if err := os.MkdirAll(wtA, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(wtB, 0o700); err != nil {
		t.Fatal(err)
	}

	// wtA exercises automatic deterministic DB hashing (1..15).
	cfgA := &groups.Config{
		Name: "shop",
		Dir:  wtA,
		State: []groups.StateResource{
			{
				Name:    "cache",
				Driver:  "redis",
				Mode:    groups.StateModeBranch,
				Compute: groups.StateComputeShared,
				Source:  groups.StateSource{URL: masterURL},
			},
		},
	}
	unitA, err := mgr.ForkUnit(ctx, wtA, cfgA, ForkOptions{})
	if err != nil {
		t.Fatalf("ForkUnit(A redis shared) failed: %v", err)
	}
	dbA, err := strconv.Atoi(unitA.Branches["cache"].Bindings["db"])
	if err != nil || dbA < 1 || dbA > 15 {
		t.Fatalf("wtA got invalid redis DB %q (err=%v)", unitA.Branches["cache"].Bindings["db"], err)
	}

	// wtB exercises explicit db_index guaranteed distinct from dbA (zero 1/15 hash collision flake).
	dbB := 1
	if dbA == 1 {
		dbB = 2
	}
	cfgB := &groups.Config{
		Name: "shop",
		Dir:  wtB,
		State: []groups.StateResource{
			{
				Name:    "cache",
				Driver:  "redis",
				Mode:    groups.StateModeBranch,
				Compute: groups.StateComputeShared,
				Source:  groups.StateSource{URL: masterURL},
				Options: map[string]string{"db_index": strconv.Itoa(dbB)},
			},
		},
	}
	t.Cleanup(func() {
		_, _ = mgr.DestroyUnit(context.Background(), wtA, cfgA)
		_, _ = mgr.DestroyUnit(context.Background(), wtB, cfgB)
	})
	unitB, err := mgr.ForkUnit(ctx, wtB, cfgB, ForkOptions{})
	if err != nil {
		t.Fatalf("ForkUnit(B redis shared) failed: %v", err)
	}
	if unitB.Branches["cache"].Bindings["db"] != strconv.Itoa(dbB) {
		t.Fatalf("wtB db = %q, want %d", unitB.Branches["cache"].Bindings["db"], dbB)
	}

	// Verify strict isolation across DB 0, dbA, and dbB.
	testRedisCmd(t, addr, dbA, "SET", "branch_key", "val-a")
	testRedisCmd(t, addr, dbB, "SET", "branch_key", "val-b")
	rejectLogicalCheckpoint(t, mgr, cfgA, unitA, "cache")
	if got := testRedisCmd(t, addr, 0, "GET", "master_key"); got != "original" {
		t.Fatalf("master DB 0 key = %q, want original", got)
	}
	if got := testRedisCmd(t, addr, 0, "GET", "branch_key"); got != "<nil>" {
		t.Fatalf("branch_key leaked into master DB 0: %q", got)
	}
	if got := testRedisCmd(t, addr, dbA, "GET", "branch_key"); got != "val-a" {
		t.Fatalf("wtA key = %q, want val-a", got)
	}
	if got := testRedisCmd(t, addr, dbB, "GET", "branch_key"); got != "val-b" {
		t.Fatalf("wtB key = %q, want val-b", got)
	}

	// Rewind wtA flushes ONLY dbA.
	if _, err := mgr.RewindUnit(ctx, wtA, cfgA, "base"); err != nil {
		t.Fatalf("RewindUnit(A, base) failed: %v", err)
	}
	if got := testRedisCmd(t, addr, dbA, "GET", "branch_key"); got != "<nil>" {
		t.Fatalf("wtA key survived rewind: %q", got)
	}
	if got := testRedisCmd(t, addr, dbB, "GET", "branch_key"); got != "val-b" {
		t.Fatalf("wtB key affected by wtA rewind: %q", got)
	}
	if got := testRedisCmd(t, addr, 0, "GET", "master_key"); got != "original" {
		t.Fatalf("master DB 0 affected by wtA rewind: %q", got)
	}

	// Rewrite wtA and DestroyUnit(wtA) -> flushes ONLY dbA; wtB and DB 0 stay intact.
	testRedisCmd(t, addr, dbA, "SET", "branch_key", "temp-a")
	if _, err := mgr.DestroyUnit(ctx, wtA, cfgA); err != nil {
		t.Fatalf("DestroyUnit(A) failed: %v", err)
	}
	if got := testRedisCmd(t, addr, dbA, "GET", "branch_key"); got != "<nil>" {
		t.Fatalf("wtA key survived destroy: %q", got)
	}
	if got := testRedisCmd(t, addr, dbB, "GET", "branch_key"); got != "val-b" {
		t.Fatalf("wtB key damaged by DestroyUnit(A): %q", got)
	}
	if got := testRedisCmd(t, addr, 0, "GET", "master_key"); got != "original" {
		t.Fatalf("master DB 0 damaged by DestroyUnit(A): %q", got)
	}
}

func TestIntegrationRedisDedicatedLifecycle(t *testing.T) {
	redisBin := requireBinary(t, "redis-server")

	ctx := context.Background()
	tmp := t.TempDir()

	// 1. Start a real local master redis-server with baseline config + seeded RDB.
	masterData := filepath.Join(tmp, "master-redis-data")
	if err := os.MkdirAll(masterData, 0o700); err != nil {
		t.Fatal(err)
	}
	masterPort := freeLoopbackPort(t)
	masterConf := filepath.Join(tmp, "master-redis.conf")
	masterConfBody := fmt.Sprintf("bind 127.0.0.1\nport %d\ndir %q\nmaxmemory 128mb\nappendonly no\n", masterPort, masterData)
	if err := os.WriteFile(masterConf, []byte(masterConfBody), 0o600); err != nil {
		t.Fatal(err)
	}
	masterCmd := exec.Command(redisBin, masterConf)
	if err := masterCmd.Start(); err != nil {
		t.Fatalf("start master redis-server: %v", err)
	}
	t.Cleanup(func() {
		if masterCmd.Process != nil {
			_ = masterCmd.Process.Kill()
			_ = masterCmd.Wait()
		}
	})
	masterAddr := fmt.Sprintf("127.0.0.1:%d", masterPort)
	masterURL := "redis://" + masterAddr + "/0"
	waitRedisReady(t, masterAddr, 10*time.Second)

	testRedisCmd(t, masterAddr, 0, "SET", "seed_key", "from_master")
	if err := redisSaveWait(ctx, masterAddr, "", 5*time.Second); err != nil {
		t.Fatalf("master redisSaveWait failed: %v", err)
	}

	mgr := NewManager(filepath.Join(tmp, "branches"), filepath.Join(tmp, "bases"), nil)
	wtA := filepath.Join(tmp, "wt-a")
	wtB := filepath.Join(tmp, "wt-b")
	if err := os.MkdirAll(wtA, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(wtB, 0o700); err != nil {
		t.Fatal(err)
	}

	makeCfg := func(dir string) *groups.Config {
		return &groups.Config{
			Name: "shop",
			Dir:  dir,
			State: []groups.StateResource{
				{
					Name:    "cache",
					Driver:  "redis",
					Mode:    groups.StateModeBranch,
					Compute: groups.StateComputeDedicated,
					Source: groups.StateSource{
						DataDir:    masterData,
						URL:        masterURL,
						ConfigFile: masterConf,
					},
					ConfigDelta: map[string]string{
						"maxmemory":              "64mb",
						"notify-keyspace-events": "Ex",
					},
				},
			},
		}
	}
	cfgA, cfgB := makeCfg(wtA), makeCfg(wtB)
	t.Cleanup(func() {
		_, _ = mgr.DestroyUnit(context.Background(), wtA, cfgA)
		_, _ = mgr.DestroyUnit(context.Background(), wtB, cfgB)
	})

	// 2. Fork two dedicated branches; verify RDB seed, live CONFIG GET delta, and isolation.
	unitA, err := mgr.ForkUnit(ctx, wtA, cfgA, ForkOptions{})
	if err != nil {
		t.Fatalf("ForkUnit(A redis dedicated) failed: %v", err)
	}
	unitB, err := mgr.ForkUnit(ctx, wtB, cfgB, ForkOptions{})
	if err != nil {
		t.Fatalf("ForkUnit(B redis dedicated) failed: %v", err)
	}

	brA, brB := unitA.Branches["cache"], unitB.Branches["cache"]
	addrA := fmt.Sprintf("127.0.0.1:%d", brA.Port)
	addrB := fmt.Sprintf("127.0.0.1:%d", brB.Port)
	if brA.Port == brB.Port || brA.Port == masterPort || brB.Port == masterPort {
		t.Fatalf("port collision across master=%d A=%d B=%d", masterPort, brA.Port, brB.Port)
	}

	if got := testRedisCmd(t, addrA, 0, "GET", "seed_key"); got != "from_master" {
		t.Fatalf("wtA seed_key = %q, want from_master", got)
	}
	if got := testRedisCmd(t, addrB, 0, "GET", "seed_key"); got != "from_master" {
		t.Fatalf("wtB seed_key = %q, want from_master", got)
	}
	if got := testRedisCmd(t, addrA, 0, "CONFIG", "GET", "maxmemory"); got != "maxmemory=67108864" {
		t.Fatalf("wtA CONFIG GET maxmemory = %q, want maxmemory=67108864", got)
	}
	if got := testRedisCmd(t, addrA, 0, "CONFIG", "GET", "notify-keyspace-events"); !strings.Contains(got, "E") || !strings.Contains(got, "x") {
		t.Fatalf("wtA CONFIG GET notify-keyspace-events = %q, want E and x flags", got)
	}

	testRedisCmd(t, addrA, 0, "SET", "branch_key", "val-a")
	testRedisCmd(t, addrB, 0, "SET", "branch_key", "val-b")
	if got := testRedisCmd(t, masterAddr, 0, "GET", "branch_key"); got != "<nil>" {
		t.Fatalf("master redis mutated with branch_key=%q", got)
	}

	// 3. Checkpoint (must complete fast without 5s LASTSAVE spin) -> mutate -> Rewind.
	cpStart := time.Now()
	if _, _, err := mgr.CheckpointUnit(ctx, wtA, cfgA, "cp1"); err != nil {
		t.Fatalf("CheckpointUnit(A, cp1) failed: %v", err)
	}
	if elapsed := time.Since(cpStart); elapsed > 2*time.Second {
		t.Fatalf("CheckpointUnit took %s, expected fast RDB save without LASTSAVE spin", elapsed)
	}

	testRedisCmd(t, addrA, 0, "SET", "branch_key", "corrupted")
	unitA, err = mgr.RewindUnit(ctx, wtA, cfgA, "cp1")
	if err != nil {
		t.Fatalf("RewindUnit(A, cp1) failed: %v", err)
	}
	addrA = fmt.Sprintf("127.0.0.1:%d", unitA.Branches["cache"].Port)
	if got := testRedisCmd(t, addrA, 0, "GET", "branch_key"); got != "val-a" {
		t.Fatalf("wtA branch_key after rewind = %q, want val-a", got)
	}

	// 4. Suspend -> verify PID stopped -> Wake -> verify data persisted across restart.
	pidBeforeSuspend := unitA.Branches["cache"].PID
	unitA = verifyIdleSuspend(t, mgr, cfgA, "cache")
	if unitA.Branches["cache"].State != StateSuspended || IsProcessAlive(pidBeforeSuspend) {
		t.Fatalf("wtA still alive after suspend: state=%q oldPID=%d", unitA.Branches["cache"].State, pidBeforeSuspend)
	}

	unitA, err = mgr.WakeUnit(ctx, wtA, cfgA)
	if err != nil {
		t.Fatalf("WakeUnit(A) failed: %v", err)
	}
	addrA = fmt.Sprintf("127.0.0.1:%d", unitA.Branches["cache"].Port)
	if got := testRedisCmd(t, addrA, 0, "GET", "branch_key"); got != "val-a" {
		t.Fatalf("wtA branch_key after wake = %q, want val-a", got)
	}

	// 5. Destroy both branches; verify child PIDs are gone and master stays intact.
	pidA, pidB := unitA.Branches["cache"].PID, brB.PID
	if _, err := mgr.DestroyUnit(ctx, wtA, cfgA); err != nil {
		t.Fatalf("DestroyUnit(A) failed: %v", err)
	}
	if _, err := mgr.DestroyUnit(ctx, wtB, cfgB); err != nil {
		t.Fatalf("DestroyUnit(B) failed: %v", err)
	}
	if IsProcessAlive(pidA) || IsProcessAlive(pidB) {
		t.Fatalf("child redis PIDs leaked after destroy: A=%d B=%d", pidA, pidB)
	}
	if got := testRedisCmd(t, masterAddr, 0, "GET", "seed_key"); got != "from_master" {
		t.Fatalf("master seed_key damaged after destroy: %q", got)
	}
	if got := testRedisCmd(t, masterAddr, 0, "GET", "branch_key"); got != "<nil>" {
		t.Fatalf("master branch_key polluted: %q", got)
	}
}

// The host budget is off throughout. Exercise the same re-fork path as up,
// then hold an idle client across a due pass, release it and verify a new
// full grace period before an automatic suspend.
func verifyIdleSuspend(t *testing.T, mgr *Manager, cfg *groups.Config, name string) UnitRecord {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	for i := range cfg.State {
		if cfg.State[i].Name == name {
			cfg.State[i].Budget = &groups.StateBudget{IdleSuspend: "1m"}
		}
	}
	u, err := mgr.ForkUnit(ctx, cfg.Dir, cfg, ForkOptions{Only: []string{name}})
	if err != nil {
		t.Fatal(err)
	}
	rec := u.Branches[name]
	if rec.IdleSuspend != "1m" {
		t.Fatalf("re-fork idle budget = %q", rec.IdleSuspend)
	}
	now := rec.LastActiveAt.Add(time.Hour)
	pass := func(at time.Time, check ConsumerCheck) SuspendIdleItem {
		t.Helper()
		rep, err := mgr.SuspendIdle(ctx, at, 0, check)
		if err != nil || len(rep.Items) != 1 || rep.Items[0].WorktreeID != u.WorktreeID {
			t.Fatalf("idle pass %+v: %v", rep, err)
		}
		return rep.Items[0]
	}
	if it := pass(now, func(context.Context, string, string) (bool, error) { return false, errors.New("scan failed") }); it.Suspended || it.Error == "" || !IsProcessAlive(rec.PID) {
		t.Fatalf("failed scan: %+v", it)
	}
	// Simulate an unavailable endpoint without touching the running engine.
	saved := rec
	rec.Port = freeLoopbackPort(t)
	u.Branches[name] = rec
	if err := mgr.saveUnit(u); err != nil {
		t.Fatal(err)
	}
	if it := pass(now, noConsumers); it.Error == "" || it.Suspended || !IsProcessAlive(saved.PID) {
		t.Fatalf("failed engine probe: %+v", it)
	}
	rec = saved
	u.Branches[name] = rec
	if err := mgr.saveUnit(u); err != nil {
		t.Fatal(err)
	}
	var closeSession func()
	switch rec.Driver {
	case "postgres":
		cmd := exec.CommandContext(ctx, requireBinary(t, "psql"), "-X", "-qAt", rec.Bindings["url"])
		stdin, err := cmd.StdinPipe()
		if err != nil {
			t.Fatal(err)
		}
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		defer func() {
			if cmd.ProcessState == nil {
				cancel()
				_ = cmd.Wait()
			}
		}()
		if _, err := io.WriteString(stdin, "SELECT 1;\n"); err != nil {
			t.Fatal(err)
		}
		if line, err := bufio.NewReader(stdout).ReadString('\n'); err != nil || strings.TrimSpace(line) != "1" {
			t.Fatalf("open postgres session: %v", err)
		}
		closeSession = func() {
			_ = stdin.Close()
			if err := cmd.Wait(); err != nil {
				t.Fatal(err)
			}
		}
	case "redis":
		conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", rec.Port), time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
		if _, err := writeRESP(conn, "PING"); err != nil {
			t.Fatal(err)
		}
		if pong, err := readRESPReply(bufio.NewReader(conn)); err != nil || pong != "PONG" {
			t.Fatalf("open redis session: %v", err)
		}
		closeSession = func() { _ = conn.Close() }
	default:
		t.Fatalf("unknown engine %s", rec.Driver)
	}
	if it := pass(now, noConsumers); it.Suspended || it.Error != "" || !IsProcessAlive(rec.PID) {
		t.Fatalf("connected client: %+v", it)
	}
	closeSession()
	if rep, err := mgr.SuspendIdle(ctx, now.Add(59*time.Second), 0, noConsumers); err != nil || len(rep.Items) != 0 {
		t.Fatalf("grace period: %+v %v", rep, err)
	}
	if it := pass(now.Add(time.Minute), noConsumers); !it.Suspended || it.Error != "" {
		t.Fatalf("idle engine: %+v", it)
	}
	u, err = mgr.loadUnit(u.WorktreeID)
	if err != nil {
		t.Fatal(err)
	}
	return u
}
