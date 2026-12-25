package cmd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"github.com/sheathedsharp/option-berth/engine/internal/attn"
	"github.com/sheathedsharp/option-berth/engine/internal/git"
	"github.com/sheathedsharp/option-berth/engine/internal/groups"
	"github.com/sheathedsharp/option-berth/engine/internal/mcp"
	"github.com/sheathedsharp/option-berth/engine/internal/paths"
	"github.com/sheathedsharp/option-berth/engine/internal/runtimecore"
	"github.com/sheathedsharp/option-berth/engine/internal/runtimesvc/client"
	"github.com/sheathedsharp/option-berth/engine/internal/runtimesvc/rpc"
	"github.com/sheathedsharp/option-berth/engine/internal/state"
)

type cmdMCPBackend struct {
	noRuntimeService bool
}

func newCmdMCPBackend(noRuntimeService bool) *cmdMCPBackend {
	return &cmdMCPBackend{noRuntimeService: noRuntimeService}
}

func (b *cmdMCPBackend) Inspect(ctx context.Context, req mcp.InspectRequest) (mcp.InspectSnapshot, error) {
	res, err := execInspect(ctx, inspectExecOpts{
		WorktreeDir:      req.WorktreeRoot,
		Only:             req.Services,
		Mark:             false,
		NoRuntimeService: b.noRuntimeService,
		SkipWorld:        false,
	})
	if err != nil {
		if code, _, _ := describe(err); code == "not_found" && len(req.Services) == 0 && strings.TrimSpace(req.WorktreeRoot) != "" {
			if snap, ok, fallbackErr := b.inspectManifestless(ctx, req.WorktreeRoot); fallbackErr != nil {
				return mcp.InspectSnapshot{}, mcpError(fallbackErr)
			} else if ok {
				return snap, nil
			}
		}
		return mcp.InspectSnapshot{}, mcpError(err)
	}

	root := req.WorktreeRoot
	if res.Status.Worktree.RootDir != nil && strings.TrimSpace(*res.Status.Worktree.RootDir) != "" {
		root = *res.Status.Worktree.RootDir
	} else if res.World.Worktree.Root != "" {
		root = res.World.Worktree.Root
	}
	if len(req.Services) > 0 && root != "" {
		recordWorktreeFocus(root, req.Services)
	}

	declared := make(map[string]struct{}, len(res.World.Services))
	claimedPorts := make(map[int]struct{}, len(res.World.Services))
	for _, svc := range res.World.Services {
		declared[svc.Name] = struct{}{}
		if svc.PortActual != nil && *svc.PortActual > 0 {
			claimedPorts[*svc.PortActual] = struct{}{}
		}
	}

	var adHoc []mcp.AdHocRun
	adHocPorts := make(map[int]struct{})
	for _, run := range res.Status.Runs {
		if _, ok := declared[run.Name]; ok && run.Name != "" {
			continue
		}
		adHoc = append(adHoc, mcp.AdHocRun{
			Name:      run.Name,
			RunID:     run.ID,
			Group:     run.Group,
			PID:       run.PID,
			Cmd:       run.Cmd,
			Ports:     append([]int(nil), run.Ports...),
			StartedAt: run.StartedAt,
		})
		for _, p := range run.Ports {
			adHocPorts[p] = struct{}{}
		}
	}

	var unowned []mcp.UnownedPort
	for _, p := range res.Status.Ports {
		if _, ok := claimedPorts[p.Port]; ok {
			continue
		}
		if _, ok := adHocPorts[p.Port]; ok {
			continue
		}
		cmdText := strings.TrimSpace(p.Command)
		if cmdText == "" {
			cmdText = strings.TrimSpace(p.DisplayName)
		}
		unowned = append(unowned, mcp.UnownedPort{
			Port:    p.Port,
			PID:     p.PID,
			Command: cmdText,
		})
	}

	extContainers, hazards := observeWorktreeComposeFacts(ctx, root, claimedPorts)

	snap := mcp.InspectSnapshot{
		World:              res.World,
		Observation:        res.Status.Observation,
		AdHocRuns:          adHoc,
		UnownedPorts:       unowned,
		ExternalContainers: extContainers,
		ComposeHazards:     hazards,
		ManifestMissing:    res.Status.manifestMissing,
		WorktreeRoot:       root,
		Identity:           res.Status.Worktree.Identity,
		Branch:             res.Status.Worktree.Branch,
		Group:              res.Status.Worktree.Name,
	}
	if snap.ManifestMissing && root != "" {
		snap.DeclaredCandidates = detectedCandidates(root)
	}
	snap.Guidance = composeObservationGuidance(snap.ManifestMissing, snap.DeclaredCandidates, extContainers, hazards)
	return snap, nil
}

func (b *cmdMCPBackend) inspectManifestless(ctx context.Context, dir string) (mcp.InspectSnapshot, bool, error) {
	info, err := os.Stat(dir)
	if err != nil || !info.IsDir() {
		return mcp.InspectSnapshot{}, false, nil
	}
	name, root, err := statusProject(dir)
	if err != nil {
		abs, absErr := filepath.Abs(dir)
		if absErr != nil {
			return mcp.InspectSnapshot{}, false, nil
		}
		if resolved, evalErr := filepath.EvalSymlinks(abs); evalErr == nil {
			abs = resolved
		}
		root = abs
		name = filepath.Base(root)
	}
	if manifestAt(root) != "" {
		return mcp.InspectSnapshot{}, false, nil
	}

	pp, _, obs, err := groupRowsObservedWith(ctx, b.noRuntimeService)
	if err != nil {
		return mcp.InspectSnapshot{}, false, err
	}
	resolvedRoot := root
	if r, evalErr := filepath.EvalSymlinks(root); evalErr == nil {
		resolvedRoot = r
	}
	allPorts := state.FromListeningAll(pp)
	var wtPorts []state.Port
	for _, p := range allPorts {
		if portBelongsToWorktree(p, name, root, resolvedRoot) {
			wtPorts = append(wtPorts, p)
		}
	}
	sort.Slice(wtPorts, func(i, j int) bool { return wtPorts[i].Port < wtPorts[j].Port })

	var unowned []mcp.UnownedPort
	for _, p := range wtPorts {
		cmdText := strings.TrimSpace(p.Command)
		if cmdText == "" {
			cmdText = strings.TrimSpace(p.DisplayName)
		}
		unowned = append(unowned, mcp.UnownedPort{
			Port:    p.Port,
			PID:     p.PID,
			Command: cmdText,
		})
	}

	branch := ""
	if t, gitErr := git.ReadTree(ctx, root); gitErr == nil {
		branch = t.Branch
	}
	rootCopy := root
	identity := groups.WorktreeTokenFor(root)
	group := state.Group{
		Name:     name,
		Identity: identity,
		RootDir:  &rootCopy,
		Branch:   branch,
		Status:   "stopped",
		Members:  []int{},
		Services: []state.Service{},
		Machine:  []state.MachineRef{},
	}
	pubObs := publicObservation(obs)
	world := runtimecore.ReduceWorld(runtimecore.WorldInput{
		ObservedAt:  time.Now().UTC().Format(time.RFC3339),
		Group:       group,
		Ports:       wtPorts,
		Observation: pubObs,
	})
	candidates := detectedCandidates(root)
	extContainers, hazards := observeWorktreeComposeFacts(ctx, root, nil)
	guidance := composeObservationGuidance(true, candidates, extContainers, hazards)
	return mcp.InspectSnapshot{
		World:              world,
		Observation:        pubObs,
		UnownedPorts:       unowned,
		ExternalContainers: extContainers,
		ComposeHazards:     hazards,
		DeclaredCandidates: candidates,
		Guidance:           guidance,
		ManifestMissing:    true,
		WorktreeRoot:       root,
		Identity:           identity,
		Branch:             branch,
		Group:              name,
	}, true, nil
}

func portBelongsToWorktree(p state.Port, groupName, root, resolvedRoot string) bool {
	if p.Group != nil && strings.TrimSpace(*p.Group) == groupName {
		return true
	}
	if p.ProjectRoot != nil {
		pr := strings.TrimSpace(*p.ProjectRoot)
		if pr != "" && (groups.Under(pr, root) || (resolvedRoot != root && groups.Under(pr, resolvedRoot))) {
			return true
		}
	}
	cwd := strings.TrimSpace(p.Cwd)
	if cwd == "" {
		return false
	}
	if groups.Under(cwd, root) || (resolvedRoot != root && groups.Under(cwd, resolvedRoot)) {
		return true
	}
	if resolvedCwd, err := filepath.EvalSymlinks(cwd); err == nil {
		if groups.Under(resolvedCwd, root) || (resolvedRoot != root && groups.Under(resolvedCwd, resolvedRoot)) {
			return true
		}
	}
	return false
}

func detectedCandidates(root string) []mcp.DeclaredCandidate {
	detected := groups.Detect(root)
	if len(detected) == 0 {
		return nil
	}
	candidates := make([]mcp.DeclaredCandidate, 0, len(detected))
	for _, d := range detected {
		candidates = append(candidates, mcp.DeclaredCandidate{
			Name:   d.Name,
			Cmd:    d.Cmd,
			Port:   d.Port,
			Source: d.Source,
		})
	}
	return candidates
}

func (b *cmdMCPBackend) Worktrees(ctx context.Context, req mcp.WorktreesRequest) (mcp.WorktreesSnapshot, error) {
	doc, err := execWorktrees(ctx, worktreesExecOpts{
		Gone:             req.Gone,
		NoRuntimeService: b.noRuntimeService,
	})
	if err != nil {
		return mcp.WorktreesSnapshot{}, mcpError(err)
	}
	rows := make([]mcp.WorktreeEntry, 0, len(doc.Worktrees))
	for _, w := range doc.Worktrees {
		rows = append(rows, mcp.WorktreeEntry{
			Root:             w.Root,
			Identity:         w.Identity,
			Group:            w.Group,
			Branch:           w.Branch,
			Exists:           w.Exists,
			LastSeen:         w.LastSeen,
			Status:           w.Status,
			RunningServices:  w.RunningServices,
			DeclaredServices: w.DeclaredServices,
			Ports:            w.Ports,
			Health:           w.Health,
			OpenAlerts:       w.OpenAlerts,
		})
	}
	return mcp.WorktreesSnapshot{Worktrees: rows}, nil
}

func (b *cmdMCPBackend) Logs(ctx context.Context, req mcp.LogsRequest) (mcp.LogsSnapshot, error) {
	doc, err := execLogs(ctx, logsExecOpts{
		WorktreeDir:      req.WorktreeRoot,
		Service:          req.Service,
		Run:              req.Run,
		FirstError:       req.Mode == "first_error",
		Lines:            req.Lines,
		MaxBytes:         req.MaxBytes,
		NoRuntimeService: b.noRuntimeService,
	})
	if err != nil {
		return mcp.LogsSnapshot{}, mcpError(err)
	}
	var firstErr *mcp.LogMatch
	if doc.FirstError != nil {
		firstErr = &mcp.LogMatch{Line: doc.FirstError.Line, Text: doc.FirstError.Text}
	}
	lines := doc.Lines
	if lines == nil {
		lines = []string{}
	}
	service := doc.Service
	if service == "" {
		service = req.Service
	}
	if service != "" && req.WorktreeRoot != "" {
		recordWorktreeFocus(req.WorktreeRoot, []string{service})
	}
	return mcp.LogsSnapshot{
		Service:         service,
		RunID:           doc.RunID,
		PID:             doc.PID,
		Status:          doc.Status,
		ExitCode:        doc.ExitCode,
		Reason:          doc.Reason,
		Mode:            req.Mode,
		Source:          doc.Source,
		LogOffset:       doc.LogOffset,
		RunStartUnknown: doc.RunStartUnknown,
		FirstError:      firstErr,
		NoFirstError:    doc.NoFirstError,
		Lines:           lines,
		Truncated:       doc.Truncated,
	}, nil
}

func (b *cmdMCPBackend) Up(ctx context.Context, req mcp.UpRequest, onProgress func(mcp.StartProgress)) (mcp.UpSnapshot, error) {
	waitTimeout, waitTimeoutSet, err := parseOptionalDuration(req.WaitTimeout)
	if err != nil {
		return mcp.UpSnapshot{}, mcpError(err)
	}
	res, err := execUp(ctx, upExecOpts{
		WorktreeDir:      req.WorktreeRoot,
		Only:             req.Services,
		NoDeps:           req.NoDeps,
		Replace:          false,
		AllowOutsideHome: req.AllowOutsideHome,
		Wait:             req.Wait,
		WaitTimeout:      waitTimeout,
		WaitTimeoutSet:   waitTimeoutSet,
		RequestProgress:  onProgress != nil,
		OnProgress:       startChunkProgressAdapter(onProgress),
	})
	if err != nil {
		return mcp.UpSnapshot{}, mcpError(err)
	}
	if len(req.Services) > 0 && req.WorktreeRoot != "" {
		recordWorktreeFocus(req.WorktreeRoot, req.Services)
	}
	doc := res.Document
	errs := append([]string(nil), doc.Errors...)
	if res.CleanupErr != nil {
		errs = append(errs, "cleanup: "+res.CleanupErr.Error())
	}
	return mcp.UpSnapshot{
		OK:       len(errs) == 0,
		Worktree: req.WorktreeRoot,
		Services: mapStartChunks(doc.Services),
		Started:  nonNilSlice(doc.Started),
		Skipped:  nonNilSlice(doc.Skipped),
		Errors:   nonNilSlice(errs),
		Included: doc.Included,
		Next:     doc.Next,
	}, nil
}

func (b *cmdMCPBackend) Restart(ctx context.Context, req mcp.RestartRequest, onProgress func(mcp.StartProgress)) (mcp.RestartSnapshot, error) {
	if strings.TrimSpace(req.RunID) != "" {
		res, err := execRestartRun(ctx, restartRunExecOpts{
			WorktreeDir:      req.WorktreeRoot,
			Run:              req.RunID,
			Force:            req.Force,
			AllowOutsideHome: req.AllowOutsideHome,
		})
		doc := res.Document
		if err != nil {
			if errors.Is(err, errSilent) || doc.Stopped != nil {
				errMsg := doc.Error
				if errMsg == "" && !errors.Is(err, errSilent) {
					_, errMsg, _ = describe(err)
				}
				if errMsg == "" {
					errMsg = "failed to stop run before restart"
				}
				return mcp.RestartSnapshot{
					OK:          false,
					Worktree:    req.WorktreeRoot,
					Mode:        "run",
					Stopped:     doc.Stopped,
					RestartedOf: doc.RestartedOf,
					Error:       errMsg,
				}, nil
			}
			return mcp.RestartSnapshot{}, mcpError(err)
		}
		return mcp.RestartSnapshot{
			OK:          true,
			Worktree:    req.WorktreeRoot,
			Mode:        "run",
			Stopped:     doc.Stopped,
			RestartedOf: doc.RestartedOf,
			RunID:       doc.RunID,
			PID:         doc.PID,
			LogPath:     doc.LogPath,
		}, nil
	}

	waitTimeout, waitTimeoutSet, err := parseOptionalDuration(req.WaitTimeout)
	if err != nil {
		return mcp.RestartSnapshot{}, mcpError(err)
	}
	if len(req.Services) > 0 && req.WorktreeRoot != "" {
		recordWorktreeFocus(req.WorktreeRoot, req.Services)
	}
	res, err := execRestart(ctx, restartExecOpts{
		WorktreeDir:      req.WorktreeRoot,
		Only:             req.Services,
		All:              req.All,
		Force:            req.Force,
		AllowOutsideHome: req.AllowOutsideHome,
		Wait:             req.Wait,
		WaitTimeout:      waitTimeout,
		WaitTimeoutSet:   waitTimeoutSet,
		RequestProgress:  onProgress != nil,
		OnProgress:       startChunkProgressAdapter(onProgress),
	})
	if err != nil {
		if hasKnownStop(res.Document.Stopped) {
			stopped := res.Document.Stopped
			_, errMsg, _ := describe(err)
			return mcp.RestartSnapshot{
				OK:       false,
				Worktree: req.WorktreeRoot,
				Mode:     "manifest",
				Stopped:  &stopped,
				Services: mapStartChunks(res.Document.Services),
				Started:  nonNilSlice(res.Document.Started),
				Skipped:  nonNilSlice(res.Document.Skipped),
				Errors:   nonNilSlice(res.Document.Errors),
				Warnings: res.Document.Warnings,
				Next:     res.Document.Next,
				Error:    errMsg,
			}, nil
		}
		return mcp.RestartSnapshot{}, mcpError(err)
	}
	doc := res.Document
	stopped := doc.Stopped
	return mcp.RestartSnapshot{
		OK:       stopped.OK && len(doc.Errors) == 0 && res.Complete,
		Worktree: req.WorktreeRoot,
		Mode:     "manifest",
		Stopped:  &stopped,
		Services: mapStartChunks(doc.Services),
		Started:  nonNilSlice(doc.Started),
		Skipped:  nonNilSlice(doc.Skipped),
		Errors:   nonNilSlice(doc.Errors),
		Warnings: doc.Warnings,
		Next:     doc.Next,
	}, nil
}

func (b *cmdMCPBackend) Down(ctx context.Context, req mcp.DownRequest) (mcp.DownSnapshot, error) {
	res, err := execDown(ctx, downExecOpts{
		WorktreeDir: req.WorktreeRoot,
		Identity:    req.Identity,
		Force:       req.Force,
	})
	if err != nil {
		return mcp.DownSnapshot{}, mcpError(err)
	}
	results := res.Envelope.Results
	if results == nil {
		results = []state.KillResult{}
	}
	return mcp.DownSnapshot{
		OK:       res.Envelope.OK,
		Worktree: req.WorktreeRoot,
		Identity: req.Identity,
		Affected: nonNilSlice(res.Envelope.Affected),
		Released: res.Envelope.Released,
		Results:  results,
	}, nil
}

func (b *cmdMCPBackend) LiveNotes(worktreeRoot string) attn.LiveNotesDocument {
	return attn.ReadLiveNotes(paths.Dir(), worktreeRoot)
}

func (b *cmdMCPBackend) MarkAlertsDelivered(worktreeRoot string, marks []attn.DeliveredNoteMark) {
	markWorktreeNotesDelivered(worktreeRoot, marks)
}

type subscribedGroupMeta struct {
	identity string
	root     string
	name     string
}

func (b *cmdMCPBackend) Subscribe(ctx context.Context, onChange func(mcp.WorktreeChange)) error {
	if b.noRuntimeService {
		<-ctx.Done()
		return ctx.Err()
	}
	var lastSeq uint64
	var runtimeIdentity string
	haveSub := false
	known := map[string]subscribedGroupMeta{}

	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		c := dialOrNilWith(ctx, b.noRuntimeService)
		if c == nil {
			if err := waitMCPSubscribeRetry(ctx, 300*time.Millisecond); err != nil {
				return err
			}
			continue
		}

		identity := fmt.Sprintf("%d/%s", c.Hello().PID, c.Hello().StartedAt)
		sub, err := c.Subscribe(ctx, client.SubscribeOptions{
			Events:   true,
			AfterSeq: lastSeq,
		})
		if err != nil {
			c.Close()
			if err := waitMCPSubscribeRetry(ctx, 300*time.Millisecond); err != nil {
				return err
			}
			continue
		}

		resynced := haveSub && (sub.Snapshot.Seq != lastSeq || identity != runtimeIdentity)
		known = seedSubscribedGroups(sub.Snapshot.Groups)
		if sub.Snapshot.Seq > lastSeq || identity != runtimeIdentity {
			lastSeq = sub.Snapshot.Seq
		}
		runtimeIdentity = identity
		haveSub = true
		if resynced {
			emitAllKnownChanges(known, onChange)
		}

		deltas := sub.Deltas
		events := sub.Events
		for deltas != nil {
			select {
			case delta, ok := <-deltas:
				if !ok {
					deltas = nil
					continue
				}
				if delta.Seq > lastSeq {
					lastSeq = delta.Seq
				}
				emitDeltaChanges(delta, known, onChange)
				if sub.Dropped() {
					deltas = nil
				}
			case _, ok := <-events:
				if !ok {
					events = nil
					continue
				}
				if sub.Dropped() {
					deltas = nil
				}
			case <-ctx.Done():
				c.Close()
				return ctx.Err()
			}
		}
		c.Close()
		if err := waitMCPSubscribeRetry(ctx, 250*time.Millisecond); err != nil {
			return err
		}
	}
}

func seedSubscribedGroups(gs []state.Group) map[string]subscribedGroupMeta {
	out := make(map[string]subscribedGroupMeta, len(gs))
	for _, g := range gs {
		out[g.Key()] = groupMeta(g)
	}
	return out
}

func groupMeta(g state.Group) subscribedGroupMeta {
	root := ""
	if g.RootDir != nil {
		root = strings.TrimSpace(*g.RootDir)
	}
	return subscribedGroupMeta{
		identity: strings.TrimSpace(g.Identity),
		root:     root,
		name:     strings.TrimSpace(g.Name),
	}
}

func emitAllKnownChanges(known map[string]subscribedGroupMeta, onChange func(mcp.WorktreeChange)) {
	if onChange == nil {
		return
	}
	if len(known) == 0 {
		onChange(mcp.WorktreeChange{})
		return
	}
	seen := map[string]struct{}{}
	for _, meta := range known {
		if meta.identity == "" {
			continue
		}
		if _, ok := seen[meta.identity]; ok {
			continue
		}
		seen[meta.identity] = struct{}{}
		onChange(mcp.WorktreeChange{Identity: meta.identity, Root: meta.root})
	}
	if len(seen) == 0 {
		onChange(mcp.WorktreeChange{})
	}
}

func emitDeltaChanges(delta state.Delta, known map[string]subscribedGroupMeta, onChange func(mcp.WorktreeChange)) {
	emitted := map[string]struct{}{}
	emit := func(identity, root string) {
		if onChange == nil {
			return
		}
		key := identity + "\x00" + root
		if _, ok := emitted[key]; ok {
			return
		}
		emitted[key] = struct{}{}
		onChange(mcp.WorktreeChange{Identity: identity, Root: root})
	}

	for _, g := range delta.Groups.Added {
		meta := groupMeta(g)
		known[g.Key()] = meta
		emit(meta.identity, meta.root)
	}
	for _, g := range delta.Groups.Updated {
		meta := groupMeta(g)
		known[g.Key()] = meta
		emit(meta.identity, meta.root)
	}
	for _, key := range delta.Groups.Removed {
		prev, ok := known[key]
		delete(known, key)
		if ok {
			emit(prev.identity, prev.root)
		} else {
			emit("", "")
		}
	}

	checkPort := func(p state.Port) {
		if p.Group == nil || strings.TrimSpace(*p.Group) == "" {
			return
		}
		groupName := strings.TrimSpace(*p.Group)
		for _, meta := range known {
			if meta.name == groupName {
				emit(meta.identity, meta.root)
				return
			}
		}
	}
	for _, p := range delta.Ports.Added {
		checkPort(p)
	}
	for _, p := range delta.Ports.Updated {
		checkPort(p)
	}
	if len(emitted) == 0 && (len(delta.Ports.Added) > 0 || len(delta.Ports.Updated) > 0 || len(delta.Ports.Removed) > 0 || delta.Observation != nil) {
		emit("", "")
	}
}

func waitMCPSubscribeRetry(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func startChunkProgressAdapter(onProgress func(mcp.StartProgress)) func(rpc.GroupsStartChunk) {
	if onProgress == nil {
		return nil
	}
	var step atomic.Int64
	return func(chunk rpc.GroupsStartChunk) {
		n := step.Add(1)
		msg := formatStartChunkProgress(chunk)
		onProgress(mcp.StartProgress{Progress: float64(n), Message: msg})
	}
}

func formatStartChunkProgress(chunk rpc.GroupsStartChunk) string {
	switch {
	case chunk.Phase != "":
		if len(chunk.WaitingOn) > 0 {
			return fmt.Sprintf("%s: %s (%s)", chunk.Service, chunk.Phase, strings.Join(chunk.WaitingOn, ", "))
		}
		return fmt.Sprintf("%s: %s", chunk.Service, chunk.Phase)
	case chunk.State != "":
		return fmt.Sprintf("%s: %s", chunk.Service, chunk.State)
	default:
		return chunk.Service
	}
}

func mapStartChunks(chunks []rpc.GroupsStartChunk) []mcp.UpServiceResult {
	out := make([]mcp.UpServiceResult, 0, len(chunks))
	for _, c := range chunks {
		url := ""
		if c.Port > 0 {
			url = groups.URL(c.Port)
		}
		out = append(out, mcp.UpServiceResult{
			Name:       c.Service,
			State:      c.State,
			Ready:      c.Ready,
			PID:        c.PID,
			RunID:      c.RunID,
			Port:       c.Port,
			URL:        url,
			Reason:     c.Reason,
			Error:      c.Error,
			Hint:       c.Hint,
			PortHolder: c.PortHolder,
			IncludedBy: c.IncludedBy,
		})
	}
	return out
}

func parseOptionalDuration(raw string) (time.Duration, bool, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return 0, false, nil
	}
	d, err := time.ParseDuration(trimmed)
	if err != nil || d <= 0 {
		return 0, false, usageError{fmt.Errorf("wait_timeout %q must be a positive duration", raw)}
	}
	return d, true, nil
}

func hasKnownStop(env rpc.KillEnvelope) bool {
	return env.OK || len(env.Results) > 0 || len(env.Affected) > 0
}

func nonNilSlice(in []string) []string {
	if in == nil {
		return []string{}
	}
	return in
}

func mcpError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return &mcp.CodedError{Code: "timeout", Message: "timed out"}
	}
	code, msg, hint := describe(err)
	return &mcp.CodedError{Code: code, Message: msg, Hint: hint}
}
