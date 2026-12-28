package berth

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/sheathedsharp/option-berth/engine/internal/docker"
	"github.com/sheathedsharp/option-berth/engine/internal/git"
	"github.com/sheathedsharp/option-berth/engine/internal/groups"
	"github.com/sheathedsharp/option-berth/engine/internal/ports"
	"github.com/sheathedsharp/option-berth/engine/internal/runs"
	"github.com/sheathedsharp/option-berth/engine/internal/runtimecore"
	"github.com/sheathedsharp/option-berth/engine/internal/state"
)

// Injectable observation adapters for deterministic unit tests.
var (
	listContainersFn   = docker.ListContainers
	inspectContainerFn = docker.InspectContainerState
	containerLogsFn    = docker.ContainerLogs
	scanHostPortsFn    = ports.ScanContextSource
	probeObservationFn = ports.ProbeListenerObservation
	processAliveFn     = isPIDAlive
)

// SenseRequest scopes one `berth_sense` observation.
type SenseRequest struct {
	WorktreeRoot  string
	AllWorktrees  bool
	ProxyPort     int
	SinceRevision string
}

// SenseAllResult is returned when SenseRequest.AllWorktrees is true.
type SenseAllResult struct {
	Schema    string            `json:"schema"`
	ProxyPort int               `json:"proxy_port,omitempty"`
	Worktrees []WorktreeSummary `json:"worktrees"`
}

// Sense produces the canonical single BerthState for one worktree:
// compiled topology + live containers + OS-supervised native runs + on-demand
// host port conflict scan + inlined `first_error` on every failed node +
// deterministic causal diagnosis.
func Sense(ctx context.Context, req SenseRequest) (BerthState, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	graph, err := Compile(ctx, req.WorktreeRoot)
	if err != nil {
		return BerthState{}, err
	}
	rec, hasRec, _ := LoadRecord(graph.WorktreeID)
	allRecords, _ := ListRecords()

	// On-demand host listener table (zero background polling).
	rawPorts, _, scanErr := scanHostPortsFn(ctx)
	coverage := runtimecore.CoverageObservable
	if scanErr != nil {
		coverage = runtimecore.CoverageBlind
	} else if len(rawPorts) == 0 {
		probe := probeObservationFn(ctx)
		if probe.State == ports.ObservationBlind || probe.State == ports.ObservationBindDenied {
			coverage = runtimecore.CoverageBlind
		} else if probe.State == ports.ObservationPartial {
			coverage = runtimecore.CoveragePartial
		}
	}
	allPorts := state.FromListeningAll(rawPorts)
	listenerByPort := indexListenersByPort(allPorts)

	// Single Docker ps -a call when Compose or existing berth containers exist.
	var containers []docker.ObservedContainer
	if graph.ComposeFile != "" || (hasRec && rec.ComposeProject != "") || graph.ParentRoot != "" {
		cCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		if listed, dErr := listContainersFn(cCtx); dErr == nil {
			containers = listed
		}
		cancel()
	}

	localContainers, siblingContainers := partitionContainers(graph, rec, containers)
	ownedPIDs := collectOwnedRuns(graph, rec)
	activeProj := ""
	if hasRec && rec != nil {
		activeProj = strings.TrimSpace(rec.ComposeProject)
	}
	ownedPIDSet := map[int]bool{}
	for _, nr := range ownedPIDs {
		if nr.PID > 0 {
			ownedPIDSet[nr.PID] = true
		}
	}

	// Build NodeState rows from BerthGraph + live reality.
	nodes := make([]NodeState, 0, len(graph.Nodes))
	matchedContainers := map[string]bool{}
	matchedServiceReady := map[string]bool{}
	matchedRuns := map[string]bool{}
	activeLocalPorts := map[int]bool{}

	for _, gn := range graph.Nodes {
		ns := NodeState{
			Name:      gn.Name,
			Kind:      gn.Kind,
			Lifecycle: LifecycleStopped,
		}
		if hasRec && rec.NodeModes != nil {
			if m, ok := rec.NodeModes[gn.Name]; ok {
				ns.Mode = m
			}
		}

		// Borrowed node wired to parent worktree.
		if ns.Mode == ModeBorrow && hasRec && rec.BorrowedEndpoints != nil {
			if pPort, ok := rec.BorrowedEndpoints[gn.Name]; ok && pPort > 0 {
				ns.Lifecycle = LifecycleBorrowed
				ns.Ready = true
				ns.Ports = []int{pPort}
				ns.RawAddrs = []string{fmt.Sprintf("127.0.0.1:%d", pPort)}
				ns.BorrowedFrom = firstNonEmpty(rec.ParentID, graph.ParentID)
				if req.ProxyPort > 0 && isHTTPPort(pPort) {
					ns.URLs = []string{fmt.Sprintf("http://%s.%s.localhost:%d", sanitizeComposeIdent(gn.Name), graph.Slug, req.ProxyPort)}
				}
				nodes = append(nodes, ns)
				continue
			}
		}

		// Match Compose container (preferring this berth's active project over stale exited containers).
		if c, ok := matchLocalContainer(gn.Name, activeProj, localContainers); ok {
			matchedContainers[c.Name] = true
			ns.Container = c.Name
			ns.ComposeProject = c.ComposeProject
			ns.State = c.State
			ns.Status = c.Status
			ns.Ports = append([]int(nil), c.Ports...)
			sort.Ints(ns.Ports)
			udpSet := collectUDPPorts(gn.Ports, c.UDPPorts)
			if len(udpSet) > 0 {
				for p := range udpSet {
					ns.UDPPorts = append(ns.UDPPorts, p)
				}
				sort.Ints(ns.UDPPorts)
			}
			if isRunningState(c.State) {
				ns.Lifecycle = LifecycleReady
				ns.Ready = true
				matchedServiceReady[gn.Name] = true
				for _, p := range ns.Ports {
					activeLocalPorts[p] = true
					ns.RawAddrs = append(ns.RawAddrs, fmt.Sprintf("127.0.0.1:%d", p))
				}
				if req.ProxyPort > 0 {
					for _, p := range ns.Ports {
						if !udpSet[p] && isHTTPPort(p) {
							ns.URLs = append(ns.URLs, fmt.Sprintf("http://%s.%s.localhost:%d", sanitizeComposeIdent(gn.Name), graph.Slug, req.ProxyPort))
							break
						}
					}
				}
			} else {
				populateFailedContainerDetails(ctx, c, &ns)
			}
			nodes = append(nodes, ns)
			continue
		}

		// Match OS-supervised native run.
		if runRec, ok := ownedPIDs[gn.Name]; ok {
			matchedRuns[gn.Name] = true
			ns.RunID = runRec.RunID
			ns.PID = runRec.PID
			alive := processAliveFn(runRec.PID)
			livePorts := findPortsForPID(allPorts, runRec.PID)
			if len(livePorts) == 0 && alive && len(runRec.Ports) > 0 {
				for _, p := range runRec.Ports {
					if _, up := listenerByPort[p]; up {
						livePorts = append(livePorts, p)
					}
				}
			}
			sort.Ints(livePorts)
			ns.Ports = livePorts
			if alive {
				ns.Lifecycle = LifecycleReady
				ns.Ready = true
				for _, p := range livePorts {
					activeLocalPorts[p] = true
					ns.RawAddrs = append(ns.RawAddrs, fmt.Sprintf("127.0.0.1:%d", p))
				}
				for _, p := range runRec.Ports {
					if p > 0 {
						activeLocalPorts[p] = true
					}
				}
				if req.ProxyPort > 0 && len(livePorts) > 0 {
					ns.URLs = []string{fmt.Sprintf("http://%s.%s.localhost:%d", sanitizeComposeIdent(gn.Name), graph.Slug, req.ProxyPort)}
				}
			} else {
				ns.Lifecycle = LifecycleCrashed
				ns.FirstError = readFirstErrorFromFile(runRec.LogPath, runRec.LogOffset)
			}
			nodes = append(nodes, ns)
			continue
		}

		// Check if an unmanaged process from this worktree is already listening on its declared port.
		for _, ps := range gn.Ports {
			if row, up := listenerByPort[ps.HostPort]; up && listenerBelongsToRoot(row, graph.Root) {
				ns.Lifecycle = LifecycleReady
				ns.Ready = true
				ns.PID = row.PID
				ns.Ports = []int{ps.HostPort}
				ns.RawAddrs = []string{fmt.Sprintf("127.0.0.1:%d", ps.HostPort)}
				activeLocalPorts[ps.HostPort] = true
				break
			}
		}

		nodes = append(nodes, ns)
	}

	// Include any berth-managed ad-hoc native runs not already in graph.Nodes
	// so Sense reports them truthfully and never flags their ports as external conflicts.
	extraRunNames := make([]string, 0, len(ownedPIDs))
	for name := range ownedPIDs {
		if !matchedRuns[name] {
			extraRunNames = append(extraRunNames, name)
		}
	}
	sort.Strings(extraRunNames)
	for _, name := range extraRunNames {
		runRec := ownedPIDs[name]
		ns := NodeState{
			Name:  runRec.Name,
			Kind:  NodeNative,
			Mode:  ModeIsolate,
			RunID: runRec.RunID,
			PID:   runRec.PID,
		}
		alive := processAliveFn(runRec.PID)
		livePorts := findPortsForPID(allPorts, runRec.PID)
		if len(livePorts) == 0 && alive && len(runRec.Ports) > 0 {
			for _, p := range runRec.Ports {
				if p > 0 {
					livePorts = append(livePorts, p)
				}
			}
		}
		sort.Ints(livePorts)
		ns.Ports = livePorts
		if alive {
			ns.Lifecycle = LifecycleReady
			ns.Ready = true
			for _, p := range livePorts {
				activeLocalPorts[p] = true
				ns.RawAddrs = append(ns.RawAddrs, fmt.Sprintf("127.0.0.1:%d", p))
			}
			for _, p := range runRec.Ports {
				if p > 0 {
					activeLocalPorts[p] = true
				}
			}
			if req.ProxyPort > 0 {
				for _, p := range livePorts {
					if isHTTPPort(p) {
						ns.URLs = []string{fmt.Sprintf("http://%s.%s.localhost:%d", sanitizeComposeIdent(ns.Name), graph.Slug, req.ProxyPort)}
						break
					}
				}
			}
		} else {
			ns.Lifecycle = LifecycleCrashed
			ns.FirstError = readFirstErrorFromFile(runRec.LogPath, runRec.LogOffset)
		}
		nodes = append(nodes, ns)
	}

	// Include any extra containers owned by this worktree that were not in the compiled graph,
	// skipping stale exited pre-berth containers already superseded by a live berth service.
	for _, c := range localContainers {
		if matchedContainers[c.Name] {
			continue
		}
		if !isRunningState(c.State) && activeProj != "" && c.ComposeProject != activeProj && matchedServiceReady[c.ComposeService] {
			continue
		}
		ns := NodeState{
			Name:           firstNonEmpty(c.ComposeService, c.Name),
			Kind:           NodeExternal,
			Mode:           ModeObserve,
			Container:      c.Name,
			ComposeProject: c.ComposeProject,
			State:          c.State,
			Status:         c.Status,
			Ports:          append([]int(nil), c.Ports...),
			UDPPorts:       append([]int(nil), c.UDPPorts...),
		}
		sort.Ints(ns.Ports)
		sort.Ints(ns.UDPPorts)
		if isRunningState(c.State) {
			ns.Lifecycle = LifecycleReady
			ns.Ready = true
			for _, p := range ns.Ports {
				activeLocalPorts[p] = true
				ns.RawAddrs = append(ns.RawAddrs, fmt.Sprintf("127.0.0.1:%d", p))
			}
		} else {
			populateFailedContainerDetails(ctx, c, &ns)
		}
		nodes = append(nodes, ns)
	}

	// Build compact sibling node visibility so agents know what sibling berths own.
	siblingNodes := make([]NodeState, 0, len(siblingContainers))
	siblingPorts := map[int]docker.ObservedContainer{}
	for _, c := range siblingContainers {
		ns := NodeState{
			Name:           firstNonEmpty(c.ComposeService, c.Name),
			Kind:           NodeExternal,
			Mode:           ModeObserve,
			Container:      c.Name,
			ComposeProject: c.ComposeProject,
			State:          c.State,
			Status:         c.Status,
			Ports:          append([]int(nil), c.Ports...),
			Lifecycle:      LifecycleStopped,
		}
		if isRunningState(c.State) {
			ns.Lifecycle = LifecycleReady
			ns.Ready = true
			for _, p := range c.Ports {
				siblingPorts[p] = c
			}
		}
		siblingNodes = append(siblingNodes, ns)
	}

	// Detect declared port conflicts against host listeners & sibling berths,
	// skipping nodes already cleanly running (e.g. remapped), borrowed, or
	// intentionally left in observe mode (such as `--only` unselected nodes or
	// optional native scripts in an active Compose repo).
	resolvedNodes := map[string]bool{}
	hasObservedCompose := activeProj != ""
	for _, n := range nodes {
		if n.Lifecycle == LifecycleReady || n.Lifecycle == LifecycleBorrowed {
			resolvedNodes[n.Name] = true
		}
		if n.Kind == NodeCompose && (n.Container != "" || n.Lifecycle == LifecycleReady || n.Lifecycle == LifecycleCrashed || n.Lifecycle == LifecycleOOMKilled) {
			hasObservedCompose = true
		}
	}
	conflicts := detectPortConflicts(graph, rec, allPorts, activeLocalPorts, resolvedNodes, ownedPIDSet, hasObservedCompose, siblingPorts, allRecords)
	conflictByService := map[string]PortConflict{}
	for _, pc := range conflicts {
		if pc.Service != "" {
			conflictByService[pc.Service] = pc
		}
	}
	for i := range nodes {
		if nodes[i].Lifecycle == LifecycleStopped {
			if _, hasConflict := conflictByService[nodes[i].Name]; hasConflict {
				nodes[i].Lifecycle = LifecyclePortConflict
			}
		}
	}

	var stateUnits []StateUnitStatus
	if hasRec {
		stateUnits = rec.StateUnits
	}

	bs := BerthState{
		Schema:     StateSchema,
		ObservedAt: time.Now().UTC().Format(time.RFC3339),
		Worktree: WorktreeMeta{
			ID:              graph.WorktreeID,
			Root:            graph.Root,
			Name:            graph.Name,
			Slug:            graph.Slug,
			Branch:          graph.Branch,
			IsLinked:        graph.IsLinked,
			ParentID:        graph.ParentID,
			ParentRoot:      graph.ParentRoot,
			ComposeFile:     graph.ComposeFile,
			ManifestPresent: graph.ManifestPath != "",
		},
		Coverage:       coverage,
		ProxyPort:      req.ProxyPort,
		Nodes:          nodes,
		SiblingNodes:   siblingNodes,
		PortConflicts:  conflicts,
		StateUnits:     stateUnits,
		ComposeHazards: graph.ComposeHazards,
		StaticRefs:     graph.StaticRefs,
	}
	reduceBerthDiagnosis(&bs)
	bs.Revision = bs.ComputeRevision()
	return bs, nil
}

// SenseAll returns a compact cross-worktree inventory merging `git worktree list`
// with active berth records and live Docker containers in one batched pass.
func SenseAll(ctx context.Context, baseDir string, proxyPort int) (SenseAllResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	records, _ := ListRecords()
	seenRoot := map[string]bool{}
	roots := make([]string, 0)

	addRoot := func(r string) {
		r = strings.TrimSpace(r)
		if r == "" {
			return
		}
		canon := groups.Canonical(r)
		if !seenRoot[canon] {
			seenRoot[canon] = true
			roots = append(roots, canon)
		}
	}

	if strings.TrimSpace(baseDir) != "" {
		if wts, err := git.ListWorktrees(ctx, baseDir); err == nil {
			for _, wt := range wts {
				if !wt.Bare && wt.Path != "" {
					addRoot(wt.Path)
				}
			}
		}
		addRoot(baseDir)
	}
	for _, rec := range records {
		addRoot(rec.Root)
	}

	var containers []docker.ObservedContainer
	cCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	if listed, err := listContainersFn(cCtx); err == nil {
		containers = listed
	}
	cancel()

	recByID := map[string]BerthRecord{}
	for _, r := range records {
		recByID[r.WorktreeID] = r
	}

	summaries := make([]WorktreeSummary, 0, len(roots))
	for _, r := range roots {
		_, statErr := os.Stat(r)
		exists := statErr == nil
		wtID := groups.WorktreeTokenFor(r)
		name := filepath.Base(r)
		branch := ""
		isLinked := false
		if exists {
			if co, ok := groups.Locate(r); ok && co.Worktree != "" {
				isLinked = true
			}
			if t, gErr := git.ReadTree(ctx, r); gErr == nil {
				branch = t.Branch
			}
		}
		slug := MakeSlug(branch, name)
		rec, hasRec := recByID[wtID]

		portSet := map[int]bool{}
		runningCount := 0
		failedCount := 0
		activeProj := ""
		if hasRec {
			activeProj = rec.ComposeProject
			for _, nr := range rec.NativeRuns {
				if processAliveFn(nr.PID) {
					runningCount++
					for _, p := range nr.Ports {
						portSet[p] = true
					}
				}
			}
		}
		activeProjRunning := map[string]bool{}
		if activeProj != "" {
			for _, c := range containers {
				if c.ComposeProject == activeProj && isRunningState(c.State) && c.ComposeService != "" {
					activeProjRunning[c.ComposeService] = true
				}
			}
		}
		for _, c := range containers {
			if containerBelongsToWorktree(c, r, activeProj) {
				if activeProj == "" && c.ComposeProject != "" {
					activeProj = c.ComposeProject
				}
				if isRunningState(c.State) {
					runningCount++
					for _, p := range c.Ports {
						portSet[p] = true
					}
				} else if activeProj != "" && c.ComposeProject != activeProj && activeProjRunning[c.ComposeService] {
					// Superseded exited pre-berth container for a service now healthy in this berth.
					continue
				} else {
					failedCount++
				}
			}
		}
		portList := make([]int, 0, len(portSet))
		for p := range portSet {
			portList = append(portList, p)
		}
		sort.Ints(portList)

		health := runtimecore.WorldIdle
		switch {
		case failedCount > 0:
			health = runtimecore.WorldBroken
		case runningCount > 0:
			health = runtimecore.WorldHealthy
		}

		var urls []string
		if proxyPort > 0 && runningCount > 0 {
			urls = []string{fmt.Sprintf("http://%s.localhost:%d", slug, proxyPort)}
		}
		hasCompose := exists && groups.HasComposeFile(r)
		hasManifest := exists && findOptionalManifest(r) != ""

		summaries = append(summaries, WorktreeSummary{
			ID:            wtID,
			Root:          r,
			Name:          name,
			Slug:          slug,
			Branch:        branch,
			IsLinked:      isLinked,
			Exists:        exists,
			Health:        health,
			RunningNodes:  runningCount,
			Ports:         portList,
			URLs:          urls,
			HasCompose:    hasCompose,
			HasManifest:   hasManifest,
			ActiveProject: activeProj,
		})
	}
	sort.Slice(summaries, func(i, j int) bool { return summaries[i].Root < summaries[j].Root })
	return SenseAllResult{
		Schema:    StateSchema,
		ProxyPort: proxyPort,
		Worktrees: summaries,
	}, nil
}

func populateFailedContainerDetails(ctx context.Context, c docker.ObservedContainer, ns *NodeState) {
	ns.Lifecycle = LifecycleCrashed
	ns.Ready = false
	iCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	if info, err := inspectContainerFn(iCtx, c.Name); err == nil {
		code := info.ExitCode
		ns.ExitCode = &code
		ns.OOMKilled = info.OOMKilled
		if info.OOMKilled {
			ns.Lifecycle = LifecycleOOMKilled
		}
	}
	cancel()

	lCtx, lCancel := context.WithTimeout(ctx, 2*time.Second)
	if rawLogs, err := containerLogsFn(lCtx, c.Name, 200); err == nil && len(rawLogs) > 0 {
		lines := strings.Split(strings.ReplaceAll(string(rawLogs), "\r\n", "\n"), "\n")
		if fe := runtimecore.FindFirstErrorLine(lines); fe != "" {
			ns.FirstError = trimBytes(fe, 240)
		} else {
			ns.FirstError = trimBytes(lastNonEmptyLine(lines), 240)
		}
	}
	lCancel()
}

func readFirstErrorFromFile(logPath string, offset int64) string {
	if strings.TrimSpace(logPath) == "" {
		return ""
	}
	f, err := os.Open(logPath)
	if err != nil {
		return ""
	}
	defer f.Close()
	if offset > 0 {
		_, _ = f.Seek(offset, 0)
	}
	buf := make([]byte, 64<<10)
	n, _ := f.Read(buf)
	if n <= 0 {
		return ""
	}
	lines := strings.Split(strings.ReplaceAll(string(buf[:n]), "\r\n", "\n"), "\n")
	if fe := runtimecore.FindFirstErrorLine(lines); fe != "" {
		return trimBytes(fe, 240)
	}
	return trimBytes(lastNonEmptyLine(lines), 240)
}

func reduceBerthDiagnosis(bs *BerthState) {
	if bs.Coverage == runtimecore.CoverageBlind {
		bs.Health = runtimecore.WorldBlind
		bs.Diagnosis = runtimecore.CausalDiagnosis{
			Healthy: false,
			Summary: "listener observation is blind; empty ports do not prove services are stopped",
		}
		return
	}

	var rootCauses []runtimecore.RootCause
	var actions []runtimecore.NextAction
	running := 0
	severe := false

	for _, pc := range bs.PortConflicts {
		sev := runtimecore.SeverityWarning
		if pc.HolderScope == "external_host" || pc.HolderScope == "external_container" {
			sev = runtimecore.SeverityHigh
			severe = true
		}
		holder := pc.HolderScope
		if pc.HolderContainer != "" {
			holder = fmt.Sprintf("%s container %s", pc.HolderScope, pc.HolderContainer)
		} else if pc.HolderPID > 0 {
			holder = fmt.Sprintf("%s PID %d (%s)", pc.HolderScope, pc.HolderPID, pc.HolderCmd)
		}
		rootCauses = append(rootCauses, runtimecore.RootCause{
			ID:       fmt.Sprintf("port_conflict:%s:%d", pc.Service, pc.Port),
			Service:  firstNonEmpty(pc.Service, fmt.Sprintf("port-%d", pc.Port)),
			Kind:     runtimecore.DriftPortOccupied,
			Severity: sev,
			Summary:  fmt.Sprintf("declared port %d is occupied by %s", pc.Port, holder),
			Command:  "oberth up --isolate",
		})
	}

	for _, n := range bs.Nodes {
		switch n.Lifecycle {
		case LifecycleReady, LifecycleBorrowed:
			running++
		case LifecycleCrashed, LifecycleOOMKilled, LifecycleCrashLoop:
			severe = true
			summary := fmt.Sprintf("node %s is %s", n.Name, n.Lifecycle)
			if n.Status != "" {
				summary = fmt.Sprintf("node %s (%s)", n.Name, n.Status)
			}
			rootCauses = append(rootCauses, runtimecore.RootCause{
				ID:         "node_failed:" + n.Name,
				Service:    n.Name,
				Kind:       runtimecore.DriftServiceCrashed,
				Severity:   runtimecore.SeverityCritical,
				Summary:    summary,
				FirstError: n.FirstError,
				Command:    "oberth up --isolate",
			})
		}
	}

	if len(bs.PortConflicts) > 0 {
		actions = append(actions, runtimecore.NextAction{
			Priority: 1,
			Safety:   runtimecore.SafetyLocalRestart,
			Summary:  "Bring up isolated berth with automatic conflict-free port remapping (never kill external/sibling holders or edit tracked files)",
			Command:  "berth_apply(action='up')",
		})
	} else if severe {
		actions = append(actions, runtimecore.NextAction{
			Priority: 1,
			Safety:   runtimecore.SafetyLocalRestart,
			Summary:  "Fix root cause from inlined first_error, then run berth_apply(action='restart')",
			Command:  "berth_apply(action='restart')",
		})
	}

	switch {
	case severe:
		bs.Health = runtimecore.WorldBroken
	case len(rootCauses) > 0:
		bs.Health = runtimecore.WorldDegraded
	case running > 0:
		bs.Health = runtimecore.WorldHealthy
	default:
		bs.Health = runtimecore.WorldIdle
	}

	if len(rootCauses) == 0 {
		bs.Diagnosis = runtimecore.CausalDiagnosis{Healthy: true}
		return
	}
	bs.Diagnosis = runtimecore.CausalDiagnosis{
		Healthy:     false,
		Summary:     fmt.Sprintf("%d root cause(s) detected", len(rootCauses)),
		RootCauses:  rootCauses,
		NextActions: actions,
	}
}

func detectPortConflicts(
	graph BerthGraph,
	rec *BerthRecord,
	allPorts []state.Port,
	activeLocalPorts map[int]bool,
	resolvedNodes map[string]bool,
	ownedPIDSet map[int]bool,
	hasObservedCompose bool,
	siblingPorts map[int]docker.ObservedContainer,
	allRecords []BerthRecord,
) []PortConflict {
	byPort := indexListenersByPort(allPorts)
	siblingRecordByPort := map[int]BerthRecord{}
	for _, r := range allRecords {
		if r.WorktreeID == graph.WorktreeID {
			continue
		}
		for _, ps := range r.PortAllocations {
			for _, p := range ps {
				siblingRecordByPort[p] = r
			}
		}
	}

	var conflicts []PortConflict
	seen := map[string]bool{}
	for _, n := range graph.Nodes {
		if resolvedNodes[n.Name] {
			continue
		}
		if rec != nil && rec.NodeModes != nil && rec.NodeModes[n.Name] == ModeObserve {
			continue
		}
		if n.Kind == NodeNative && n.Optional && graph.ComposeFile != "" && hasObservedCompose {
			continue
		}
		for _, ps := range n.Ports {
			if ps.HostPort <= 0 || activeLocalPorts[ps.HostPort] {
				continue
			}
			key := fmt.Sprintf("%s:%d", n.Name, ps.HostPort)
			if seen[key] {
				continue
			}
			if sib, ok := siblingPorts[ps.HostPort]; ok {
				seen[key] = true
				pc := PortConflict{
					Port:            ps.HostPort,
					Service:         n.Name,
					Source:          n.Source,
					HolderScope:     "sibling_berth",
					HolderWorktree:  sib.ComposeWorkingDir,
					HolderContainer: sib.Name,
				}
				if row, up := byPort[ps.HostPort]; up {
					pc.HolderPID = row.PID
					pc.HolderCmd = firstNonEmpty(row.Command, row.Process)
				}
				conflicts = append(conflicts, pc)
				continue
			}
			row, up := byPort[ps.HostPort]
			if !up {
				continue
			}
			if ownedPIDSet[row.PID] || listenerBelongsToRoot(row, graph.Root) {
				continue
			}
			seen[key] = true
			scope := "external_host"
			holderWT := ""
			holderContainer := ""
			if sibRec, ok := siblingRecordByPort[ps.HostPort]; ok {
				scope = "sibling_berth"
				holderWT = sibRec.Root
			} else if row.Docker != nil && row.Docker.Container != "" {
				scope = "external_container"
				holderContainer = row.Docker.Container
			}
			conflicts = append(conflicts, PortConflict{
				Port:            ps.HostPort,
				Service:         n.Name,
				Source:          n.Source,
				HolderPID:       row.PID,
				HolderCmd:       firstNonEmpty(row.Command, row.Process, row.DisplayName),
				HolderScope:     scope,
				HolderWorktree:  holderWT,
				HolderContainer: holderContainer,
			})
		}
	}
	sort.Slice(conflicts, func(i, j int) bool {
		if conflicts[i].Port != conflicts[j].Port {
			return conflicts[i].Port < conflicts[j].Port
		}
		return conflicts[i].Service < conflicts[j].Service
	})
	return conflicts
}

func partitionContainers(graph BerthGraph, rec *BerthRecord, listed []docker.ObservedContainer) (local, sibling []docker.ObservedContainer) {
	activeProj := ""
	if rec != nil {
		activeProj = rec.ComposeProject
	}
	mainRoot := graph.ParentRoot
	if mainRoot == "" && !graph.IsLinked {
		mainRoot = graph.Root
	}
	for _, c := range listed {
		if containerBelongsToWorktree(c, graph.Root, activeProj) {
			local = append(local, c)
			continue
		}
		wd := strings.TrimSpace(c.ComposeWorkingDir)
		if wd == "" || mainRoot == "" {
			continue
		}
		canonWD := groups.Canonical(wd)
		if co, ok := groups.Locate(canonWD); ok && groups.Canonical(co.Main) == mainRoot {
			sibling = append(sibling, c)
		} else if groups.Under(canonWD, mainRoot) {
			sibling = append(sibling, c)
		}
	}
	return local, sibling
}

func containerBelongsToWorktree(c docker.ObservedContainer, root, activeProj string) bool {
	if activeProj != "" && strings.TrimSpace(c.ComposeProject) == activeProj {
		return true
	}
	wd := strings.TrimSpace(c.ComposeWorkingDir)
	if wd == "" {
		return false
	}
	return groups.Under(groups.Canonical(wd), groups.Canonical(root))
}

func matchLocalContainer(serviceName, activeProj string, local []docker.ObservedContainer) (docker.ObservedContainer, bool) {
	// Tier 1: containers belonging to this berth's active managed project
	// (prefer running over exited inside the same project).
	if activeProj != "" {
		var activeExited *docker.ObservedContainer
		for i := range local {
			c := local[i]
			if c.ComposeProject != activeProj {
				continue
			}
			if c.ComposeService == serviceName || c.Name == serviceName {
				if isRunningState(c.State) {
					return c, true
				}
				if activeExited == nil {
					cp := c
					activeExited = &cp
				}
			}
		}
		if activeExited != nil {
			return *activeExited, true
		}
	}
	// Tier 2: any running container matching this service in this worktree.
	var exitedFallback *docker.ObservedContainer
	for i := range local {
		c := local[i]
		if c.ComposeService == serviceName || c.Name == serviceName {
			if isRunningState(c.State) {
				return c, true
			}
			if exitedFallback == nil {
				cp := c
				exitedFallback = &cp
			}
		}
	}
	// Tier 3: exited container from pre-berth project (surfaces pre-existing crashes).
	if exitedFallback != nil {
		return *exitedFallback, true
	}
	return docker.ObservedContainer{}, false
}

func collectUDPPorts(declared []PortSpec, observedUDP []int) map[int]bool {
	out := map[int]bool{}
	for _, p := range observedUDP {
		if p > 0 {
			out[p] = true
		}
	}
	for _, ps := range declared {
		if strings.EqualFold(strings.TrimSpace(ps.Protocol), "udp") && ps.HostPort > 0 {
			out[ps.HostPort] = true
		}
	}
	return out
}

func collectOwnedRuns(graph BerthGraph, rec *BerthRecord) map[string]NativeRunRecord {
	out := map[string]NativeRunRecord{}
	if rec != nil {
		for _, nr := range rec.NativeRuns {
			out[nr.Name] = nr
		}
	}
	// Also inspect runs.json for any detached `oberth start -d` runs belonging to this worktree.
	for _, e := range runs.Load().Active() {
		if e.GroupOf() != graph.Name && !groups.Under(groups.Canonical(e.Cwd), graph.Root) {
			continue
		}
		name := e.NameOf()
		if _, exists := out[name]; exists {
			continue
		}
		started, _ := time.Parse(time.RFC3339, e.StartedAt)
		var ps []int
		if e.PortHint > 0 {
			ps = []int{e.PortHint}
		}
		out[name] = NativeRunRecord{
			Name:      name,
			RunID:     e.ID,
			PID:       e.PID,
			Cmd:       e.Cmd,
			Argv:      e.Argv,
			Cwd:       e.Cwd,
			Ports:     ps,
			LogPath:   e.LogPath,
			LogOffset: e.LogOffset,
			StartedAt: started,
		}
	}
	return out
}

func indexListenersByPort(all []state.Port) map[int]state.Port {
	out := make(map[int]state.Port, len(all))
	for _, p := range all {
		if p.Port <= 0 {
			continue
		}
		prev, ok := out[p.Port]
		if !ok || (prev.PID == 0 && p.PID > 0) || (prev.Docker == nil && p.Docker != nil) {
			out[p.Port] = p
		}
	}
	return out
}

func findPortsForPID(all []state.Port, pid int) []int {
	if pid <= 0 {
		return nil
	}
	seen := map[int]bool{}
	var out []int
	for _, p := range all {
		if p.PID == pid && p.Port > 0 && !seen[p.Port] {
			seen[p.Port] = true
			out = append(out, p.Port)
		}
	}
	return out
}

func listenerBelongsToRoot(p state.Port, root string) bool {
	if p.ProjectRoot != nil && groups.Under(groups.Canonical(*p.ProjectRoot), root) {
		return true
	}
	if p.Cwd != "" && groups.Under(groups.Canonical(p.Cwd), root) {
		return true
	}
	return false
}

func findOptionalManifest(root string) string {
	for _, name := range append([]string{"berth.yaml"}, groups.ConfigNames()...) {
		p := filepath.Join(root, name)
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return ""
}

func isRunningState(s string) bool {
	low := strings.ToLower(strings.TrimSpace(s))
	return low == "" || low == "running"
}

func isHTTPPort(port int) bool {
	switch port {
	case 5432, 3306, 6379, 27017, 5672, 9092, 11211:
		return false
	default:
		return port > 0
	}
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

func lastNonEmptyLine(lines []string) string {
	for i := len(lines) - 1; i >= 0; i-- {
		if s := strings.TrimSpace(lines[i]); s != "" {
			return s
		}
	}
	return ""
}

func trimBytes(s string, max int) string {
	s = strings.TrimSpace(s)
	if len(s) <= max {
		return s
	}
	return s[:max] + "..."
}
