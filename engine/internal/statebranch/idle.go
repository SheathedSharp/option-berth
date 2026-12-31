package statebranch

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

// ConsumerCheck observes managed services. An idle connection pool or an
// active service between queries is enough to keep its branch running.
type ConsumerCheck func(ctx context.Context, worktreeID, resource string) (bool, error)

var errInUse = errors.New("state branch in use")

// Only built-in engines with a live session probe opt into automatic stops.
type idleSuspender interface {
	suspendIfIdle(context.Context, BranchRecord) (BranchRecord, error)
}

func idleDue(rec BranchRecord, now time.Time, fallback time.Duration) (time.Duration, bool) {
	if rec.State != StateRunning || rec.PID <= 0 || rec.Compute != ComputeDedicated {
		return 0, false
	}
	limit := fallback
	if rec.IdleSuspend != "" {
		var err error
		limit, err = time.ParseDuration(strings.TrimSpace(rec.IdleSuspend))
		if err != nil {
			return 0, false
		}
	}
	last := rec.LastActiveAt
	if last.IsZero() {
		last = rec.UpdatedAt
	}
	age := now.Sub(last)
	return age, !last.IsZero() && limit > 0 && age >= limit
}

func (m *Manager) tryIdleSuspend(ctx context.Context, rec BranchRecord, check ConsumerCheck) (BranchRecord, error) {
	if check == nil {
		return rec, errors.New("missing service observation")
	}
	busy, err := check(ctx, rec.WorktreeID, rec.Resource)
	if err != nil {
		return rec, fmt.Errorf("observe service dependencies: %w", err)
	}
	if busy {
		return rec, errInUse
	}
	if rec.Port <= 0 || rec.Port > 65535 {
		return rec, errors.New("missing or invalid dedicated engine port")
	}
	res, _ := resourceFromConfig(nil, rec.Resource, rec)
	provider, err := m.Registry.Resolve(res, "")
	if err != nil {
		return rec, err
	}
	engine, ok := provider.(idleSuspender)
	if !ok {
		return rec, fmt.Errorf("cannot verify idle sessions for %q", rec.Driver)
	}
	return engine.suspendIfIdle(ctx, rec)
}

func (d *PostgresDriver) suspendIfIdle(ctx context.Context, rec BranchRecord) (BranchRecord, error) {
	live, err := postgresRunning(ctx, rec)
	if err != nil {
		return rec, err
	}
	if !live {
		return rec, errors.New("postgres process unavailable")
	}
	u, err := url.Parse(rec.Bindings["url"])
	if err != nil || u == nil {
		return rec, errors.New("invalid postgres binding")
	}
	// Never pass a stored DSN (including passwords or host overrides) to psql.
	// Include idle clients, other databases, Unix sockets and replication.
	probe, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	args := []string{"-X", "-w", "-qAt", "-h", "127.0.0.1", "-p", strconv.Itoa(rec.Port), "-d", "postgres"}
	if user := u.User.Username(); user != "" {
		args = append(args, "-U", user)
	}
	const query = `SELECT EXISTS (SELECT 1 FROM pg_catalog.pg_stat_activity
 WHERE pid <> pg_backend_pid() AND (datid IS NOT NULL OR backend_type IN ('client backend','walsender'))),
 current_setting('data_directory')`
	cmd := exec.CommandContext(probe, "psql", append(args, "-c", query)...)
	cmd.Env = []string{"PGCONNECT_TIMEOUT=2", "PGSSLMODE=disable", "PGPASSFILE=" + os.DevNull}
	out, err := cmd.Output()
	if err != nil {
		return rec, fmt.Errorf("cannot observe postgres sessions with psql: %w", err)
	}
	busy, dir, ok := strings.Cut(strings.TrimRight(string(out), "\r\n"), "|")
	if !ok || (busy != "t" && busy != "f") {
		return rec, errors.New("invalid postgres session observation")
	}
	actual, e1 := os.Stat(dir)
	expected, e2 := os.Stat(rec.DataDir)
	if e1 != nil || e2 != nil || !os.SameFile(actual, expected) {
		return rec, errors.New("postgres endpoint does not match PGDATA")
	}
	if busy == "t" {
		return rec, errInUse
	}
	return d.Suspend(ctx, SuspendRequest{Record: rec})
}

func checkRedisIdle(ctx context.Context, rec BranchRecord) error {
	info, err := redisRoundTrip(ctx, fmt.Sprintf("127.0.0.1:%d", rec.Port), "", "INFO")
	if err != nil {
		return errors.New("cannot observe Redis clients with INFO")
	}
	if !redisInfoFieldEquals(info, "process_id", strconv.Itoa(rec.PID)) || !redisInfoFieldEquals(info, "role", "master") {
		return errors.New("cannot verify dedicated Redis server")
	}
	// INFO counts the probe itself. Replicas are reported separately.
	for field, minCount := range map[string]int{"connected_clients": 1, "connected_slaves": 0} {
		value, ok := redisInfoField(info, field)
		count, err := strconv.Atoi(value)
		if !ok || err != nil || count < minCount {
			return fmt.Errorf("invalid Redis %s observation", field)
		}
		if count > minCount {
			return errInUse
		}
	}
	return nil
}
