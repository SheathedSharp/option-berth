package cmd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/sheathedsharp/option-berth/engine/internal/docker"
	"github.com/sheathedsharp/option-berth/engine/internal/git"
	"github.com/sheathedsharp/option-berth/engine/internal/groups"
	"github.com/sheathedsharp/option-berth/engine/internal/mcp"
	"github.com/sheathedsharp/option-berth/engine/internal/ports"
	"github.com/sheathedsharp/option-berth/engine/internal/restartout"
	"github.com/sheathedsharp/option-berth/engine/internal/runtimecore"
	"github.com/sheathedsharp/option-berth/engine/internal/runtimesvc/client"
	"github.com/sheathedsharp/option-berth/engine/internal/runtimesvc/rpc"
	"github.com/sheathedsharp/option-berth/engine/internal/statebranch"
	"github.com/sheathedsharp/option-berth/engine/internal/store"
)

type inspectExecOpts struct {
	WorktreeDir      string
	Only             []string
	Mark             bool
	NoRuntimeService bool
	SkipWorld        bool
}

type inspectExecResult struct {
	Status statusDocument
	Brief  briefStatusDocument
	World  runtimecore.World
}

func execInspect(ctx context.Context, opts inspectExecOpts) (inspectExecResult, error) {
	dir := strings.TrimSpace(opts.WorktreeDir)
	if dir == "" {
		return inspectExecResult{}, usageError{fmt.Errorf("the path is empty")}
	}
	doc, err := buildStatusDocumentWith(ctx, dir, opts.Mark, opts.Only, opts.NoRuntimeService)
	if err != nil {
		return inspectExecResult{}, err
	}
	if len(opts.Only) > 0 {
		if err := scopeStatusDocument(&doc, opts.Only); err != nil {
			return inspectExecResult{}, err
		}
	}
	var world runtimecore.World
	if !opts.SkipWorld {
		world, err = runtimeInspectWorldFromDoc(ctx, doc, opts.NoRuntimeService)
		if err != nil {
			return inspectExecResult{}, err
		}
	}
	return inspectExecResult{
		Status: doc,
		Brief:  briefStatusFrom(doc),
		World:  world,
	}, nil
}

type worktreesExecOpts struct {
	WorktreeDir      string
	Gone             bool
	NoRuntimeService bool
}

// The inventory is validated as a whole. A failed scan cannot establish
// absence for any checkout. Keep paths and raw record errors out of reports.
func readWorktreeUnits() ([]statebranch.UnitRecord, string) {
	units, err := statebranch.DefaultManager().ListAllUnits()
	if err != nil {
		return nil, "State branches unknown. Check unit.json records before cleanup."
	}
	return units, ""
}

func execWorktrees(ctx context.Context, opts worktreesExecOpts) (worktreesDocument, error) {
	identities, err := storedWorktreesWith(ctx, opts.NoRuntimeService)
	if err != nil {
		return worktreesDocument{}, storageReadError(err)
	}

	// Merge live Git worktrees from the active repository (read-only, without
	// touching or creating the SQLite database) so fresh/manifestless repos
	// immediately discover primary and linked peer checkouts.
	gitBranchesByRoot := map[string]string{}
	if !opts.Gone {
		baseDir := strings.TrimSpace(opts.WorktreeDir)
		if baseDir == "" {
			if wd, wdErr := os.Getwd(); wdErr == nil {
				baseDir = wd
			}
		}
		if baseDir != "" {
			if _, inRepo := groups.Locate(baseDir); inRepo {
				if gitWTs, gitErr := git.ListWorktrees(ctx, baseDir); gitErr == nil {
					seenID := make(map[string]struct{}, len(identities))
					seenRoot := make(map[string]struct{}, len(identities))
					for _, rec := range identities {
						seenID[rec.Identity] = struct{}{}
						if strings.TrimSpace(rec.Root) != "" {
							seenRoot[canonicalPath(rec.Root)] = struct{}{}
						}
					}
					for _, wt := range gitWTs {
						if wt.Bare || strings.TrimSpace(wt.Path) == "" {
							continue
						}
						wtRoot := canonicalPath(wt.Path)
						if wt.Branch != "" {
							gitBranchesByRoot[wtRoot] = wt.Branch
						}
						id := groups.WorktreeTokenFor(wtRoot)
						if _, ok := seenID[id]; ok {
							continue
						}
						if _, ok := seenRoot[wtRoot]; ok {
							continue
						}
						groupName, _ := projectAt(wtRoot)
						if groupName == "" {
							groupName = filepath.Base(wtRoot)
						}
						identities = append(identities, store.WorktreeIdentity{
							Identity: id,
							Root:     wtRoot,
							Group:    groupName,
						})
						seenID[id] = struct{}{}
						seenRoot[wtRoot] = struct{}{}
					}
				}
			}
		}
	}

	facts, reachable, runtimeNote := worktreeRuntimeFactsByIdentityWith(ctx, opts.NoRuntimeService)
	units, inventoryError := readWorktreeUnits()
	stateUnitsByID := make(map[string]statebranch.UnitRecord, len(units))
	for _, u := range units {
		stateUnitsByID[u.WorktreeID] = u
	}

	// Probe Docker once for all Compose-backed checkouts rather than per row.
	var dockerContainers []docker.ObservedContainer
	needDocker := false
	for _, identity := range identities {
		if checkoutExists(identity.Root) && groups.HasComposeFile(identity.Root) {
			needDocker = true
			break
		}
	}
	if needDocker {
		probeCtx, cancel := context.WithTimeout(ctx, externalContainerProbeTimeout)
		if listed, dErr := listDockerContainers(probeCtx); dErr == nil {
			dockerContainers = listed
		}
		cancel()
	}

	rows := make([]worktreeIdentityRow, 0, len(identities))
	for _, identity := range identities {
		exists := checkoutExists(identity.Root)
		if opts.Gone && exists {
			continue
		}
		row := worktreeIdentityRow{
			Identity: identity.Identity,
			Root:     identity.Root,
			Group:    identity.Group,
			Exists:   exists,
		}
		if exists {
			mp := manifestAt(identity.Root) != ""
			row.ManifestPresent = &mp
		}
		if u, ok := stateUnitsByID[identity.Identity]; ok && len(u.Branches) > 0 {
			cnt := len(u.Branches)
			delta := u.TotalDelta
			row.StateBranches = &cnt
			row.StateDeltaBytes = &delta
		}
		if fact, ok := facts[identity.Identity]; ok {
			running := fact.RunningServices
			declared := fact.DeclaredServices
			row.RunningServices = &running
			row.DeclaredServices = &declared
			row.Status = fact.Status
			row.Branch = fact.Branch
			row.Ports = append([]int(nil), fact.Ports...)
		}
		if row.Branch == "" {
			if b := gitBranchesByRoot[canonicalPath(identity.Root)]; b != "" {
				row.Branch = b
			} else if exists {
				row.Branch = offlineWorktreeBranch(identity.Root)
			}
		}
		if exists && len(dockerContainers) > 0 {
			ext := worktreeOwnedExternalContainers(identity.Root, dockerContainers)
			if len(ext) > 0 {
				row.ExternalContainers = ext
				portSet := make(map[int]struct{}, len(row.Ports))
				for _, p := range row.Ports {
					portSet[p] = struct{}{}
				}
				runningExt, nonRunningExt := 0, 0
				for _, c := range ext {
					if isContainerRunning(c.State) {
						runningExt++
						for _, p := range c.Ports {
							portSet[p] = struct{}{}
						}
					} else {
						nonRunningExt++
					}
				}
				if len(portSet) > len(row.Ports) {
					merged := make([]int, 0, len(portSet))
					for p := range portSet {
						merged = append(merged, p)
					}
					sort.Ints(merged)
					row.Ports = merged
				}
				if row.Status == "" {
					switch {
					case nonRunningExt > 0:
						row.Status = "degraded"
					case runningExt > 0:
						row.Status = "running"
					}
				}
			}
		}
		if exists || (row.RunningServices != nil && *row.RunningServices > 0) {
			row.Health, row.OpenAlerts = worktreeNotesSummary(identity.Root)
		}
		if !identity.LastSeen.IsZero() {
			row.LastSeen = identity.LastSeen.UTC().Format(time.RFC3339)
		}
		rows = append(rows, row)
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].Group != rows[j].Group {
			return rows[i].Group < rows[j].Group
		}
		return rows[i].Identity < rows[j].Identity
	})
	return worktreesDocument{
		Worktrees: rows, StateInventoryError: inventoryError,
		runtimeReachable: reachable, runtimeNote: runtimeNote,
	}, nil
}

func worktreeOwnedExternalContainers(root string, listed []docker.ObservedContainer) []mcp.ExternalContainer {
	cleanRoot := canonicalPath(root)
	var out []mcp.ExternalContainer
	for _, c := range listed {
		wd := strings.TrimSpace(c.ComposeWorkingDir)
		if wd == "" || !groups.Under(canonicalPath(wd), cleanRoot) {
			continue
		}
		ports := append([]int(nil), c.Ports...)
		sort.Ints(ports)
		st := strings.TrimSpace(c.State)
		if st == "" {
			st = "running"
		}
		out = append(out, mcp.ExternalContainer{
			Name:           c.Name,
			Image:          c.Image,
			State:          st,
			Status:         strings.TrimSpace(c.Status),
			Ports:          ports,
			ComposeService: c.ComposeService,
			ComposeProject: c.ComposeProject,
			Scope:          "worktree",
			WorkingDir:     wd,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if isContainerRunning(out[i].State) != isContainerRunning(out[j].State) {
			return !isContainerRunning(out[i].State)
		}
		return out[i].Name < out[j].Name
	})
	return out
}

type logsExecOpts struct {
	WorktreeDir      string
	Service          string
	Run              string
	FirstError       bool
	Lines            int
	MaxBytes         int
	NoRuntimeService bool
}

func execLogs(ctx context.Context, opts logsExecOpts) (logsDocument, error) {
	dir := strings.TrimSpace(opts.WorktreeDir)
	service := strings.TrimSpace(opts.Service)
	if dir == "" || service == "" {
		return logsDocument{}, usageError{fmt.Errorf("worktree directory and service are required")}
	}
	run := strings.TrimSpace(opts.Run)
	if run == "" {
		run = "current"
	}
	if _, err := strconv.Atoi(service); err == nil {
		return logsDocument{}, usageError{fmt.Errorf("--run selects a service run, not a port; name the service instead")}
	}

	c := runtimeServiceClientWith(ctx, opts.NoRuntimeService)
	if c != nil {
		defer c.Close()
		rec, records, err := resolveRunForLogsIn(ctx, c, dir, service, run)
		if err != nil {
			if code, _, _ := describe(err); code == "not_found" {
				if extDoc, ok, extErr := readExternalContainerLogs(ctx, dir, service, opts); ok {
					return extDoc, extErr
				}
			}
			return logsDocument{}, err
		}
		if handled, err := preSpawnFailureApplies(rec, records); handled {
			return logsDocument{}, err
		}
		lines := opts.Lines
		if !opts.FirstError && lines <= 0 {
			lines = 50
		}
		return readRunLogDocument(rec, records, opts.FirstError, lines, true, opts.MaxBytes)
	}

	group, _ := projectAt(dir)
	if group == "" {
		if extDoc, ok, extErr := readExternalContainerLogs(ctx, dir, service, opts); ok {
			return extDoc, extErr
		}
		return logsDocument{}, failHint("not_found",
			fmt.Sprintf("no project contains service %q", service),
			"run this command inside a worktree with an oberth.yaml")
	}
	records, historyErr := offlineRunRecordsWith(ctx, group, opts.NoRuntimeService)
	rec, err := selectRunForLogs(records, group, service, run)
	if err == nil {
		if handled, err := preSpawnFailureApplies(rec, records); handled {
			return logsDocument{}, err
		}
		lines := opts.Lines
		if !opts.FirstError && lines <= 0 {
			lines = 50
		}
		return readRunLogDocument(rec, records, opts.FirstError, lines, true, opts.MaxBytes)
	}
	_, logPath, resolveErr := resolveLogTargetIn(ctx, nil, dir, service, "", opts.NoRuntimeService)
	if resolveErr != nil {
		if code, _, _ := describe(resolveErr); code == "not_found" {
			if extDoc, ok, extErr := readExternalContainerLogs(ctx, dir, service, opts); ok {
				return extDoc, extErr
			}
		}
		return logsDocument{}, resolveErr
	}
	if logPath == "" {
		return logsDocument{}, failHint("runtime_service_unavailable",
			"logs --run needs the runtime service for a listener",
			"start one with `oberth runtime service run --detach`")
	}
	if historyErr != nil {
		return logsDocument{}, failHint("runtime_service_unavailable",
			"the run history could not be read: "+historyErr.Error(),
			"start the runtime service with `oberth runtime service run --detach`")
	}
	return logsDocument{}, err
}

type upExecOpts struct {
	Blueprint        bool
	WorktreeDir      string
	Project          string
	Only             []string
	NoDeps           bool
	Replace          bool
	AllowOutsideHome bool
	Wait             bool
	WaitTimeout      time.Duration
	WaitTimeoutSet   bool
	RequestProgress  bool
	BeforeWait       func()
	OnProgress       func(rpc.GroupsStartChunk)
	OnOutcome        func(rpc.GroupsStartChunk)
}

type upExecResult struct {
	Document   upDocument
	CleanupErr error
}

func execUp(ctx context.Context, opts upExecOpts) (upExecResult, error) {
	mode, err := upWaitModeFromFlags(opts.WaitTimeoutSet, opts.Wait, opts.WaitTimeout)
	if err != nil {
		return upExecResult{}, err
	}
	var params rpc.GroupsStartParams
	var cfg *groups.Config
	if opts.Blueprint {
		if opts.Project != "" {
			return upExecResult{}, usageError{fmt.Errorf("--blueprint uses the current checkout and cannot take a project name")}
		}
		params = rpc.GroupsStartParams{Only: opts.Only, AllowOutsideHome: opts.AllowOutsideHome, Env: callerEnv()}
	} else {
		params, cfg, err = projectStartParamsIn(opts.WorktreeDir, opts.Project, opts.Only, opts.AllowOutsideHome)
		if err != nil {
			return upExecResult{}, err
		}
	}
	params.IncludeDependencies = !opts.NoDeps && namesServices(opts.Only)
	params.Replace = opts.Replace

	c, err := connectForWrite(ctx)
	if err != nil {
		return upExecResult{}, err
	}
	defer c.Close()

	if opts.Blueprint {
		cfg, err = blueprintStart(ctx, c, opts.WorktreeDir, &params)
		if err != nil {
			return upExecResult{}, err
		}
	}
	if err := requireStartSupport(ctx, c, params, cfg); err != nil {
		return upExecResult{}, err
	}
	if opts.RequestProgress && hasCapability(c.Hello(), rpc.CapabilityStartPhases) {
		params.Progress = true
	}

	var initial rpc.GroupsStartResult
	stream, err := c.Stream(ctx, "groups.start", params, &initial)
	if err != nil {
		return upExecResult{}, cliError(err)
	}
	defer stream.Close()

	if opts.Blueprint {
		params.ConfigPath = &cfg.Path
	}
	var onOutcome func(rpc.GroupsStartChunk)
	if opts.OnOutcome != nil && !mode.wait {
		onOutcome = opts.OnOutcome
	}
	chunks, summary, err := collectStartChunksWith(stream, mode.wait, opts.OnProgress, onOutcome)
	if err != nil {
		return upExecResult{}, err
	}

	var cleanupErr error
	if mode.wait {
		if opts.BeforeWait != nil {
			opts.BeforeWait()
		}
		timedOut, waitErr := waitForStartReady(ctx, params, cfg, chunks, &summary, mode.timeout, mode.timeoutSet)
		if waitErr != nil {
			return upExecResult{}, waitErr
		}
		if len(timedOut) > 0 {
			cleanupErr = stopTimedOutServices(ctx, c, params, timedOut)
		}
	}

	command := "up"
	if opts.Blueprint {
		command += " --blueprint"
	}
	doc := upDocument{
		Services:       chunks,
		Next:           readinessNextCommand(chunks, mode.wait, command),
		GroupsStartEnd: summary,
	}
	return upExecResult{Document: doc, CleanupErr: cleanupErr}, nil
}

type restartExecOpts struct {
	WorktreeDir      string
	Project          string
	Only             []string
	All              bool
	Force            bool
	AllowOutsideHome bool
	Wait             bool
	WaitTimeout      time.Duration
	WaitTimeoutSet   bool
	RequestProgress  bool
	CaptureSnapshot  bool
	BeforeWait       func()
	OnProgress       func(rpc.GroupsStartChunk)
	OnWarnings       func([]restartout.Warning)
	OnResult         func(restartout.Document, bool, []ports.ListeningPort) error
}

type restartExecResult struct {
	Document restartout.Document
	Complete bool
	Snapshot []ports.ListeningPort
}

func execRestart(ctx context.Context, opts restartExecOpts) (restartExecResult, error) {
	waitMode, err := upWaitModeFromFlags(opts.WaitTimeoutSet, opts.Wait, opts.WaitTimeout)
	if err != nil {
		return restartExecResult{}, err
	}
	if opts.All && len(opts.Only) > 0 {
		return restartExecResult{}, usageError{fmt.Errorf("--all and --only cannot be combined")}
	}
	startParams, cfg, err := projectStartParamsIn(opts.WorktreeDir, opts.Project, opts.Only, opts.AllowOutsideHome)
	if err != nil {
		return restartExecResult{}, restartWithoutManifestIn(ctx, opts.WorktreeDir, startParams, err)
	}
	if len(opts.Only) == 0 && !opts.All && cfg != nil && len(cfg.Services) > 1 {
		names := manifestServiceNames(cfg)
		return restartExecResult{}, failHint("invalid_params",
			fmt.Sprintf("this manifest declares %d services; pass --only <name,...> to restart specific services, or --all to restart every declared service", len(cfg.Services)),
			fmt.Sprintf("declared services: %s — e.g. `oberth restart --only %s` or `oberth restart --all`",
				strings.Join(names, ", "), cfg.Services[0].Name))
	}

	c, err := connectForWrite(ctx)
	if err != nil {
		return restartExecResult{}, err
	}
	defer c.Close()
	if err := requireConfigSupport(c, cfg); err != nil {
		return restartExecResult{}, err
	}
	if err := requireNamedProjectSupport(ctx, c, startParams); err != nil {
		return restartExecResult{}, err
	}

	var snapshot []ports.ListeningPort
	if opts.CaptureSnapshot {
		snapshot, err = runtimeServiceList(ctx, c)
		if err != nil {
			return restartExecResult{}, cliError(err)
		}
	}

	warnings := restartCodeWarningsIn(ctx, c, opts.WorktreeDir, startParams, opts.Only)
	if opts.OnWarnings != nil {
		opts.OnWarnings(warnings)
	}

	stop := rpc.GroupsKillParams{
		Force:   opts.Force,
		Release: true,
		Only:    opts.Only,
	}
	if startParams.Name != nil {
		stop.Name = *startParams.Name
	} else if startParams.ConfigPath != nil {
		stop.ConfigPath = startParams.ConfigPath
	}

	if opts.RequestProgress && hasCapability(c.Hello(), rpc.CapabilityStartPhases) {
		startParams.Progress = true
	}

	var out restartExecResult
	out.Snapshot = snapshot
	emit := func(doc restartout.Document, complete bool) error {
		doc.Warnings = warnings
		if complete {
			doc.Next = restartReadinessNext(doc.Services, waitMode.wait)
		}
		out.Document = doc
		out.Complete = complete
		if opts.OnResult != nil {
			return opts.OnResult(doc, complete, snapshot)
		}
		return nil
	}
	err = restartout.Execute(ctx,
		func(ctx context.Context) (rpc.KillEnvelope, error) {
			var stopped rpc.KillEnvelope
			if err := c.Call(ctx, "groups.kill", stop, &stopped); err != nil {
				return stopped, restartRefusalIn(ctx, c, opts.WorktreeDir, startParams, err)
			}
			return stopped, nil
		},
		func(ctx context.Context) (restartout.Start, error) {
			var result restartout.Start
			stream, err := c.Stream(ctx, "groups.start", startParams, &result.Initial)
			if err != nil {
				return result, cliError(err)
			}
			defer stream.Close()
			return finishRestartStartIn(ctx, c, stream, startParams, cfg, waitMode, opts.RequestProgress, opts.BeforeWait, opts.OnProgress)
		},
		emit)
	if err != nil {
		return out, err
	}
	return out, nil
}

type restartRunExecOpts struct {
	WorktreeDir      string
	Project          string
	Run              string
	Force            bool
	AllowOutsideHome bool
	CaptureSnapshot  bool
}

type restartRunExecResult struct {
	Document runRestartDocument
	Snapshot []ports.ListeningPort
	Service  string
	Group    string
}

func execRestartRun(ctx context.Context, opts restartRunExecOpts) (restartRunExecResult, error) {
	group := strings.TrimSpace(opts.Project)
	if group == "" {
		group, _ = projectAt(opts.WorktreeDir)
	}
	if group == "" {
		return restartRunExecResult{}, failHint("not_found",
			"no project contains this run",
			"name the project: `oberth restart --run <id> <project>`")
	}

	c, err := connectForWrite(ctx)
	if err != nil {
		return restartRunExecResult{}, err
	}
	defer c.Close()
	if !hasCapability(c.Hello(), rpc.CapabilityKillRuns) {
		return restartRunExecResult{}, failHint("runtime_service_unavailable",
			"this runtime service does not know exact-run stops",
			"restart the runtime service with `oberth runtime service restart`, then retry")
	}

	records, err := worktreeRuns(ctx, c, "")
	if err != nil {
		return restartRunExecResult{}, err
	}
	rec, err := selectReplayRun(records, group, opts.Run)
	if err != nil {
		return restartRunExecResult{}, err
	}
	if len(rec.Argv) == 0 {
		return restartRunExecResult{}, failHint("not_found",
			fmt.Sprintf("run %s predates recorded argv and cannot be restarted faithfully", rec.ID),
			"run the recorded start line instead: "+adHocStartCommand(rec))
	}
	if rec.Cwd == "" {
		return restartRunExecResult{}, failHint("not_found",
			fmt.Sprintf("run %s has no recorded working directory", rec.ID),
			"run the recorded start line instead: "+adHocStartCommand(rec))
	}
	if !opts.AllowOutsideHome {
		if home, err := os.UserHomeDir(); err == nil && !groups.Under(rec.Cwd, home) {
			return restartRunExecResult{}, failHint("outside_home",
				fmt.Sprintf("%s is outside %s", rec.Cwd, home),
				"pass --allow-outside-home to restart runs outside your home directory")
		}
	}

	var snapshot []ports.ListeningPort
	if opts.CaptureSnapshot {
		snapshot, err = runtimeServiceList(ctx, c)
		if err != nil {
			return restartRunExecResult{}, cliError(err)
		}
	}

	var stopped *rpc.KillEnvelope
	if rec.Status != "exited" {
		var envelope rpc.KillEnvelope
		stop := rpc.GroupsKillParams{
			Name:  group,
			Runs:  []string{rec.ID},
			Force: opts.Force,
		}
		if err := c.Call(ctx, "groups.kill", stop, &envelope); err != nil {
			return restartRunExecResult{}, cliError(err)
		}
		stopped = &envelope
		if !envelope.OK {
			return restartRunExecResult{
				Document: runRestartDocument{RestartedOf: rec.ID, Stopped: stopped},
				Snapshot: snapshot,
			}, errSilent
		}
	}

	spawnGroup := rec.Group
	if spawnGroup == "" {
		spawnGroup = group
	}
	params := rpc.RunsSpawnParams{
		Argv:             append([]string(nil), rec.Argv...),
		Cwd:              rec.Cwd,
		Env:              callerEnv(),
		AllowOutsideHome: opts.AllowOutsideHome,
	}
	if spawnGroup != "" {
		params.Group = &spawnGroup
	}
	if rec.Name != "" {
		name := rec.Name
		params.Name = &name
	}
	if rec.PortHint != nil {
		params.PortHint = rec.PortHint
	}
	var started rpc.RunsSpawnResult
	if err := c.Call(ctx, "runs.spawn", params, &started); err != nil {
		return restartRunExecResult{
			Document: runRestartDocument{
				RestartedOf: rec.ID, Stopped: stopped, Error: err.Error(),
			},
			Snapshot: snapshot,
		}, cliError(err)
	}
	return restartRunExecResult{
		Document: runRestartDocument{
			RestartedOf: rec.ID,
			Stopped:     stopped,
			RunID:       started.RunID,
			PID:         started.PID,
			LogPath:     started.LogPath,
		},
		Snapshot: snapshot,
		Service:  rec.Name,
		Group:    spawnGroup,
	}, nil
}

type downExecOpts struct {
	WorktreeDir     string
	Identity        string
	Project         string
	ManifestDir     string
	Force           bool
	DestroyState    bool
	CaptureSnapshot bool
}

type downExecResult struct {
	Envelope            rpc.KillEnvelope
	Snapshot            []ports.ListeningPort
	StateDestroyedBytes int64
}

func execDown(ctx context.Context, opts downExecOpts) (downExecResult, error) {
	params, local, err := downParamsFromExec(opts)
	if err != nil {
		return downExecResult{}, err
	}

	c, err := connectForWrite(ctx)
	if err != nil {
		return downExecResult{}, err
	}
	defer c.Close()

	if err := requireStopConfigSupport(c, local); err != nil {
		return downExecResult{}, err
	}

	var rows []ports.ListeningPort
	if opts.CaptureSnapshot {
		rows, err = runtimeServiceList(ctx, c)
		if err != nil {
			return downExecResult{}, cliError(err)
		}
	}

	var envelope rpc.KillEnvelope
	if err := c.Call(ctx, "groups.kill", params, &envelope); err != nil {
		return downExecResult{}, cliError(err)
	}

	// Coordinate worktree state branch lifecycle on down for BOTH CLI
	// `oberth down` and MCP `oberth_down`: destroy when DestroyState is true,
	// otherwise suspend any dedicated child engines while keeping CoW data.
	var stateDestroyedBytes int64
	if stateTarget, stateCfg := resolveDownStateTarget(ctx, opts, local); stateTarget != "" {
		mgr := statebranch.DefaultManager()
		if opts.DestroyState {
			stateDestroyedBytes, err = mgr.DestroyUnit(ctx, stateTarget, stateCfg)
			if err != nil {
				return downExecResult{}, fmt.Errorf("down: destroy state: %w", err)
			}
		} else {
			if _, err := mgr.SuspendUnit(ctx, stateTarget, stateCfg); err != nil {
				return downExecResult{}, fmt.Errorf("down: suspend state: %w", err)
			}
		}
	}

	return downExecResult{
		Envelope:            envelope,
		Snapshot:            rows,
		StateDestroyedBytes: stateDestroyedBytes,
	}, nil
}

// resolveDownStateTarget maps any down selector (--identity, --worktree,
// manifest dir, or uniquely matching project name) to its statebranch unit
// selector and optional manifest config without widening worktree boundaries.
func resolveDownStateTarget(ctx context.Context, opts downExecOpts, local *groups.Config) (string, *groups.Config) {
	if id := strings.TrimSpace(opts.Identity); id != "" {
		var cfg *groups.Config
		if identities, err := storedWorktreesWith(ctx, false); err == nil {
			for _, rec := range identities {
				if rec.Identity == id && rec.Root != "" {
					if loaded, loadErr := nearestConfig(rec.Root); loadErr == nil {
						cfg = loaded
					}
					break
				}
			}
		}
		return id, cfg
	}
	if wt := strings.TrimSpace(opts.WorktreeDir); wt != "" {
		var cfg *groups.Config
		if loaded, err := nearestConfig(wt); err == nil {
			cfg = loaded
		}
		return wt, cfg
	}
	if local != nil && strings.TrimSpace(local.Dir) != "" {
		return local.Dir, local
	}
	if dir := strings.TrimSpace(opts.ManifestDir); dir != "" {
		return dir, local
	}
	if project := strings.TrimSpace(opts.Project); project != "" {
		if identities, err := storedWorktreesWith(ctx, false); err == nil {
			var matchedID, matchedRoot string
			matchedCount := 0
			for _, rec := range identities {
				if rec.Group == project {
					matchedID = rec.Identity
					matchedRoot = rec.Root
					matchedCount++
				}
			}
			// Fail closed when multiple checkouts share one project name.
			if matchedCount == 1 {
				var cfg *groups.Config
				if matchedRoot != "" {
					if loaded, loadErr := nearestConfig(matchedRoot); loadErr == nil {
						cfg = loaded
					}
				}
				return matchedID, cfg
			}
		}
	}
	return "", nil
}

func downParamsFromExec(opts downExecOpts) (rpc.GroupsKillParams, *groups.Config, error) {
	params := rpc.GroupsKillParams{Force: opts.Force, Release: true}
	worktree := strings.TrimSpace(opts.WorktreeDir)
	identity := strings.TrimSpace(opts.Identity)
	project := strings.TrimSpace(opts.Project)
	var args []string
	if project != "" {
		args = []string{project}
	}
	if err := exclusiveDownSelector(worktree, identity, args); err != nil {
		return params, nil, err
	}
	switch {
	case worktree != "":
		abs, err := filepath.Abs(worktree)
		if err != nil {
			return params, nil, usageError{fmt.Errorf("resolving --worktree %q: %w", worktree, err)}
		}
		params.WorktreePath = &abs
	case identity != "":
		params.Identity = &identity
	case project != "":
		params.Name = project
	default:
		dir := strings.TrimSpace(opts.ManifestDir)
		if dir == "" {
			return params, nil, usageError{fmt.Errorf("manifest directory is required when no stop selector is given")}
		}
		cfg, err := nearestConfig(dir)
		if err != nil {
			return params, nil, err
		}
		path := cfg.Path
		params.ConfigPath = &path
		return params, cfg, nil
	}
	return params, nil, nil
}

func restartGroupIn(dir string, params rpc.GroupsStartParams) string {
	if params.Name != nil {
		return *params.Name
	}
	group, _ := projectAt(dir)
	return group
}

func restartCodeWarningsIn(ctx context.Context, c *client.Client, dir string, params rpc.GroupsStartParams, only []string) []restartout.Warning {
	group := restartGroupIn(dir, params)
	if group == "" {
		return nil
	}
	var result rpc.GroupsCodeResult
	if err := c.Call(ctx, "groups.code", rpc.GroupsCodeParams{Name: group}, &result); err != nil {
		return nil
	}
	return restartWarnings(result.Services, only)
}

func restartRefusalIn(ctx context.Context, c *client.Client, dir string, params rpc.GroupsStartParams, err error) error {
	converted := cliError(err)
	coded, ok := converted.(*cliErr)
	if !ok || coded.Code != "not_found" || len(params.Only) == 0 {
		return converted
	}
	records, recordsErr := worktreeRuns(ctx, c, "")
	if recordsErr != nil {
		return converted
	}
	return adHocRestartRefusalIn(coded, records, params, restartGroupIn(dir, params))
}

func restartWithoutManifestIn(ctx context.Context, dir string, params rpc.GroupsStartParams, err error) error {
	var coded *cliErr
	if !errors.As(err, &coded) || coded.Code != "not_found" {
		return err
	}
	records, _ := worktreeRuns(ctx, nil, "")
	return adHocRestartRefusalIn(coded, records, params, restartGroupIn(dir, params))
}

func adHocRestartRefusalIn(coded *cliErr, records []rpc.RunRecord, params rpc.GroupsStartParams, group string) error {
	hint := adHocRestartHint(records, params.Only, group)
	if hint == "" {
		return coded
	}
	return &cliErr{Code: coded.Code, Msg: coded.Msg, Hint: hint}
}

func finishRestartStartIn(ctx context.Context, c killCaller, stream startChunkStream,
	params rpc.GroupsStartParams, cfg *groups.Config, waitMode upWaitMode, requestProgress bool,
	beforeWait func(), onProgress func(rpc.GroupsStartChunk)) (restartout.Start, error) {
	var progress func(rpc.GroupsStartChunk)
	if requestProgress && onProgress != nil {
		progress = onProgress
	}
	chunks, end, err := collectStartChunksWith(stream, waitMode.wait, progress, nil)
	if err != nil {
		return restartout.Start{}, err
	}
	var cleanupErr error
	if waitMode.wait {
		if beforeWait != nil {
			beforeWait()
		}
		timedOut, waitErr := waitForStartReady(ctx, params, cfg, chunks, &end, waitMode.timeout, waitMode.timeoutSet)
		if waitErr != nil {
			return restartout.Start{Chunks: chunks, End: end}, waitErr
		}
		if len(timedOut) > 0 && c != nil {
			cleanupErr = stopTimedOutServices(ctx, c, params, timedOut)
		}
	}
	return restartout.Start{Chunks: chunks, End: end}, cleanupErr
}
