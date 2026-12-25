package statebranch

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/sheathedsharp/option-berth/engine/internal/groups"
)

var safePGIdent = regexp.MustCompile(`[^a-zA-Z0-9_]+`)

// PostgresDriver implements horizontal PostgreSQL state branching across BOTH
// compute isolation axes while enforcing strict master-safety guards:
//
//   - compute=shared: creates a logical worktree database via
//     `CREATE DATABASE "<base>_<wt_id>" TEMPLATE "<template>"` on the master
//     server; drops ONLY that branch database on destroy (never master!).
//   - compute=dedicated: enforces CheckPGDataSafeToClone (refuses raw cloning
//     of live hot PGDATA with active postmaster.pid!), obtains a clean golden
//     base via `source.snapshot_dir`, `source.snapshot_cmd`, or `pg_basebackup`
//     against `source.url`, stores it in the shared golden base pool,
//     CoW-clones it into the worktree branch dir, layers minimal
//     `oberth.override.conf` via `postgresql.auto.conf` (`listen_addresses`,
//     `port`, `unix_socket_directories`, + user `config_delta`), and manages an
//     isolated `pg_ctl` child Postgres instance.
type PostgresDriver struct{}

func NewPostgresDriver() *PostgresDriver { return &PostgresDriver{} }

func (d *PostgresDriver) Name() string { return "postgres" }

func (d *PostgresDriver) Capabilities() Capabilities {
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

func (d *PostgresDriver) Snapshot(ctx context.Context, req SnapshotRequest) (SnapshotResult, error) {
	if req.Branch != nil && req.Branch.DataDir != "" {
		// Quiesce dedicated branch cleanly before CoW checkpoint so checkpoint is crash-free.
		livePID := activePGPid(*req.Branch)
		wasRunning := livePID > 0
		if wasRunning {
			if err := d.stopPG(ctx, req.Resource.Options, req.Branch.DataDir, livePID); err != nil {
				return SnapshotResult{}, fmt.Errorf("stop postgres before checkpoint: %w", err)
			}
		}
		rep, cloneErr := CloneTree(req.Branch.DataDir, req.TargetDir)
		var restartErr error
		if wasRunning && !strings.EqualFold(req.Resource.Options["skip_process_start"], "true") {
			_, restartErr = d.startPG(ctx, req.Resource.Options, req.Branch.DataDir, req.Branch.LogPath, req.Branch.Port)
		}
		if cloneErr != nil {
			return SnapshotResult{}, cloneErr
		}
		if restartErr != nil {
			return SnapshotResult{}, fmt.Errorf("restart postgres after checkpoint: %w", restartErr)
		}
		return SnapshotResult{Path: req.TargetDir, Strategy: rep.Strategy, Bytes: rep.Bytes}, nil
	}
	strategy, err := d.populateCleanPGData(ctx, req.Resource, req.ManifestDir, req.TargetDir)
	if err != nil {
		return SnapshotResult{}, err
	}
	sz, _ := MeasureDirBytes(req.TargetDir)
	return SnapshotResult{Path: req.TargetDir, Strategy: strategy, Bytes: sz}, nil
}

func (d *PostgresDriver) Fork(ctx context.Context, req ForkRequest) (ForkResult, error) {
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

	if mode == ModeShared || mode == ModeReadonly {
		masterURL := strings.TrimSpace(req.Resource.Source.URL)
		if masterURL == "" {
			return ForkResult{}, fmt.Errorf("postgres state %q (mode=%s) requires source.url", req.Resource.Name, mode)
		}
		rec.State = StateReady
		rec.StorageStrategy = StrategySharedReference
		rec.Bindings["url"] = masterURL
		rec.Bindings["dsn"] = masterURL
		if host, portStr, dbName, ok := parsePGURL(masterURL); ok {
			rec.Bindings["host"] = host
			rec.Bindings["port"] = portStr
			rec.Bindings["database"] = dbName
		}
		if mode == ModeReadonly {
			rec.Bindings["readonly"] = "true"
		}
		rec.BudgetStatus = BudgetUnlimited
		return ForkResult{Record: rec}, nil
	}

	// Shared compute: logical database branched from master template DB.
	if compute == ComputeShared {
		masterURL := strings.TrimSpace(req.Resource.Source.URL)
		if masterURL == "" {
			return ForkResult{}, fmt.Errorf("postgres state %q with compute=shared requires source.url", req.Resource.Name)
		}
		host, portStr, baseDB, ok := parsePGURL(masterURL)
		if !ok {
			return ForkResult{}, fmt.Errorf("postgres state %q has invalid source.url %q", req.Resource.Name, masterURL)
		}
		if baseDB == "" {
			baseDB = "postgres"
		}
		templateDB := strings.TrimSpace(req.Resource.Options["template_db"])
		if templateDB == "" {
			templateDB = baseDB
		}
		branchDB := buildPGBranchDBName(baseDB, req.WorktreeID)
		branchURL, err := replacePGDatabase(masterURL, branchDB)
		if err != nil {
			return ForkResult{}, err
		}
		if !strings.EqualFold(req.Resource.Options["skip_process_start"], "true") {
			if err := d.createLogicalDB(ctx, req.Resource.Options, masterURL, branchDB, templateDB, mode == ModeEphemeral); err != nil {
				return ForkResult{}, err
			}
		}
		rec.State = StateReady
		rec.StorageStrategy = StrategyLogicalDB
		rec.ProviderData["branch_db"] = branchDB
		rec.ProviderData["master_url"] = masterURL
		rec.ProviderData["template_db"] = templateDB
		rec.Bindings["url"] = branchURL
		rec.Bindings["dsn"] = branchURL
		rec.Bindings["host"] = host
		rec.Bindings["port"] = portStr
		rec.Bindings["database"] = branchDB
		rec.Bindings["branch"] = req.WorktreeID
		rec.BudgetStatus = BudgetUnlimited
		return ForkResult{Record: rec}, nil
	}

	// Dedicated compute: safety-checked clean golden base -> CoW PGDATA -> minimal override conf -> isolated pg_ctl.
	dataDir := filepath.Join(req.BranchDir, "pgdata")
	rec.DataDir = dataDir
	rec.ConfigPath = filepath.Join(req.BranchDir, "oberth.override.conf")
	rec.LogPath = filepath.Join(req.BranchDir, "postgres.log")

	if mode == ModeEphemeral {
		if err := os.MkdirAll(dataDir, 0o700); err != nil {
			return ForkResult{}, err
		}
		if !strings.EqualFold(req.Resource.Options["skip_process_start"], "true") {
			if err := d.initEmptyPGData(ctx, req.Resource.Options, dataDir); err != nil {
				return ForkResult{}, err
			}
		}
		rec.StorageStrategy = StrategyNone
		if rec.ForkedFrom == "" {
			rec.ForkedFrom = "ephemeral"
		}
	} else {
		baseDir := req.BaseSnapshotDir
		baseID := req.BaseSnapshotID
		if baseDir == "" {
			// Enforce master safety guard BEFORE touching anything when source.data_dir is used.
			if rawData := resolveManifestPath(req.Resource.Source.DataDir, req.ManifestDir); rawData != "" &&
				strings.TrimSpace(req.Resource.Source.SnapshotDir) == "" &&
				strings.TrimSpace(req.Resource.Source.SnapshotCmd) == "" {
				if err := CheckPGDataSafeToClone(rawData); err != nil {
					return ForkResult{}, err
				}
			}
			sourceKey := d.sourceKey(req.Resource, req.ManifestDir)
			if sourceKey == "" {
				return ForkResult{}, fmt.Errorf("postgres state %q (mode=branch, compute=dedicated) requires source.snapshot_dir, source.snapshot_cmd, source.url, or a stopped source.data_dir", req.Resource.Name)
			}
			if req.BasePool != nil {
				meta, poolData, err := req.BasePool.EnsureCtx(ctx, d.Name(), sourceKey, req.RefreshBase, func(target string) (StorageStrategy, error) {
					return d.populateCleanPGData(ctx, req.Resource, req.ManifestDir, target)
				})
				if err != nil {
					return ForkResult{}, fmt.Errorf("prepare postgres golden base for %q: %w", req.Resource.Name, err)
				}
				baseID = meta.ID
				baseDir = poolData
			} else {
				baseDir = resolveResourceSourceDir(req.Resource.Source.SnapshotDir, req.Resource.Source.DataDir, req.ManifestDir)
			}
		}
		// Never clone a hot PGDATA directory even if passed via sibling/base path.
		if err := CheckPGDataSafeToClone(baseDir); err != nil {
			return ForkResult{}, err
		}
		rep, err := CloneTree(baseDir, dataDir)
		if err != nil {
			return ForkResult{}, fmt.Errorf("CoW clone PGDATA for %q: %w", req.Resource.Name, err)
		}
		// Postgres requires 0700 permissions on PGDATA.
		_ = os.Chmod(dataDir, 0o700)
		rec.StorageStrategy = rep.Strategy
		rec.BaseSnapshotID = baseID
		rec.BaseSnapshotDir = baseDir
		if rec.ForkedFrom == "" {
			rec.ForkedFrom = "master"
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
	if err := d.writePGConfigOverlay(baseCfg, rec.ConfigPath, dataDir, port, rec.ConfigDelta); err != nil {
		return ForkResult{}, err
	}

	dbName := "postgres"
	if _, _, parsedDB, ok := parsePGURL(req.Resource.Source.URL); ok && parsedDB != "" {
		dbName = parsedDB
	}
	if optDB := strings.TrimSpace(req.Resource.Options["database"]); optDB != "" {
		dbName = optDB
	}
	branchURL := buildDedicatedPGURL(req.Resource.Source.URL, port, dbName)
	rec.Bindings["host"] = "127.0.0.1"
	rec.Bindings["port"] = strconv.Itoa(port)
	rec.Bindings["database"] = dbName
	rec.Bindings["url"] = branchURL
	rec.Bindings["dsn"] = branchURL
	rec.Bindings["dir"] = dataDir
	if sockDir := strings.TrimSpace(rec.ConfigDelta["unix_socket_directories"]); sockDir != "" {
		rec.Bindings["socket_dir"] = sockDir
	}
	rec.Bindings["config"] = rec.ConfigPath
	rec.Bindings["branch"] = req.WorktreeID

	if strings.EqualFold(req.Resource.Options["skip_process_start"], "true") {
		rec.State = StateReady
		rec.Detail = "prepared CoW PGDATA and minimal oberth.override.conf (process start skipped by option)"
	} else {
		pid, err := d.startPG(ctx, req.Resource.Options, dataDir, rec.LogPath, port)
		if err != nil {
			rec.State = StateStopped
			rec.Detail = err.Error()
			rec.Hint = "ensure pg_ctl is on PATH, or use compute: shared with source.url"
			return ForkResult{Record: rec}, err
		}
		rec.PID = pid
		rec.State = StateRunning
	}

	d.refreshDelta(&rec)
	return ForkResult{Record: rec}, nil
}

func (d *PostgresDriver) Status(_ context.Context, req StatusRequest) (StatusResult, error) {
	rec := req.Record
	if rec.Mode == ModeShared || rec.Mode == ModeReadonly || rec.Compute == ComputeShared {
		rec.State = StateReady
		rec.BudgetStatus = BudgetUnlimited
		return StatusResult{Record: rec}, nil
	}
	if rec.DataDir == "" {
		rec.State = StateNotCreated
		return StatusResult{Record: rec}, nil
	}
	if _, err := os.Stat(rec.DataDir); errors.Is(err, os.ErrNotExist) {
		rec.State = StateBroken
		rec.Detail = "branch PGDATA missing on disk"
		return StatusResult{Record: rec}, nil
	}
	if pid := activePGPid(rec); pid > 0 {
		rec.PID = pid
		rec.State = StateRunning
	} else if rec.State == StateSuspended {
		rec.PID = 0
	} else if strings.EqualFold(req.Resource.Options["skip_process_start"], "true") {
		rec.State = StateReady
	} else {
		rec.PID = 0
		rec.State = StateStopped
	}
	d.refreshDelta(&rec)
	return StatusResult{Record: rec}, nil
}

func (d *PostgresDriver) Rewind(ctx context.Context, req RewindRequest) (RewindResult, error) {
	rec := req.Record
	if rec.Mode == ModeShared || rec.Mode == ModeReadonly {
		return RewindResult{}, fmt.Errorf("cannot rewind postgres %q in mode %q", rec.Resource, rec.Mode)
	}
	if rec.Compute == ComputeShared {
		masterURL := rec.ProviderData["master_url"]
		branchDB := rec.ProviderData["branch_db"]
		templateDB := rec.ProviderData["template_db"]
		if !strings.EqualFold(req.Resource.Options["skip_process_start"], "true") {
			if err := d.dropLogicalDB(ctx, req.Resource.Options, masterURL, branchDB); err != nil {
				return RewindResult{}, err
			}
			if err := d.createLogicalDB(ctx, req.Resource.Options, masterURL, branchDB, templateDB, rec.Mode == ModeEphemeral); err != nil {
				return RewindResult{}, err
			}
		}
		rec.UpdatedAt = time.Now().UTC()
		return RewindResult{Record: rec}, nil
	}

	livePID := activePGPid(rec)
	wasRunning := livePID > 0
	if wasRunning {
		if err := d.stopPG(ctx, req.Resource.Options, rec.DataDir, livePID); err != nil {
			return RewindResult{}, fmt.Errorf("stop postgres before rewind: %w", err)
		}
		rec.PID = 0
	}
	if req.TargetPath != "" {
		if err := CheckPGDataSafeToClone(req.TargetPath); err != nil {
			return RewindResult{}, err
		}
		rep, err := CloneTree(req.TargetPath, rec.DataDir)
		if err != nil {
			return RewindResult{}, fmt.Errorf("rewind PGDATA for %q: %w", rec.Resource, err)
		}
		_ = os.Chmod(rec.DataDir, 0o700)
		rec.StorageStrategy = rep.Strategy
	}
	if req.TargetConfigDelta != nil {
		rec.ConfigDelta = cloneStringMap(req.TargetConfigDelta)
	}
	baseCfg := resolveManifestPath(req.Resource.Source.ConfigFile, req.ManifestDir)
	if err := d.writePGConfigOverlay(baseCfg, rec.ConfigPath, rec.DataDir, rec.Port, rec.ConfigDelta); err != nil {
		return RewindResult{}, err
	}
	if wasRunning && !strings.EqualFold(req.Resource.Options["skip_process_start"], "true") {
		pid, err := d.startPG(ctx, req.Resource.Options, rec.DataDir, rec.LogPath, rec.Port)
		if err != nil {
			rec.State = StateStopped
			rec.Detail = err.Error()
			return RewindResult{Record: rec}, err
		}
		rec.PID = pid
		rec.State = StateRunning
	}
	rec.UpdatedAt = time.Now().UTC()
	rec.LastActiveAt = rec.UpdatedAt
	d.refreshDelta(&rec)
	return RewindResult{Record: rec}, nil
}

func (d *PostgresDriver) Suspend(ctx context.Context, req SuspendRequest) (BranchRecord, error) {
	rec := req.Record
	if pid := activePGPid(rec); pid > 0 {
		_ = d.stopPG(ctx, req.Resource.Options, rec.DataDir, pid)
	}
	rec.PID = 0
	rec.State = StateSuspended
	rec.UpdatedAt = time.Now().UTC()
	d.refreshDelta(&rec)
	return rec, nil
}

func (d *PostgresDriver) Wake(ctx context.Context, req SuspendRequest) (BranchRecord, error) {
	rec := req.Record
	if rec.Compute != ComputeDedicated || rec.Mode == ModeShared || rec.Mode == ModeReadonly {
		rec.State = StateReady
		return rec, nil
	}
	if pid := activePGPid(rec); pid > 0 {
		rec.PID = pid
		rec.State = StateRunning
		return rec, nil
	}
	port, err := AllocateLocalPort(rec.WorktreeID, rec.Resource, rec.Port)
	if err != nil {
		return rec, err
	}
	rec.Port = port
	dbName := rec.Bindings["database"]
	if dbName == "" {
		dbName = "postgres"
	}
	sourceURL := req.Resource.Source.URL
	if sourceURL == "" {
		sourceURL = rec.Bindings["url"]
	}
	branchURL := buildDedicatedPGURL(sourceURL, port, dbName)
	rec.Bindings["port"] = strconv.Itoa(port)
	rec.Bindings["url"] = branchURL
	rec.Bindings["dsn"] = branchURL
	baseCfg := resolveManifestPath(req.Resource.Source.ConfigFile, req.ManifestDir)
	if err := d.writePGConfigOverlay(baseCfg, rec.ConfigPath, rec.DataDir, port, rec.ConfigDelta); err != nil {
		return rec, err
	}
	if strings.EqualFold(req.Resource.Options["skip_process_start"], "true") {
		rec.State = StateReady
	} else {
		pid, err := d.startPG(ctx, req.Resource.Options, rec.DataDir, rec.LogPath, port)
		if err != nil {
			rec.State = StateStopped
			rec.Detail = err.Error()
			return rec, err
		}
		rec.PID = pid
		rec.State = StateRunning
	}
	rec.UpdatedAt = time.Now().UTC()
	rec.LastActiveAt = rec.UpdatedAt
	return rec, nil
}

func (d *PostgresDriver) Destroy(ctx context.Context, req DestroyRequest) (DestroyResult, error) {
	rec := req.Record
	if pid := activePGPid(rec); pid > 0 {
		_ = d.stopPG(ctx, req.Resource.Options, rec.DataDir, pid)
	}
	if rec.Compute == ComputeShared && rec.Mode != ModeShared && rec.Mode != ModeReadonly {
		if !strings.EqualFold(req.Resource.Options["skip_process_start"], "true") {
			if branchDB := rec.ProviderData["branch_db"]; branchDB != "" {
				_ = d.dropLogicalDB(ctx, req.Resource.Options, rec.ProviderData["master_url"], branchDB)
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

func (d *PostgresDriver) Diff(_ context.Context, req DiffRequest) (StateDiff, error) {
	rec := req.Record
	baseCfg := resolveManifestPath(req.Resource.Source.ConfigFile, req.ManifestDir)
	cfgChanges := DiffConfigDelta(ConfigFormatPostgres, baseCfg, rec.ConfigDelta)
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
		Summary:       fmt.Sprintf("%d PGDATA file change(s), %d postgresql config override(s)", len(fileChanges), len(cfgChanges)),
	}, nil
}

func (d *PostgresDriver) Promote(ctx context.Context, req PromoteRequest) (PromoteExport, error) {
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
		ConfigPatch: RenderPromotePatch(ConfigFormatPostgres, req.Record.Resource, req.Record.ConfigDelta),
		Changes:     diff.ConfigChanges,
		FileChanges: diff.FileChanges,
		ApplyHint:   "Review the exported postgresql.conf overrides and schema migrations before applying to master intentionally.",
	}, nil
}

func (d *PostgresDriver) sourceKey(res groups.StateResource, manifestDir string) string {
	if s := resolveManifestPath(res.Source.SnapshotDir, manifestDir); s != "" {
		return "snapshot_dir:" + s
	}
	if c := strings.TrimSpace(res.Source.SnapshotCmd); c != "" {
		return "snapshot_cmd:" + c
	}
	if raw := resolveManifestPath(res.Source.DataDir, manifestDir); raw != "" {
		return "data_dir:" + raw
	}
	if u := strings.TrimSpace(res.Source.URL); u != "" {
		return "url:" + u
	}
	return ""
}

func (d *PostgresDriver) populateCleanPGData(ctx context.Context, res groups.StateResource, manifestDir, targetDir string) (StorageStrategy, error) {
	if snapDir := resolveManifestPath(res.Source.SnapshotDir, manifestDir); snapDir != "" {
		if err := CheckPGDataSafeToClone(snapDir); err != nil {
			return "", err
		}
		rep, err := CloneTree(snapDir, targetDir)
		if err != nil {
			return "", err
		}
		return rep.Strategy, nil
	}
	if snapCmd := strings.TrimSpace(res.Source.SnapshotCmd); snapCmd != "" {
		cmd := exec.CommandContext(ctx, "sh", "-c", snapCmd)
		if manifestDir != "" {
			cmd.Dir = manifestDir
		}
		cmd.Env = append(os.Environ(), "BERTH_SNAPSHOT_DIR="+targetDir)
		if out, err := cmd.CombinedOutput(); err != nil {
			return "", fmt.Errorf("snapshot_cmd failed: %w (%s)", err, strings.TrimSpace(string(out)))
		}
		return StrategyExternal, nil
	}
	if dataDir := resolveManifestPath(res.Source.DataDir, manifestDir); dataDir != "" {
		if err := CheckPGDataSafeToClone(dataDir); err != nil {
			return "", err
		}
		rep, err := CloneTree(dataDir, targetDir)
		if err != nil {
			return "", err
		}
		return rep.Strategy, nil
	}
	if masterURL := strings.TrimSpace(res.Source.URL); masterURL != "" {
		bin := strings.TrimSpace(res.Options["pg_basebackup_bin"])
		if bin == "" {
			var err error
			bin, err = exec.LookPath("pg_basebackup")
			if err != nil {
				return "", fmt.Errorf("pg_basebackup not found on PATH (needed for safe dedicated snapshot from source.url): %w", err)
			}
		}
		cmd := exec.CommandContext(ctx, bin, "-D", targetDir, "-d", masterURL, "--checkpoint=fast", "--wal-method=stream")
		if out, err := cmd.CombinedOutput(); err != nil {
			return "", fmt.Errorf("pg_basebackup failed: %w (%s)", err, strings.TrimSpace(string(out)))
		}
		return StrategyExternal, nil
	}
	return "", errors.New("no valid postgres baseline source configured")
}

func (d *PostgresDriver) writePGConfigOverlay(baseCfg, overridePath, dataDir string, port int, userDelta map[string]string) error {
	merged := make(map[string]string, len(userDelta)+4)
	for k, v := range userDelta {
		merged[k] = v
	}
	merged["listen_addresses"] = "127.0.0.1"
	merged["port"] = strconv.Itoa(port)
	if _, ok := merged["unix_socket_directories"]; !ok {
		// Disable Unix-domain sockets by default so deep BERTH_HOME paths never hit
		// SUN_LEN (104B macOS / 108B Linux) and distro defaults like /var/run/postgresql
		// never fail permissions under non-postgres users.
		merged["unix_socket_directories"] = ""
	}
	if _, err := RenderConfigOverlay(ConfigFormatPostgres, baseCfg, overridePath, merged); err != nil {
		return err
	}
	// Wire our minimal override conf via postgresql.auto.conf inside the cloned PGDATA
	// so master's postgresql.conf is never mutated.
	autoPath := filepath.Join(dataDir, "postgresql.auto.conf")
	includeLine := fmt.Sprintf("include_if_exists '%s'\n", escapePostgresSingleQuote(overridePath))
	existing, _ := os.ReadFile(autoPath)
	if !strings.Contains(string(existing), includeLine) {
		var b strings.Builder
		b.Write(existing)
		if len(existing) > 0 && existing[len(existing)-1] != '\n' {
			b.WriteByte('\n')
		}
		b.WriteString("# Managed by option-berth state branch\n")
		b.WriteString(includeLine)
		if err := os.WriteFile(autoPath, []byte(b.String()), 0o600); err != nil {
			return err
		}
	}
	return nil
}

func (d *PostgresDriver) initEmptyPGData(ctx context.Context, opts map[string]string, dataDir string) error {
	bin := strings.TrimSpace(opts["initdb_bin"])
	if bin == "" {
		var err error
		bin, err = exec.LookPath("initdb")
		if err != nil {
			return fmt.Errorf("initdb not found on PATH: %w", err)
		}
	}
	cmd := exec.CommandContext(ctx, bin, "-D", dataDir, "--auth=trust", "--no-locale", "--encoding=UTF8")
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("initdb failed: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func (d *PostgresDriver) startPG(ctx context.Context, opts map[string]string, dataDir, logPath string, port int) (int, error) {
	bin := strings.TrimSpace(opts["pg_ctl_bin"])
	if bin == "" {
		var err error
		bin, err = exec.LookPath("pg_ctl")
		if err != nil {
			return 0, fmt.Errorf("pg_ctl not found on PATH: %w", err)
		}
	}
	cmd := exec.CommandContext(ctx, bin, "-D", dataDir, "-l", logPath, "-w", "start")
	if out, err := cmd.CombinedOutput(); err != nil {
		return 0, fmt.Errorf("pg_ctl start failed: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	if err := WaitTCPReady(ctx, port, 8*time.Second); err != nil {
		return 0, err
	}
	return readPGPid(dataDir), nil
}

func (d *PostgresDriver) stopPG(ctx context.Context, opts map[string]string, dataDir string, pid int) error {
	bin := strings.TrimSpace(opts["pg_ctl_bin"])
	if bin == "" {
		bin, _ = exec.LookPath("pg_ctl")
	}
	if bin != "" && dataDir != "" {
		cmd := exec.CommandContext(ctx, bin, "-D", dataDir, "-m", "fast", "-w", "stop")
		if err := cmd.Run(); err == nil {
			return nil
		}
	}
	return StopManagedProcess(pid, 4*time.Second)
}

func (d *PostgresDriver) createLogicalDB(ctx context.Context, opts map[string]string, masterURL, branchDB, templateDB string, empty bool) error {
	bin := strings.TrimSpace(opts["psql_bin"])
	if bin == "" {
		var err error
		bin, err = exec.LookPath("psql")
		if err != nil {
			return fmt.Errorf("psql not found on PATH (needed for compute=shared postgres branching): %w", err)
		}
	}
	adminURL, err := replacePGDatabase(masterURL, "postgres")
	if err != nil {
		adminURL = masterURL
	}
	// Idempotent check: skip creation if branch DB already exists.
	checkSQL := fmt.Sprintf("SELECT 1 FROM pg_database WHERE datname = '%s'", escapePostgresSingleQuote(branchDB))
	checkCmd := exec.CommandContext(ctx, bin, adminURL, "-tAc", checkSQL)
	if out, err := checkCmd.Output(); err == nil && strings.TrimSpace(string(out)) == "1" {
		return nil
	}
	createSQL := fmt.Sprintf(`CREATE DATABASE "%s"`, branchDB)
	if !empty && templateDB != "" {
		createSQL += fmt.Sprintf(` TEMPLATE "%s"`, sanitizePGIdent(templateDB))
	}
	cmd := exec.CommandContext(ctx, bin, adminURL, "-v", "ON_ERROR_STOP=1", "-c", createSQL)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("create branch database %q failed: %w (%s)", branchDB, err, strings.TrimSpace(string(out)))
	}
	return nil
}

func (d *PostgresDriver) dropLogicalDB(ctx context.Context, opts map[string]string, masterURL, branchDB string) error {
	if branchDB == "" || !strings.Contains(branchDB, "_wt_") {
		return fmt.Errorf("refusing to drop database %q without option-berth worktree suffix", branchDB)
	}
	bin := strings.TrimSpace(opts["psql_bin"])
	if bin == "" {
		var err error
		bin, err = exec.LookPath("psql")
		if err != nil {
			return err
		}
	}
	adminURL, err := replacePGDatabase(masterURL, "postgres")
	if err != nil {
		adminURL = masterURL
	}
	dropSQL := fmt.Sprintf(`DROP DATABASE IF EXISTS "%s" WITH (FORCE)`, sanitizePGIdent(branchDB))
	cmd := exec.CommandContext(ctx, bin, adminURL, "-v", "ON_ERROR_STOP=1", "-c", dropSQL)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("drop branch database %q failed: %w (%s)", branchDB, err, strings.TrimSpace(string(out)))
	}
	return nil
}

func (d *PostgresDriver) refreshDelta(rec *BranchRecord) {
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

func readPGPid(dataDir string) int {
	raw, err := os.ReadFile(filepath.Join(dataDir, "postmaster.pid"))
	if err != nil {
		return 0
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) == 0 {
		return 0
	}
	pid, _ := strconv.Atoi(strings.TrimSpace(lines[0]))
	return pid
}

func activePGPid(rec BranchRecord) int {
	if rec.DataDir != "" {
		if pid := readPGPid(rec.DataDir); pid > 0 && IsProcessAlive(pid) {
			return pid
		}
	}
	if rec.PID > 0 && IsProcessAlive(rec.PID) {
		return rec.PID
	}
	return 0
}

func buildDedicatedPGURL(sourceURL string, port int, dbName string) string {
	u := &url.URL{
		Scheme:   "postgres",
		Host:     fmt.Sprintf("127.0.0.1:%d", port),
		Path:     "/" + dbName,
		RawQuery: "sslmode=disable",
	}
	if parsed, err := url.Parse(strings.TrimSpace(sourceURL)); err == nil && parsed.User != nil {
		u.User = parsed.User
	}
	return u.String()
}

func buildPGBranchDBName(baseDB, worktreeID string) string {
	wt := sanitizePGIdent(worktreeID)
	if !strings.HasPrefix(wt, "wt_") {
		wt = "wt_" + wt
	}
	base := sanitizePGIdent(baseDB)
	const maxLen = 60
	maxBase := maxLen - 1 - len(wt)
	if maxBase < 1 {
		if len(wt) > maxLen {
			return wt[:maxLen]
		}
		return wt
	}
	if len(base) > maxBase {
		base = strings.TrimRight(base[:maxBase], "_")
	}
	if base == "" {
		base = "db"
	}
	return base + "_" + wt
}

func parsePGURL(rawURL string) (host, port, db string, ok bool) {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.Host == "" {
		return "", "", "", false
	}
	host = u.Hostname()
	port = u.Port()
	if port == "" {
		port = "5432"
	}
	db = strings.TrimPrefix(u.Path, "/")
	return host, port, db, true
}

func replacePGDatabase(rawURL, db string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return "", err
	}
	u.Path = "/" + db
	return u.String(), nil
}

func sanitizePGIdent(s string) string {
	clean := safePGIdent.ReplaceAllString(strings.ToLower(strings.TrimSpace(s)), "_")
	clean = strings.Trim(clean, "_")
	if len(clean) > 60 {
		clean = clean[:60]
	}
	if clean == "" {
		return "branch_db"
	}
	return clean
}
