package berth

import (
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/sheathedsharp/option-berth/engine/internal/docker"
	"github.com/sheathedsharp/option-berth/engine/internal/paths"
	"github.com/sheathedsharp/option-berth/engine/internal/runtimecore"
	"github.com/sheathedsharp/option-berth/engine/internal/state"
)

// Injectable execution hooks for unit tests.
var (
	composeUpFn          = docker.ComposeUp
	composeDownFn        = docker.ComposeDown
	listNetworkSubnetsFn = docker.ListNetworkSubnets
)

// ApplyAction enumerates transactional lifecycle verbs supported by `berth_apply`.
type ApplyAction string

const (
	ActionUp         ApplyAction = "up"
	ActionFork       ApplyAction = "fork"
	ActionRestart    ApplyAction = "restart"
	ActionCheckpoint ApplyAction = "checkpoint"
	ActionReset      ApplyAction = "reset"
	ActionDown       ApplyAction = "down"
)

// ApplyRequest drives one transactional berth mutation.
type ApplyRequest struct {
	WorktreeRoot   string
	Action         ApplyAction
	Only           []string            // Subset of services to launch/restart
	BorrowDeps     bool                // Borrow transitive dependencies of Only from parent worktree
	NodeModes      map[string]NodeMode // Explicit per-node mode overrides (isolate|branch|borrow|ephemeral)
	ParentWorktree string              // Optional source worktree for fork/borrow (defaults to Git main checkout)
	Ephemeral      bool                // Default all stateful nodes to ephemeral instead of CoW branch
	CheckpointName string              // Checkpoint label for checkpoint/reset
	Build          bool                // Pass --build on Compose up
	Force          bool                // Force stop / remove isolated volumes on down
	Wait           bool                // Wait for TCP/HTTP readiness (default true)
	WaitTimeout    time.Duration       // Bounded readiness timeout (default 35s)
	ProxyPort      int                 // Active *.localhost proxy port for returned URLs
	AdHocName      string              // Optional one-off native command name
	AdHocCmd       string              // Optional one-off native command to run supervised
	AdHocPort      int                 // Optional preferred port for ad-hoc native command
}

// ActionReceipt is the compact structured receipt returned by `berth_apply`.
type ActionReceipt struct {
	OK              bool                    `json:"ok"`
	Action          ApplyAction             `json:"action"`
	WorktreeID      string                  `json:"worktree_id"`
	Root            string                  `json:"root"`
	Slug            string                  `json:"slug"`
	ComposeProject  string                  `json:"compose_project,omitempty"`
	ActiveNodes     []string                `json:"active_nodes,omitempty"`
	BorrowedNodes   []string                `json:"borrowed_nodes,omitempty"`
	Stopped         []string                `json:"stopped,omitempty"`
	RemappedPorts   map[int]int             `json:"remapped_ports,omitempty"`
	RemappedSubnets map[string]string       `json:"remapped_subnets,omitempty"`
	Endpoints       map[string][]string     `json:"endpoints,omitempty"`
	URLs            map[string]string       `json:"urls,omitempty"`
	StateUnits      []StateUnitStatus       `json:"state_units,omitempty"`
	StaticRefs      []StaticPortRef         `json:"static_refs,omitempty"`
	Checkpoint      string                  `json:"checkpoint,omitempty"`
	Health          runtimecore.WorldHealth `json:"health"`
	RootCauses      []runtimecore.RootCause `json:"root_causes,omitempty"`
	Notes           []string                `json:"notes,omitempty"`
	Error           string                  `json:"error,omitempty"`
}

// StateMaterializer is plugged in by M2 (CoW state branching + tracked DB shield).
type StateMaterializer interface {
	Materialize(ctx context.Context, graph BerthGraph, modes map[string]NodeMode, parentRoot string) (StateMaterializeResult, error)
	Checkpoint(ctx context.Context, graph BerthGraph, rec *BerthRecord, name string) (CheckpointRecord, error)
	Reset(ctx context.Context, graph BerthGraph, rec *BerthRecord, name string) ([]StateUnitStatus, error)
	Cleanup(ctx context.Context, rec *BerthRecord, removeVolumes bool) error
}

// StateMaterializeResult carries materialized CoW paths, Docker volume names,
// and tracked-DB shield redirects for one berth activation.
type StateMaterializeResult struct {
	Units           []StateUnitStatus
	VolumeMap       map[string]string
	ShieldRedirects map[string]string
	Notes           []string
}

var defaultMaterializer StateMaterializer = noopMaterializer{}

// SetDefaultMaterializer wires the M2 CoW state engine into Apply.
func SetDefaultMaterializer(m StateMaterializer) {
	if m != nil {
		defaultMaterializer = m
	}
}

type noopMaterializer struct{}

func (noopMaterializer) Materialize(context.Context, BerthGraph, map[string]NodeMode, string) (StateMaterializeResult, error) {
	return StateMaterializeResult{}, nil
}
func (noopMaterializer) Checkpoint(_ context.Context, _ BerthGraph, _ *BerthRecord, name string) (CheckpointRecord, error) {
	return CheckpointRecord{Name: name, CreatedAt: time.Now().UTC()}, nil
}
func (noopMaterializer) Reset(_ context.Context, _ BerthGraph, rec *BerthRecord, _ string) ([]StateUnitStatus, error) {
	if rec != nil {
		return rec.StateUnits, nil
	}
	return nil, nil
}
func (noopMaterializer) Cleanup(context.Context, *BerthRecord, bool) error { return nil }

// Apply executes one transactional berth lifecycle operation.
func Apply(ctx context.Context, req ApplyRequest) (ActionReceipt, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	graph, err := Compile(ctx, req.WorktreeRoot)
	if err != nil {
		return ActionReceipt{OK: false, Action: req.Action, Error: err.Error()}, err
	}
	if req.WaitTimeout <= 0 {
		req.WaitTimeout = 35 * time.Second
	}

	switch req.Action {
	case ActionDown:
		return applyDown(ctx, graph, req)
	case ActionCheckpoint:
		return applyCheckpoint(ctx, graph, req)
	case ActionReset:
		return applyReset(ctx, graph, req)
	case ActionRestart:
		_, _ = applyDown(ctx, graph, req)
		upReq := req
		upReq.Action = ActionUp
		receipt, err := applyUpOrFork(ctx, graph, upReq)
		receipt.Action = ActionRestart
		return receipt, err
	case ActionUp, ActionFork:
		return applyUpOrFork(ctx, graph, req)
	default:
		err := fmt.Errorf("unsupported berth_apply action %q (want up, fork, restart, checkpoint, reset, down)", req.Action)
		return ActionReceipt{OK: false, Action: req.Action, Error: err.Error()}, err
	}
}

func applyUpOrFork(ctx context.Context, graph BerthGraph, req ApplyRequest) (ActionReceipt, error) {
	receipt := ActionReceipt{
		Action:     req.Action,
		WorktreeID: graph.WorktreeID,
		Root:       graph.Root,
		Slug:       graph.Slug,
		Endpoints:  map[string][]string{},
		URLs:       map[string]string{},
		StaticRefs: graph.StaticRefs,
	}

	// Fast path: ad-hoc supervised native process (`oberth up --name X --cmd ...`).
	if strings.TrimSpace(req.AdHocCmd) != "" {
		return applyAdHocNative(ctx, graph, req, receipt)
	}

	parentRoot := strings.TrimSpace(req.ParentWorktree)
	if parentRoot == "" {
		parentRoot = graph.ParentRoot
	}

	// Resolve per-node ownership modes (isolate | branch | borrow | ephemeral).
	modes, borrowedEndpoints, borrowedOrigPorts, modeNotes := resolveNodeModes(ctx, graph, req, parentRoot)
	receipt.Notes = append(receipt.Notes, modeNotes...)

	// Materialize CoW state branches & Git-tracked DB shields before launching compute.
	matRes, matErr := defaultMaterializer.Materialize(ctx, graph, modes, parentRoot)
	if matErr != nil {
		receipt.Error = matErr.Error()
		return receipt, matErr
	}
	receipt.StateUnits = matRes.Units
	receipt.Notes = append(receipt.Notes, matRes.Notes...)

	prevRec, hadPrev, _ := LoadRecord(graph.WorktreeID)
	reusableNative := map[string]NativeRunRecord{}
	if hadPrev && prevRec != nil && req.Action == ActionUp {
		for _, nr := range prevRec.NativeRuns {
			if nr.PID > 0 && processAliveFn(nr.PID) {
				reusableNative[nr.Name] = nr
			}
		}
	}

	// Gather currently occupied host ports + sibling berth allocations + other
	// running Docker containers (including UDP ports), excluding this berth's own
	// live ports so idempotent re-up never cascades remaps.
	selfProject := "berth-" + graph.WorktreeID
	if hadPrev && prevRec != nil && strings.TrimSpace(prevRec.ComposeProject) != "" {
		selfProject = strings.TrimSpace(prevRec.ComposeProject)
	}
	selfPorts := collectSelfPorts(ctx, selfProject, prevRec)
	usedPorts := collectOccupiedPorts(ctx, graph.WorktreeID, selfProject, selfPorts)
	portRemap := map[int]int{}
	allocatedByNode := map[string][]int{}

	for _, n := range graph.Nodes {
		if modes[n.Name] == ModeBorrow || modes[n.Name] == ModeObserve {
			continue
		}
		if prev, ok := reusableNative[n.Name]; ok && len(prev.Ports) > 0 {
			allocatedByNode[n.Name] = append([]int(nil), prev.Ports...)
			for _, p := range prev.Ports {
				usedPorts[p] = true
			}
			continue
		}
		for _, ps := range n.Ports {
			if ps.HostPort <= 0 && ps.EnvVar == "" {
				continue
			}
			alloc, aErr := AllocatePortWithSelf(ps.HostPort, usedPorts, selfPorts)
			if aErr != nil {
				receipt.Error = aErr.Error()
				return receipt, aErr
			}
			allocatedByNode[n.Name] = append(allocatedByNode[n.Name], alloc)
			if ps.HostPort > 0 && alloc != ps.HostPort {
				portRemap[ps.HostPort] = alloc
			}
		}
	}

	rec := &BerthRecord{
		WorktreeID:        graph.WorktreeID,
		Root:              graph.Root,
		Name:              graph.Name,
		Slug:              graph.Slug,
		Branch:            graph.Branch,
		ParentRoot:        parentRoot,
		ParentID:          graph.ParentID,
		NodeModes:         modes,
		PortAllocations:   allocatedByNode,
		RemappedPorts:     portRemap,
		BorrowedEndpoints: borrowedEndpoints,
		StateUnits:        matRes.Units,
		ShieldRedirects:   matRes.ShieldRedirects,
	}
	if hadPrev && prevRec != nil {
		rec.Checkpoints = prevRec.Checkpoints
		rec.NativeRuns = prevRec.NativeRuns
	}

	// 1. Execute virtualized Docker Compose stack if the graph contains active Compose nodes.
	activeCompose := filterNodesByKind(graph.Nodes, NodeCompose, modes)
	if graph.ComposeFile != "" && len(activeCompose) > 0 {
		project := "berth-" + graph.WorktreeID
		rawSpec, specErr := loadComposeSpecForVirt(ctx, graph.Root, graph.ComposeFile)
		if specErr != nil {
			receipt.Error = specErr.Error()
			return receipt, specErr
		}
		usedSubnets, _ := listNetworkSubnetsFn(ctx, project+"_")
		virt, vErr := VirtualizeCompose(rawSpec, VirtualizeOptions{
			WorktreeID:        graph.WorktreeID,
			RepoRoot:          graph.Root,
			ProjectName:       project,
			NodeModes:         modes,
			PortRemap:         portRemap,
			UsedSubnets:       usedSubnets,
			BorrowedEndpoints: borrowedEndpoints,
			BorrowedOrigPorts: borrowedOrigPorts,
			VolumeMap:         matRes.VolumeMap,
			ShieldRedirects:   matRes.ShieldRedirects,
		})
		if vErr != nil {
			receipt.Error = vErr.Error()
			return receipt, vErr
		}
		if len(virt.RemappedSubnets) > 0 {
			receipt.RemappedSubnets = virt.RemappedSubnets
		}
		composePath, wErr := WriteVirtualizedCompose(paths.BerthDir(graph.WorktreeID), virt.YAMLBytes)
		if wErr != nil {
			receipt.Error = wErr.Error()
			return receipt, wErr
		}
		rec.ComposeProject = virt.ProjectName
		rec.ComposeFile = composePath
		rec.IsolatedVolumes = virt.IsolatedVols
		receipt.ComposeProject = virt.ProjectName
		receipt.BorrowedNodes = append(receipt.BorrowedNodes, virt.BorrowedNodes...)

		if _, upErr := composeUpFn(ctx, virt.ProjectName, graph.Root, composePath, activeCompose, req.Build); upErr != nil {
			_ = SaveRecord(rec)
			st, _ := Sense(ctx, SenseRequest{WorktreeRoot: graph.Root, ProxyPort: req.ProxyPort})
			receipt.Health = st.Health
			receipt.RootCauses = st.Diagnosis.RootCauses
			receipt.Error = upErr.Error()
			return receipt, upErr
		}
		receipt.ActiveNodes = append(receipt.ActiveNodes, activeCompose...)
	}

	// 2. Execute OS-supervised native nodes in dependency order.
	activeNative := topoSortNodes(selectNativeNodesToStart(graph, modes, req.Only, len(activeCompose) > 0))
	for _, node := range activeNative {
		// Idempotent `up`: keep an already-alive supervised run of this node intact.
		if prev, ok := reusableNative[node.Name]; ok && prev.Cmd == node.Cmd {
			rec.NativeRuns = upsertNativeRun(rec.NativeRuns, prev)
			receipt.ActiveNodes = append(receipt.ActiveNodes, node.Name)
			continue
		}
		if prev, ok := findNativeRun(rec.NativeRuns, node.Name); ok && processAliveFn(prev.PID) {
			_ = StopNativeRuns(ctx, []NativeRunRecord{prev}, false)
		}
		allocPort := 0
		if ps := allocatedByNode[node.Name]; len(ps) > 0 {
			allocPort = ps[0]
		}
		runRec, spErr := SpawnNativeNode(ctx, graph, node, allocPort, allocatedByNode, portRemap, borrowedEndpoints, borrowedOrigPorts, matRes.ShieldRedirects)
		if spErr != nil {
			receipt.Error = spErr.Error()
			_ = SaveRecord(rec)
			return receipt, spErr
		}
		rec.NativeRuns = upsertNativeRun(rec.NativeRuns, runRec)
		receipt.ActiveNodes = append(receipt.ActiveNodes, node.Name)
	}

	if err := SaveRecord(rec); err != nil {
		receipt.Error = err.Error()
		return receipt, err
	}

	// 3. Wait for real TCP readiness on allocated ports when Wait=true.
	if req.Wait {
		waitPorts := make([]int, 0)
		for _, name := range receipt.ActiveNodes {
			waitPorts = append(waitPorts, allocatedByNode[name]...)
		}
		waitForPorts(ctx, waitPorts, req.WaitTimeout)
	}

	// 4. Re-sense ground truth and assemble compact receipt.
	st, senseErr := Sense(ctx, SenseRequest{WorktreeRoot: graph.Root, ProxyPort: req.ProxyPort})
	if senseErr == nil {
		receipt.Health = st.Health
		receipt.RootCauses = st.Diagnosis.RootCauses
		for _, n := range st.Nodes {
			if len(n.RawAddrs) > 0 {
				receipt.Endpoints[n.Name] = n.RawAddrs
			}
			if len(n.URLs) > 0 {
				receipt.URLs[n.Name] = n.URLs[0]
			}
		}
	}
	if len(portRemap) > 0 {
		receipt.RemappedPorts = portRemap
	}
	if len(receipt.Endpoints) == 0 {
		receipt.Endpoints = nil
	}
	if len(receipt.URLs) == 0 {
		receipt.URLs = nil
	}
	receipt.OK = receipt.Health == runtimecore.WorldHealthy || (len(receipt.RootCauses) == 0 && len(receipt.ActiveNodes) > 0)
	return receipt, nil
}

func applyAdHocNative(ctx context.Context, graph BerthGraph, req ApplyRequest, receipt ActionReceipt) (ActionReceipt, error) {
	name := strings.TrimSpace(req.AdHocName)
	if name == "" {
		name = "app"
	}
	rec, ok, _ := LoadRecord(graph.WorktreeID)
	if !ok || rec == nil {
		rec = &BerthRecord{
			WorktreeID:      graph.WorktreeID,
			Root:            graph.Root,
			Name:            graph.Name,
			Slug:            graph.Slug,
			Branch:          graph.Branch,
			PortAllocations: map[string][]int{},
		}
	}
	if rec.PortAllocations == nil {
		rec.PortAllocations = map[string][]int{}
	}
	if prev, exists := findNativeRun(rec.NativeRuns, name); exists && processAliveFn(prev.PID) {
		_ = StopNativeRuns(ctx, []NativeRunRecord{prev}, false)
	}
	selfProject := firstNonEmpty(rec.ComposeProject, "berth-"+graph.WorktreeID)
	usedPorts := collectOccupiedPorts(ctx, graph.WorktreeID, selfProject, nil)
	allocPort := 0
	portRemap := map[int]int{}
	if req.AdHocPort > 0 {
		p, err := AllocatePort(req.AdHocPort, usedPorts)
		if err != nil {
			receipt.Error = err.Error()
			return receipt, err
		}
		allocPort = p
		if p != req.AdHocPort {
			portRemap[req.AdHocPort] = p
		}
	}
	node := GraphNode{
		Name:      name,
		Kind:      NodeNative,
		Cmd:       req.AdHocCmd,
		Cwd:       graph.Root,
		Framework: detectFrameworkFromCmd(req.AdHocCmd),
	}
	if req.AdHocPort > 0 {
		node.Ports = []PortSpec{{HostPort: req.AdHocPort, Protocol: "tcp"}}
	}
	runRec, err := SpawnNativeNode(ctx, graph, node, allocPort, nil, portRemap, nil, nil, nil)
	if err != nil {
		receipt.Error = err.Error()
		return receipt, err
	}
	if allocPort > 0 {
		rec.PortAllocations[name] = []int{allocPort}
	}
	rec.NativeRuns = upsertNativeRun(rec.NativeRuns, runRec)
	_ = SaveRecord(rec)

	if req.Wait && allocPort > 0 {
		waitForPorts(ctx, []int{allocPort}, req.WaitTimeout)
	}
	receipt.OK = true
	receipt.ActiveNodes = []string{name}
	receipt.Health = runtimecore.WorldHealthy
	if allocPort > 0 {
		receipt.Endpoints[name] = []string{fmt.Sprintf("127.0.0.1:%d", allocPort)}
		if req.ProxyPort > 0 {
			receipt.URLs[name] = fmt.Sprintf("http://%s.%s.localhost:%d", sanitizeComposeIdent(name), graph.Slug, req.ProxyPort)
		}
	}
	if len(portRemap) > 0 {
		receipt.RemappedPorts = portRemap
	}
	return receipt, nil
}

func applyDown(ctx context.Context, graph BerthGraph, req ApplyRequest) (ActionReceipt, error) {
	receipt := ActionReceipt{
		OK:         true,
		Action:     ActionDown,
		WorktreeID: graph.WorktreeID,
		Root:       graph.Root,
		Slug:       graph.Slug,
		Health:     runtimecore.WorldIdle,
	}
	rec, hasRec, _ := LoadRecord(graph.WorktreeID)
	stopped, stopErr := stopBerthCompute(ctx, graph, rec, req.Force)
	if stopErr != nil {
		receipt.OK = false
		receipt.Error = stopErr.Error()
	}

	// 3. Clean up state/shield artifacts when force=true.
	if hasRec && rec != nil {
		if err := defaultMaterializer.Cleanup(ctx, rec, req.Force); err != nil {
			receipt.Notes = append(receipt.Notes, "state cleanup: "+err.Error())
		}
		_ = DeleteRecord(graph.WorktreeID)
	}
	sort.Strings(stopped)
	receipt.Stopped = stopped
	return receipt, nil
}

func stopBerthCompute(ctx context.Context, graph BerthGraph, rec *BerthRecord, force bool) ([]string, error) {
	var stopped []string
	var firstErr error
	// 1. Stop ONLY this berth's isolated Compose project (never sibling or foreign containers).
	if rec != nil && strings.TrimSpace(rec.ComposeProject) != "" {
		if _, err := composeDownFn(ctx, rec.ComposeProject, graph.Root, rec.ComposeFile, force); err != nil {
			firstErr = err
		} else {
			stopped = append(stopped, "compose:"+rec.ComposeProject)
		}
	}
	// 2. Stop ALL OS-supervised native runs owned by this berth (including ad-hoc runs).
	ownedMap := collectOwnedRuns(graph, rec)
	if len(ownedMap) > 0 {
		list := make([]NativeRunRecord, 0, len(ownedMap))
		for _, r := range ownedMap {
			list = append(list, r)
		}
		stopped = append(stopped, StopNativeRuns(ctx, list, force)...)
	}
	return stopped, firstErr
}

func applyCheckpoint(ctx context.Context, graph BerthGraph, req ApplyRequest) (ActionReceipt, error) {
	name := strings.TrimSpace(req.CheckpointName)
	if name == "" {
		name = "cp-" + time.Now().UTC().Format("20060102-150405")
	}
	rec, ok, _ := LoadRecord(graph.WorktreeID)
	if !ok || rec == nil {
		rec = &BerthRecord{WorktreeID: graph.WorktreeID, Root: graph.Root, Name: graph.Name, Slug: graph.Slug}
	}
	cp, err := defaultMaterializer.Checkpoint(ctx, graph, rec, name)
	if err != nil {
		return ActionReceipt{OK: false, Action: ActionCheckpoint, WorktreeID: graph.WorktreeID, Error: err.Error()}, err
	}
	rec.Checkpoints = append(rec.Checkpoints, cp)
	_ = SaveRecord(rec)
	return ActionReceipt{
		OK:         true,
		Action:     ActionCheckpoint,
		WorktreeID: graph.WorktreeID,
		Root:       graph.Root,
		Slug:       graph.Slug,
		Checkpoint: cp.Name,
		StateUnits: rec.StateUnits,
		Health:     runtimecore.WorldHealthy,
	}, nil
}

func applyReset(ctx context.Context, graph BerthGraph, req ApplyRequest) (ActionReceipt, error) {
	rec, ok, _ := LoadRecord(graph.WorktreeID)
	if !ok || rec == nil {
		err := fmt.Errorf("no active berth record for %s to reset", graph.WorktreeID)
		return ActionReceipt{OK: false, Action: ActionReset, WorktreeID: graph.WorktreeID, Error: err.Error()}, err
	}
	// Stop compute cleanly before rewinding state so databases are never hot-overwritten.
	_, _ = stopBerthCompute(ctx, graph, rec, false)
	units, err := defaultMaterializer.Reset(ctx, graph, rec, strings.TrimSpace(req.CheckpointName))
	if err != nil {
		return ActionReceipt{OK: false, Action: ActionReset, WorktreeID: graph.WorktreeID, Error: err.Error()}, err
	}
	rec.StateUnits = units
	_ = SaveRecord(rec)
	// Restart compute stack on top of rewound state.
	upReq := req
	upReq.Action = ActionUp
	upReq.NodeModes = rec.NodeModes
	receipt, upErr := applyUpOrFork(ctx, graph, upReq)
	receipt.Action = ActionReset
	receipt.Checkpoint = req.CheckpointName
	return receipt, upErr
}

// resolveNodeModes determines isolate / branch / borrow / ephemeral for every
// node in BerthGraph, supporting `--only web --borrow-deps` and explicit overrides.
func resolveNodeModes(
	ctx context.Context,
	graph BerthGraph,
	req ApplyRequest,
	parentRoot string,
) (modes map[string]NodeMode, borrowedEndpoints map[string]int, borrowedOrigPorts map[string]int, notes []string) {
	modes = make(map[string]NodeMode, len(graph.Nodes))
	borrowedEndpoints = map[string]int{}
	borrowedOrigPorts = map[string]int{}

	nodeByName := map[string]GraphNode{}
	for _, n := range graph.Nodes {
		nodeByName[n.Name] = n
	}

	// Compute selected set and transitive dependencies when req.Only is specified.
	onlySet := map[string]bool{}
	depSet := map[string]bool{}
	if len(req.Only) > 0 {
		for _, name := range req.Only {
			onlySet[strings.TrimSpace(name)] = true
		}
		var walk func(name string)
		walk = func(name string) {
			n, ok := nodeByName[name]
			if !ok {
				return
			}
			for _, dep := range n.DependsOn {
				if !onlySet[dep] && !depSet[dep] {
					depSet[dep] = true
					walk(dep)
				}
			}
		}
		for name := range onlySet {
			walk(name)
		}
	}

	// Probe parent worktree live endpoints if borrowing may occur.
	var parentState *BerthState
	wantParent := req.BorrowDeps
	if !wantParent {
		for _, m := range req.NodeModes {
			if m == ModeBorrow {
				wantParent = true
				break
			}
		}
	}
	if wantParent && strings.TrimSpace(parentRoot) != "" {
		if ps, err := Sense(ctx, SenseRequest{WorktreeRoot: parentRoot}); err == nil {
			parentState = &ps
		}
	}

	hasComposeNodes := false
	for _, n := range graph.Nodes {
		if n.Kind == NodeCompose {
			hasComposeNodes = true
			break
		}
	}

	for _, n := range graph.Nodes {
		// 1. Explicit per-node override always wins.
		if explicit, ok := req.NodeModes[n.Name]; ok && explicit != "" {
			modes[n.Name] = explicit
		} else if len(onlySet) > 0 {
			if onlySet[n.Name] {
				modes[n.Name] = defaultActiveMode(n, req.Ephemeral)
			} else if depSet[n.Name] && req.BorrowDeps {
				modes[n.Name] = ModeBorrow
			} else if depSet[n.Name] {
				modes[n.Name] = defaultActiveMode(n, req.Ephemeral)
			} else {
				modes[n.Name] = ModeObserve
			}
		} else if hasComposeNodes && graph.ManifestPath == "" && n.Kind == NodeNative && n.Optional {
			// Do not allocate phantom ports or register dead proxy routes for
			// optional package.json/Procfile scripts when Compose owns the stack.
			modes[n.Name] = ModeObserve
		} else {
			modes[n.Name] = defaultActiveMode(n, req.Ephemeral)
		}

		// Resolve live parent endpoint for ModeBorrow; fall back honestly if unavailable.
		if modes[n.Name] == ModeBorrow {
			parentPort := findLiveNodePort(parentState, n.Name)
			if parentPort > 0 {
				borrowedEndpoints[n.Name] = parentPort
				if len(n.Ports) > 0 {
					orig := n.Ports[0].ContainerPort
					if orig <= 0 {
						orig = n.Ports[0].HostPort
					}
					borrowedOrigPorts[n.Name] = orig
				}
			} else {
				fallback := defaultActiveMode(n, req.Ephemeral)
				modes[n.Name] = fallback
				notes = append(notes, fmt.Sprintf("borrow %q unavailable on parent worktree; fell back to %s", n.Name, fallback))
			}
		}
	}
	return modes, borrowedEndpoints, borrowedOrigPorts, notes
}

func defaultActiveMode(n GraphNode, ephemeral bool) NodeMode {
	if n.Stateful {
		if ephemeral {
			return ModeEphemeral
		}
		return ModeBranch
	}
	return ModeIsolate
}

func findLiveNodePort(st *BerthState, name string) int {
	if st == nil {
		return 0
	}
	for _, n := range st.Nodes {
		if n.Name == name && n.Ready && len(n.Ports) > 0 {
			return n.Ports[0]
		}
	}
	return 0
}

func filterNodesByKind(nodes []GraphNode, kind NodeKind, modes map[string]NodeMode) []string {
	var out []string
	for _, n := range nodes {
		if n.Kind != kind {
			continue
		}
		m := modes[n.Name]
		if m == ModeIsolate || m == ModeBranch || m == ModeEphemeral {
			out = append(out, n.Name)
		}
	}
	sort.Strings(out)
	return out
}

func selectNativeNodesToStart(graph BerthGraph, modes map[string]NodeMode, only []string, hasActiveCompose bool) []GraphNode {
	onlySet := map[string]bool{}
	for _, s := range only {
		onlySet[strings.TrimSpace(s)] = true
	}
	var out []GraphNode
	for _, n := range graph.Nodes {
		if n.Kind != NodeNative {
			continue
		}
		m := modes[n.Name]
		if m != ModeIsolate && m != ModeBranch && m != ModeEphemeral {
			continue
		}
		// When a repo has an active Compose stack and the user didn't explicitly
		// select a native node, start Compose cleanly rather than duplicating dev servers.
		if hasActiveCompose && len(onlySet) == 0 && graph.ManifestPath == "" {
			continue
		}
		out = append(out, n)
	}
	return out
}

func loadComposeSpecForVirt(ctx context.Context, root, relCompose string) ([]byte, error) {
	if raw, err := composeConfigRunner(ctx, root, relCompose); err == nil && len(raw) > 0 {
		return raw, nil
	}
	return os.ReadFile(filepath.Join(root, filepath.FromSlash(relCompose)))
}

func collectSelfPorts(ctx context.Context, selfProject string, prevRec *BerthRecord) map[int]bool {
	selfPorts := map[int]bool{}
	if prevRec != nil {
		for _, nr := range prevRec.NativeRuns {
			if nr.PID > 0 && processAliveFn(nr.PID) {
				for _, p := range nr.Ports {
					if p > 0 {
						selfPorts[p] = true
					}
				}
			}
		}
	}
	if strings.TrimSpace(selfProject) != "" {
		cCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		if listed, err := listContainersFn(cCtx); err == nil {
			for _, c := range listed {
				if c.ComposeProject == selfProject && isRunningState(c.State) {
					for _, p := range c.Ports {
						if p > 0 {
							selfPorts[p] = true
						}
					}
				}
			}
		}
		cancel()
	}
	return selfPorts
}

func collectOccupiedPorts(ctx context.Context, selfWorktreeID, selfProject string, selfPorts map[int]bool) map[int]bool {
	used := map[int]bool{}
	if raw, _, err := scanHostPortsFn(ctx); err == nil {
		for _, p := range state.FromListeningAll(raw) {
			if p.Port > 0 && !selfPorts[p.Port] {
				used[p.Port] = true
			}
		}
	}
	// Include published TCP & UDP ports from all other running Docker containers
	// so sibling/external UDP bindings (e.g. ZeroTier 9993/udp) are remapped cleanly.
	cCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	if listed, err := listContainersFn(cCtx); err == nil {
		for _, c := range listed {
			if !isRunningState(c.State) {
				continue
			}
			if selfProject != "" && c.ComposeProject == selfProject {
				continue
			}
			for _, p := range c.Ports {
				if p > 0 && !selfPorts[p] {
					used[p] = true
				}
			}
		}
	}
	cancel()
	if recs, err := ListRecords(); err == nil {
		for _, r := range recs {
			if r.WorktreeID == selfWorktreeID {
				continue
			}
			for _, ps := range r.PortAllocations {
				for _, p := range ps {
					if p > 0 && !selfPorts[p] {
						used[p] = true
					}
				}
			}
		}
	}
	return used
}

func topoSortNodes(nodes []GraphNode) []GraphNode {
	if len(nodes) <= 1 {
		return nodes
	}
	byName := make(map[string]GraphNode, len(nodes))
	for _, n := range nodes {
		byName[n.Name] = n
	}
	visited := map[string]bool{}
	visiting := map[string]bool{}
	var out []GraphNode
	var visit func(name string)
	visit = func(name string) {
		if visited[name] || visiting[name] {
			return
		}
		n, ok := byName[name]
		if !ok {
			return
		}
		visiting[name] = true
		for _, dep := range n.DependsOn {
			visit(dep)
		}
		visiting[name] = false
		visited[name] = true
		out = append(out, n)
	}
	for _, n := range nodes {
		visit(n.Name)
	}
	return out
}

func findNativeRun(list []NativeRunRecord, name string) (NativeRunRecord, bool) {
	for _, r := range list {
		if r.Name == name {
			return r, true
		}
	}
	return NativeRunRecord{}, false
}

func upsertNativeRun(list []NativeRunRecord, next NativeRunRecord) []NativeRunRecord {
	for i := range list {
		if list[i].Name == next.Name {
			list[i] = next
			return list
		}
	}
	return append(list, next)
}

func waitForPorts(ctx context.Context, portList []int, timeout time.Duration) {
	if len(portList) == 0 {
		return
	}
	deadline := time.Now().Add(timeout)
	pending := map[int]bool{}
	for _, p := range portList {
		if p > 0 {
			pending[p] = true
		}
	}
	for len(pending) > 0 && time.Now().Before(deadline) {
		if ctx.Err() != nil {
			return
		}
		for p := range pending {
			conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", p), 250*time.Millisecond)
			if err == nil {
				_ = conn.Close()
				delete(pending, p)
			}
		}
		if len(pending) == 0 {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(250 * time.Millisecond):
		}
	}
}
