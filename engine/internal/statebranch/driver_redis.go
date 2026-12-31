package statebranch

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// RedisDriver implements horizontal Redis state branching across both compute
// axes:
//   - compute=shared: deterministic logical DB index (1..15, or options.db_index)
//     on the master Redis URL, speaking stdlib RESP2 directly (no redis-cli
//     required) and running scoped FLUSHDB on destroy (never FLUSHALL).
//   - compute=dedicated: captures a consistent RDB baseline (from snapshot_dir,
//     data_dir, or safe BGSAVE on source.url), stores it in the shared golden
//     base pool, CoW-clones into the worktree branch dir, generates a minimal
//     `redis.override.conf` (`include <base>` + isolated port/dir + user
//     `config_delta`), and manages an isolated child `redis-server` process.
type RedisDriver struct{}

func NewRedisDriver() *RedisDriver { return &RedisDriver{} }

func (d *RedisDriver) Name() string { return "redis" }

func (d *RedisDriver) Capabilities() Capabilities {
	return Capabilities{
		CoW:         true,
		Checkpoint:  true,
		ConfigDelta: true,
		Diff:        true,
		Suspend:     true,
		Promote:     true,
		SiblingFork: true,
	}
}

func (d *RedisDriver) Snapshot(ctx context.Context, req SnapshotRequest) (SnapshotResult, error) {
	if req.Branch != nil && req.Branch.DataDir != "" {
		live, err := req.Branch.processRunning(ctx)
		if err != nil {
			return SnapshotResult{}, err
		}
		if req.Branch.Port > 0 && live {
			if err := redisSaveWait(ctx, fmt.Sprintf("127.0.0.1:%d", req.Branch.Port), "", 5*time.Second); err != nil {
				return SnapshotResult{}, fmt.Errorf("save redis branch before checkpoint: %w", err)
			}
		}
		rep, err := CloneTree(req.Branch.DataDir, req.TargetDir)
		if err != nil {
			return SnapshotResult{}, err
		}
		return SnapshotResult{Path: req.TargetDir, Strategy: rep.Strategy, Bytes: rep.Bytes}, nil
	}
	srcDir := resolveResourceSourceDir(req.Resource.Source.SnapshotDir, req.Resource.Source.DataDir, req.ManifestDir)
	if srcDir != "" {
		if req.Resource.Source.URL != "" {
			if hostPort, pass, ok := parseRedisEndpoint(req.Resource.Source.URL); ok {
				_ = redisSaveWait(ctx, hostPort, pass, 5*time.Second)
			}
		}
		rep, err := CloneTree(srcDir, req.TargetDir)
		if err != nil {
			return SnapshotResult{}, err
		}
		return SnapshotResult{Path: req.TargetDir, Strategy: rep.Strategy, Bytes: rep.Bytes}, nil
	}
	if err := os.MkdirAll(req.TargetDir, 0o700); err != nil {
		return SnapshotResult{}, err
	}
	return SnapshotResult{Path: req.TargetDir, Strategy: StrategyNone, Bytes: 0}, nil
}

func (d *RedisDriver) Fork(ctx context.Context, req ForkRequest) (ForkResult, error) {
	now := time.Now().UTC()
	mode := IsolationMode(req.Resource.EffectiveMode())
	compute := ComputeMode(req.Resource.EffectiveCompute())
	baseCfg := resolveManifestPath(req.Resource.Source.ConfigFile, req.ManifestDir)

	rec := BranchRecord{
		WorktreeID:   req.WorktreeID,
		WorktreeRoot: req.WorktreeRoot,
		Resource:     req.Resource.Name,
		Driver:       d.Name(),
		Mode:         mode,
		Compute:      compute,
		BranchDir:    req.BranchDir,
		ForkedFrom:   req.ForkedFrom,
		ConfigDelta:  cloneStringMap(req.Resource.ConfigDelta),
		Bindings:     make(map[string]string),
		ProviderData: make(map[string]string),
		CreatedAt:    now,
		UpdatedAt:    now,
		LastActiveAt: now,
	}
	if req.Resource.Budget != nil {
		rec.MaxDeltaBytes = req.Resource.Budget.MaxDeltaBytes
		rec.IdleSuspend = req.Resource.Budget.IdleSuspend
	}

	// Shared or readonly mode pointing directly at master URL.
	if mode == ModeShared || mode == ModeReadonly {
		masterURL := strings.TrimSpace(req.Resource.Source.URL)
		if masterURL == "" {
			masterURL = "redis://127.0.0.1:6379/0"
		}
		rec.State = StateReady
		rec.StorageStrategy = StrategySharedReference
		rec.Bindings["url"] = masterURL
		if host, portStr, ok := splitRedisHostPort(masterURL); ok {
			rec.Bindings["host"] = host
			rec.Bindings["port"] = portStr
		}
		if mode == ModeReadonly {
			rec.Bindings["readonly"] = "true"
		}
		rec.BudgetStatus = BudgetUnlimited
		return ForkResult{Record: rec}, nil
	}

	// Shared compute isolation: deterministic logical DB index on master Redis.
	if compute == ComputeShared {
		masterURL := strings.TrimSpace(req.Resource.Source.URL)
		if masterURL == "" {
			return ForkResult{}, fmt.Errorf("redis state %q with compute=shared requires source.url", req.Resource.Name)
		}
		dbIdx := deterministicRedisDB(req.WorktreeID, req.Resource.Name, req.Resource.Options)
		branchURL, err := withRedisDBIndex(masterURL, dbIdx)
		if err != nil {
			return ForkResult{}, err
		}
		rec.State = StateReady
		rec.StorageStrategy = StrategyLogicalDB
		rec.ProviderData["db_index"] = strconv.Itoa(dbIdx)
		rec.ProviderData["master_url"] = masterURL
		rec.Bindings["url"] = branchURL
		rec.Bindings["db"] = strconv.Itoa(dbIdx)
		if host, portStr, ok := splitRedisHostPort(branchURL); ok {
			rec.Bindings["host"] = host
			rec.Bindings["port"] = portStr
		}
		rec.BudgetStatus = BudgetUnlimited
		return ForkResult{Record: rec}, nil
	}

	// Dedicated compute isolation: CoW data dir + minimal redis.override.conf + child redis-server.
	dataDir := filepath.Join(req.BranchDir, "data")
	rec.DataDir = dataDir
	if mode == ModeEphemeral {
		if err := os.MkdirAll(dataDir, 0o700); err != nil {
			return ForkResult{}, err
		}
		rec.StorageStrategy = StrategyNone
		if rec.ForkedFrom == "" {
			rec.ForkedFrom = "ephemeral"
		}
	} else {
		baseDir := req.BaseSnapshotDir
		baseID := req.BaseSnapshotID
		if baseDir == "" {
			srcDir := resolveResourceSourceDir(req.Resource.Source.SnapshotDir, req.Resource.Source.DataDir, req.ManifestDir)
			if srcDir != "" {
				if req.Resource.Source.URL != "" {
					if hostPort, pass, ok := parseRedisEndpoint(req.Resource.Source.URL); ok {
						_ = redisSaveWait(ctx, hostPort, pass, 5*time.Second)
					}
				}
				if req.BasePool != nil {
					meta, poolData, err := req.BasePool.EnsureCtx(ctx, d.Name(), srcDir, req.RefreshBase, func(target string) (StorageStrategy, error) {
						rep, err := CloneTree(srcDir, target)
						if err != nil {
							return "", err
						}
						return rep.Strategy, nil
					})
					if err != nil {
						return ForkResult{}, fmt.Errorf("prepare redis golden base for %q: %w", req.Resource.Name, err)
					}
					baseID = meta.ID
					baseDir = poolData
				} else {
					baseDir = srcDir
				}
			}
		}
		if baseDir != "" {
			rep, err := CloneTree(baseDir, dataDir)
			if err != nil {
				return ForkResult{}, fmt.Errorf("CoW clone redis data for %q: %w", req.Resource.Name, err)
			}
			rec.StorageStrategy = rep.Strategy
			rec.BaseSnapshotID = baseID
			rec.BaseSnapshotDir = baseDir
			if rec.ForkedFrom == "" {
				rec.ForkedFrom = "master"
			}
		} else {
			if err := os.MkdirAll(dataDir, 0o700); err != nil {
				return ForkResult{}, err
			}
			rec.StorageStrategy = StrategyNone
			if rec.ForkedFrom == "" {
				rec.ForkedFrom = "fresh"
			}
		}
	}

	preferredPort := 0
	if req.Existing != nil && req.Existing.Port > 0 {
		preferredPort = req.Existing.Port
	}
	port, err := AllocateLocalPort(req.WorktreeID, req.Resource.Name, preferredPort)
	if err != nil {
		return ForkResult{}, err
	}
	rec.Port = port
	cfgPath := filepath.Join(req.BranchDir, "redis.override.conf")
	rec.ConfigPath = cfgPath
	rec.LogPath = filepath.Join(req.BranchDir, "redis.log")

	if err := d.writeOverrideConfig(baseCfg, cfgPath, dataDir, port, rec.ConfigDelta); err != nil {
		return ForkResult{}, err
	}

	rec.Bindings["host"] = "127.0.0.1"
	rec.Bindings["port"] = strconv.Itoa(port)
	rec.Bindings["url"] = fmt.Sprintf("redis://127.0.0.1:%d/0", port)
	rec.Bindings["dir"] = dataDir
	rec.Bindings["config"] = cfgPath
	rec.Bindings["branch"] = req.WorktreeID

	if strings.EqualFold(req.Resource.Options["skip_process_start"], "true") {
		rec.State = StateReady
		rec.Detail = "prepared CoW branch and minimal redis.override.conf (process start skipped by option)"
	} else {
		startErr := d.startChildRedis(ctx, req.Resource.Options, &rec)
		if startErr != nil {
			rec.State = StateStopped
			rec.Detail = startErr.Error()
			rec.Hint = "install redis-server on PATH, or set compute: shared with source.url"
			return ForkResult{Record: rec}, startErr
		}
	}

	d.refreshDelta(&rec)
	return ForkResult{Record: rec}, nil
}

func (d *RedisDriver) Status(ctx context.Context, req StatusRequest) (StatusResult, error) {
	rec := req.Record
	if rec.Mode == ModeShared || rec.Mode == ModeReadonly || rec.Compute == ComputeShared {
		rec.State = StateReady
		rec.BudgetStatus = BudgetUnlimited
		return StatusResult{Record: rec}, nil
	}
	live, err := rec.processRunning(ctx)
	if err != nil {
		return StatusResult{}, err
	}
	if rec.DataDir == "" {
		if live {
			return StatusResult{}, fmt.Errorf("missing data path for PID %d; inspect the branch before retrying", rec.PID)
		}
		rec.State = StateNotCreated
		return StatusResult{Record: rec}, nil
	}
	if _, err := os.Stat(rec.DataDir); err != nil {
		if live || !errors.Is(err, os.ErrNotExist) {
			return StatusResult{}, err
		}
		rec.State = StateBroken
		rec.Detail = "branch data directory missing"
		return StatusResult{Record: rec}, nil
	}
	if live {
		rec.State = StateRunning
	} else if rec.State == StateSuspended {
		rec.clearProcess()
	} else if strings.EqualFold(req.Resource.Options["skip_process_start"], "true") {
		rec.State = StateReady
	} else {
		rec.clearProcess()
		rec.State = StateStopped
	}
	d.refreshDelta(&rec)
	return StatusResult{Record: rec}, nil
}

func (d *RedisDriver) Rewind(ctx context.Context, req RewindRequest) (RewindResult, error) {
	rec := req.Record
	if rec.Mode == ModeShared || rec.Mode == ModeReadonly {
		return RewindResult{}, fmt.Errorf("cannot rewind redis %q in mode %q", rec.Resource, rec.Mode)
	}
	if rec.Compute == ComputeShared {
		if urlStr := rec.Bindings["url"]; urlStr != "" {
			if hostPort, pass, ok := parseRedisEndpoint(urlStr); ok {
				dbIdx, _ := strconv.Atoi(rec.ProviderData["db_index"])
				if err := redisFlushDB(ctx, hostPort, pass, dbIdx); err != nil {
					return RewindResult{}, fmt.Errorf("flush shared redis DB %d for %q: %w", dbIdx, rec.Resource, err)
				}
			}
		}
		rec.UpdatedAt = time.Now().UTC()
		return RewindResult{Record: rec}, nil
	}

	wasRunning, err := rec.stopProcess(ctx)
	if err != nil {
		return RewindResult{}, err
	}
	rec.clearProcess()
	if req.TargetPath == "" {
		_ = os.RemoveAll(rec.DataDir)
		if err := os.MkdirAll(rec.DataDir, 0o700); err != nil {
			return RewindResult{}, err
		}
	} else {
		rep, err := CloneTree(req.TargetPath, rec.DataDir)
		if err != nil {
			return RewindResult{}, fmt.Errorf("rewind redis data for %q: %w", rec.Resource, err)
		}
		rec.StorageStrategy = rep.Strategy
	}
	if req.TargetConfigDelta != nil {
		rec.ConfigDelta = cloneStringMap(req.TargetConfigDelta)
		baseCfg := resolveManifestPath(req.Resource.Source.ConfigFile, req.ManifestDir)
		if err := d.writeOverrideConfig(baseCfg, rec.ConfigPath, rec.DataDir, rec.Port, rec.ConfigDelta); err != nil {
			return RewindResult{}, err
		}
	}
	if wasRunning && !strings.EqualFold(req.Resource.Options["skip_process_start"], "true") {
		err := d.startChildRedis(ctx, req.Resource.Options, &rec)
		if err != nil {
			rec.State = StateStopped
			rec.Detail = err.Error()
			return RewindResult{Record: rec}, err
		}
	}
	rec.UpdatedAt = time.Now().UTC()
	rec.LastActiveAt = rec.UpdatedAt
	d.refreshDelta(&rec)
	return RewindResult{Record: rec}, nil
}

func (d *RedisDriver) Suspend(ctx context.Context, req SuspendRequest) (BranchRecord, error) {
	rec := req.Record
	live, err := rec.processRunning(ctx)
	if err != nil {
		return rec, err
	}
	if live && rec.Port > 0 {
		if err := redisSaveWait(ctx, fmt.Sprintf("127.0.0.1:%d", rec.Port), "", 3*time.Second); err != nil {
			return rec, fmt.Errorf("save redis before suspend: %w", err)
		}
	}
	if _, err := rec.stopProcess(ctx); err != nil {
		return rec, err
	}
	rec.clearProcess()
	rec.State = StateSuspended
	rec.UpdatedAt = time.Now().UTC()
	d.refreshDelta(&rec)
	return rec, nil
}

func (d *RedisDriver) Wake(ctx context.Context, req SuspendRequest) (BranchRecord, error) {
	rec := req.Record
	if rec.Compute != ComputeDedicated || rec.Mode == ModeShared || rec.Mode == ModeReadonly {
		rec.State = StateReady
		return rec, nil
	}
	live, err := rec.processRunning(ctx)
	if err != nil {
		return rec, err
	}
	if live {
		rec.State = StateRunning
		return rec, nil
	}
	port, err := AllocateLocalPort(rec.WorktreeID, rec.Resource, rec.Port)
	if err != nil {
		return rec, err
	}
	rec.Port = port
	rec.Bindings["port"] = strconv.Itoa(port)
	rec.Bindings["url"] = fmt.Sprintf("redis://127.0.0.1:%d/0", port)
	baseCfg := resolveManifestPath(req.Resource.Source.ConfigFile, req.ManifestDir)
	if err := d.writeOverrideConfig(baseCfg, rec.ConfigPath, rec.DataDir, port, rec.ConfigDelta); err != nil {
		return rec, err
	}
	if strings.EqualFold(req.Resource.Options["skip_process_start"], "true") {
		rec.State = StateReady
	} else {
		err := d.startChildRedis(ctx, req.Resource.Options, &rec)
		if err != nil {
			rec.State = StateStopped
			rec.Detail = err.Error()
			return rec, err
		}
	}
	rec.UpdatedAt = time.Now().UTC()
	rec.LastActiveAt = rec.UpdatedAt
	return rec, nil
}

func (d *RedisDriver) Destroy(ctx context.Context, req DestroyRequest) (DestroyResult, error) {
	rec := req.Record
	if _, err := rec.stopProcess(ctx); err != nil {
		return DestroyResult{}, err
	}
	if rec.Compute == ComputeShared && rec.Mode != ModeShared && rec.Mode != ModeReadonly {
		if masterURL := rec.ProviderData["master_url"]; masterURL != "" {
			if hostPort, pass, ok := parseRedisEndpoint(masterURL); ok {
				if dbIdx, err := strconv.Atoi(rec.ProviderData["db_index"]); err == nil && dbIdx > 0 {
					_ = redisFlushDB(ctx, hostPort, pass, dbIdx)
				}
			}
		}
	}
	var reclaimed int64
	if rec.BranchDir != "" {
		reclaimed, _ = MeasureDirBytes(rec.BranchDir)
		if err := SafeRemoveOwnedDir(req.BranchesRoot, rec.BranchDir); err != nil {
			return DestroyResult{}, err
		}
	}
	return DestroyResult{Destroyed: true, ReclaimedBytes: reclaimed}, nil
}

func (d *RedisDriver) Diff(_ context.Context, req DiffRequest) (StateDiff, error) {
	rec := req.Record
	baseCfg := resolveManifestPath(req.Resource.Source.ConfigFile, req.ManifestDir)
	cfgChanges := DiffConfigDelta(ConfigFormatRedis, baseCfg, rec.ConfigDelta)
	var fileChanges []FileChange
	var delta int64
	if rec.Compute == ComputeDedicated && (rec.Mode == ModeBranch || rec.Mode == ModeEphemeral) {
		var err error
		fileChanges, delta, err = DiffTrees(rec.BaseSnapshotDir, rec.DataDir)
		if err != nil {
			return StateDiff{}, err
		}
	}
	return StateDiff{
		Resource:      rec.Resource,
		Driver:        rec.Driver,
		Mode:          rec.Mode,
		BaseRef:       rec.BaseSnapshotID,
		DeltaBytes:    delta,
		ConfigChanges: cfgChanges,
		FileChanges:   fileChanges,
		Summary:       fmt.Sprintf("%d data file change(s), %d redis config override(s)", len(fileChanges), len(cfgChanges)),
	}, nil
}

func (d *RedisDriver) Promote(ctx context.Context, req PromoteRequest) (PromoteExport, error) {
	diff, err := d.Diff(ctx, DiffRequest{
		Resource:    req.Resource,
		ManifestDir: req.ManifestDir,
		Record:      req.Record,
	})
	if err != nil {
		return PromoteExport{}, err
	}
	return PromoteExport{
		Resource:    req.Record.Resource,
		Driver:      req.Record.Driver,
		ReadOnly:    true,
		ConfigPatch: RenderPromotePatch(ConfigFormatRedis, req.Record.Resource, req.Record.ConfigDelta),
		Changes:     diff.ConfigChanges,
		FileChanges: diff.FileChanges,
		ApplyHint:   "Apply the reviewed Redis config directives to master redis.conf or via CONFIG SET explicitly.",
	}, nil
}

func (d *RedisDriver) writeOverrideConfig(baseCfg, dstPath, dataDir string, port int, userDelta map[string]string) error {
	merged := make(map[string]string, len(userDelta)+4)
	for k, v := range userDelta {
		merged[k] = v
	}
	// Always isolate network bind and storage directory inside this worktree branch.
	merged["bind"] = "127.0.0.1"
	merged["port"] = strconv.Itoa(port)
	merged["dir"] = dataDir
	merged["pidfile"] = filepath.Join(filepath.Dir(dstPath), "redis.pid")
	_, err := RenderConfigOverlay(ConfigFormatRedis, baseCfg, dstPath, merged)
	return err
}

func (d *RedisDriver) startChildRedis(ctx context.Context, opts map[string]string, rec *BranchRecord) error {
	cfgPath, logPath, port := rec.ConfigPath, rec.LogPath, rec.Port
	bin := strings.TrimSpace(opts["redis_server_bin"])
	if bin == "" {
		found, err := exec.LookPath("redis-server")
		if err != nil {
			return fmt.Errorf("redis-server not found on PATH: %w", err)
		}
		bin = found
	}
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return fmt.Errorf("open redis branch log %s: %w", logPath, err)
	}
	cmd := exec.Command(bin, cfgPath)
	detachManagedCmd(cmd)
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	if err := cmd.Start(); err != nil {
		_ = logFile.Close()
		return fmt.Errorf("start isolated redis-server: %w", err)
	}
	pid := cmd.Process.Pid
	_ = logFile.Close()
	if err := rec.recordProcess(ctx, pid); err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return err
	}
	// Reap the child asynchronously if this caller outlives redis-server
	// (long-lived runtime service, MCP server, or tests); otherwise a stopped
	// child stays a zombie and kill(pid, 0) keeps reporting it alive.
	go func() { _ = cmd.Wait() }()
	// Wait for TCP readiness on loopback.
	if err := WaitTCPReady(ctx, port, 5*time.Second); err != nil {
		_ = cmd.Process.Kill()
		rec.clearProcess()
		return fmt.Errorf("isolated redis-server (pid %d) did not accept connections on 127.0.0.1:%d: %w", pid, port, err)
	}
	if live, err := rec.processRunning(ctx); err != nil || !live {
		_ = cmd.Process.Kill()
		rec.clearProcess()
		if err != nil {
			return err
		}
		return fmt.Errorf("redis-server PID %d exited during startup", pid)
	}
	return nil
}

func (d *RedisDriver) refreshDelta(rec *BranchRecord) {
	if rec.Mode != ModeBranch && rec.Mode != ModeEphemeral {
		rec.DeltaBytes = 0
		rec.BudgetStatus = BudgetUnlimited
		return
	}
	if rec.BaseSnapshotDir != "" {
		_, delta, _ := DiffTrees(rec.BaseSnapshotDir, rec.DataDir)
		rec.DeltaBytes = delta
	} else {
		sz, _ := MeasureDirBytes(rec.DataDir)
		rec.DeltaBytes = sz
	}
	rec.BudgetStatus = EvaluateBudget(rec.DeltaBytes, rec.MaxDeltaBytes)
}

func deterministicRedisDB(worktreeID, resourceName string, opts map[string]string) int {
	if opts != nil {
		if raw := strings.TrimSpace(opts["db_index"]); raw != "" {
			if n, err := strconv.Atoi(raw); err == nil && n >= 1 && n <= 15 {
				return n
			}
		}
	}
	h := sha256.Sum256([]byte(worktreeID + ":" + resourceName))
	// Reserve DB 0 for master; pick deterministic DB in [1, 15].
	return 1 + int(binary.BigEndian.Uint16(h[:2])%15)
}

func withRedisDBIndex(rawURL string, db int) (string, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return "", fmt.Errorf("parse redis source.url %q: %w", rawURL, err)
	}
	u.Path = "/" + strconv.Itoa(db)
	return u.String(), nil
}

func parseRedisEndpoint(rawURL string) (hostPort, password string, ok bool) {
	u, err := url.Parse(rawURL)
	if err != nil || u.Host == "" {
		return "", "", false
	}
	host := u.Hostname()
	port := u.Port()
	if port == "" {
		port = "6379"
	}
	if u.User != nil {
		password, _ = u.User.Password()
	}
	return net.JoinHostPort(host, port), password, true
}

func splitRedisHostPort(rawURL string) (host, port string, ok bool) {
	u, err := url.Parse(rawURL)
	if err != nil || u.Host == "" {
		return "", "", false
	}
	host = u.Hostname()
	port = u.Port()
	if port == "" {
		port = "6379"
	}
	return host, port, true
}

// Minimal stdlib RESP2 client helpers (zero third-party dependency, no redis-cli needed).
func redisRoundTrip(ctx context.Context, addr, password string, args ...string) (string, error) {
	d := net.Dialer{Timeout: 1500 * time.Millisecond}
	conn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return "", err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
	r := bufio.NewReader(conn)
	if password != "" {
		if _, err := writeRESP(conn, "AUTH", password); err != nil {
			return "", err
		}
		if _, err := readRESPReply(r); err != nil {
			return "", err
		}
	}
	if _, err := writeRESP(conn, args...); err != nil {
		return "", err
	}
	return readRESPReply(r)
}

func readRESPReply(r *bufio.Reader) (string, error) {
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
			return "", fmt.Errorf("invalid RESP bulk length %q: %w", line, err)
		}
		if n < 0 {
			return "", nil
		}
		buf := make([]byte, n+2)
		if _, err := io.ReadFull(r, buf); err != nil {
			return "", err
		}
		return string(buf[:n]), nil
	default:
		return line, nil
	}
}

func writeRESP(conn net.Conn, args ...string) (int, error) {
	var b strings.Builder
	fmt.Fprintf(&b, "*%d\r\n", len(args))
	for _, a := range args {
		fmt.Fprintf(&b, "$%d\r\n%s\r\n", len(a), a)
	}
	return conn.Write([]byte(b.String()))
}

func redisSaveWait(ctx context.Context, addr, password string, timeout time.Duration) error {
	if _, err := redisRoundTrip(ctx, addr, password, "BGSAVE"); err != nil {
		if !strings.Contains(strings.ToLower(err.Error()), "already in progress") {
			return err
		}
	}
	deadline := time.Now().Add(timeout)
	for {
		info, err := redisRoundTrip(ctx, addr, password, "INFO", "persistence")
		if err != nil {
			return err
		}
		if !redisInfoFieldEquals(info, "rdb_bgsave_in_progress", "1") {
			if redisInfoFieldEquals(info, "rdb_last_bgsave_status", "err") {
				return errors.New("redis BGSAVE finished with rdb_last_bgsave_status=err")
			}
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("timed out waiting for redis BGSAVE after %s", timeout)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(25 * time.Millisecond):
		}
	}
}

func redisInfoFieldEquals(info, key, want string) bool {
	prefix := key + ":"
	for _, raw := range strings.Split(info, "\n") {
		line := strings.TrimSpace(raw)
		if strings.HasPrefix(line, prefix) {
			return strings.TrimSpace(strings.TrimPrefix(line, prefix)) == want
		}
	}
	return false
}

func redisFlushDB(ctx context.Context, addr, password string, db int) error {
	if db <= 0 {
		return errors.New("refusing FLUSHDB on Redis DB 0 (master)")
	}
	d := net.Dialer{Timeout: 1500 * time.Millisecond}
	conn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
	r := bufio.NewReader(conn)
	if password != "" {
		if _, err := writeRESP(conn, "AUTH", password); err != nil {
			return err
		}
		if _, err := readRESPReply(r); err != nil {
			return err
		}
	}
	if _, err := writeRESP(conn, "SELECT", strconv.Itoa(db)); err != nil {
		return err
	}
	if _, err := readRESPReply(r); err != nil {
		return err
	}
	if _, err := writeRESP(conn, "FLUSHDB"); err != nil {
		return err
	}
	_, err = readRESPReply(r)
	return err
}
