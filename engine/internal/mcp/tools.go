package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/sheathedsharp/option-berth/engine/internal/attn"
	"github.com/sheathedsharp/option-berth/engine/internal/groups"
	"github.com/sheathedsharp/option-berth/engine/internal/runtimecore"
	"github.com/sheathedsharp/option-berth/engine/internal/state"
)

func (s *Server) handleToolsList() any {
	return listToolsResult(s.opts.ReadOnly)
}

func (s *Server) handleToolsCall(ctx context.Context, params CallToolParams) (CallToolResult, error) {
	if s.opts.Backend == nil {
		return toolErr(&CodedError{Code: "internal", Message: "backend not configured"}), nil
	}
	switch params.Name {
	case "oberth_inspect":
		return s.toolInspect(ctx, params)
	case "oberth_logs":
		return s.toolLogs(ctx, params)
	case "oberth_up":
		if s.opts.ReadOnly {
			return toolRefusal("invalid_params", "read-only server cannot run oberth_up")
		}
		return s.toolUp(ctx, params)
	case "oberth_restart":
		if s.opts.ReadOnly {
			return toolRefusal("invalid_params", "read-only server cannot run oberth_restart")
		}
		return s.toolRestart(ctx, params)
	case "oberth_down":
		if s.opts.ReadOnly {
			return toolRefusal("invalid_params", "read-only server cannot run oberth_down")
		}
		return s.toolDown(ctx, params)
	default:
		return toolRefusal("invalid_params", "unknown tool "+params.Name)
	}
}

func toolRefusal(code, msg string) (CallToolResult, error) {
	env := envelopeForCode(code, msg, "")
	body := map[string]any{"error": env}
	return CallToolResult{
		Content:           []ContentBlock{{Type: "text", Text: compactString(body)}},
		StructuredContent: body,
		IsError:           true,
	}, nil
}

func toolOK(body any) CallToolResult {
	return CallToolResult{
		Content:           []ContentBlock{{Type: "text", Text: compactString(body)}},
		StructuredContent: body,
	}
}

func toolErr(err error) CallToolResult {
	return toolErrFor("", err)
}

func toolErrFor(toolName string, err error) CallToolResult {
	env := ClassifyError(err)
	if env.NextTool != "" && env.NextTool == toolName {
		env.NextTool = ""
	}
	body := map[string]any{"error": env}
	return CallToolResult{
		Content:           []ContentBlock{{Type: "text", Text: compactString(body)}},
		StructuredContent: body,
		IsError:           true,
	}
}

func decodeArgs(raw json.RawMessage, dest any) error {
	if len(raw) == 0 {
		raw = []byte("{}")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	return dec.Decode(dest)
}

func validateWaitTimeout(raw string, wait bool) error {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 {
		return &CodedError{Code: "invalid_params", Message: "wait_timeout must be a positive duration"}
	}
	if !wait {
		return &CodedError{Code: "invalid_params", Message: "wait_timeout requires wait true"}
	}
	return nil
}

type inspectArgs struct {
	Scope         string   `json:"scope"`
	Worktree      string   `json:"worktree"`
	Services      []string `json:"services"`
	Detail        string   `json:"detail"`
	SinceRevision string   `json:"since_revision"`
	Gone          bool     `json:"gone"`
}

func (s *Server) toolInspect(ctx context.Context, params CallToolParams) (CallToolResult, error) {
	var args inspectArgs
	if err := decodeArgs(params.Arguments, &args); err != nil {
		return toolRefusal("invalid_params", err.Error())
	}
	scope := strings.TrimSpace(args.Scope)
	if scope == "" {
		scope = "worktree"
	}
	if scope != "worktree" && scope != "worktrees" {
		return toolRefusal("invalid_params", "scope must be 'worktree' or 'worktrees'")
	}
	detail := strings.TrimSpace(args.Detail)
	if detail == "" {
		detail = "compact"
	}
	if detail != "compact" && detail != "delta" && detail != "full" {
		return toolRefusal("invalid_params", "detail must be 'compact', 'delta', or 'full'")
	}
	if scope == "worktrees" {
		snap, err := s.opts.Backend.Worktrees(ctx, WorktreesRequest{
			WorktreeDir: s.defaultWorktreeHint(),
			Gone:        args.Gone,
		})
		if err != nil {
			return toolErrFor(params.Name, err), nil
		}
		trees := snap.Worktrees
		if trees == nil {
			trees = []WorktreeEntry{}
		}
		body := map[string]any{"scope": "worktrees", "worktrees": trees}
		if snap.StateInventoryError != "" {
			body["state_inventory_error"] = snap.StateInventoryError
		}
		s.reportToolUsage(ToolUsage{
			Tool:          "oberth_inspect",
			Scope:         "worktrees",
			ServicesCount: len(trees),
		})
		return toolOK(body), nil
	}
	root, err := s.resolveWorktree(ctx, args.Worktree)
	if err != nil {
		return toolErrFor(params.Name, err), nil
	}
	snap, err := s.opts.Backend.Inspect(ctx, InspectRequest{
		WorktreeRoot: root, Services: args.Services, Gone: args.Gone,
	})
	if err != nil {
		return toolErrFor(params.Name, err), nil
	}
	world := snap.World
	scopeKey := inspectScopeKey(root, args.Services)
	baselineRev, prevFP := s.inspect.baseline(scopeKey)
	effective := strings.TrimSpace(args.SinceRevision)
	if effective == "" && detail == "delta" {
		effective = baselineRev
	}
	notesDoc := s.opts.Backend.LiveNotes(root)
	if notesDoc.Focus != nil && len(notesDoc.Focus.Services) > 0 {
		runtimecore.AnnotateDiagnosisFocus(&world.Diagnosis, notesDoc.Focus.Services)
	}
	openNotes := len(notesDoc.Notes)
	alerts := s.collectAlerts(root, notesDoc)

	wtMeta := worktreeInfo(root, snap)
	if effective != "" && effective == world.Revision {
		body := map[string]any{
			"unchanged": true, "revision": world.Revision, "health": world.Health,
			"coverage": world.Coverage, "worktree": wtMeta, "open_notes": openNotes,
		}
		if len(alerts) > 0 {
			body["alerts"] = alerts
		}
		// Unchanged delta avoids re-emitting the full service projection.
		estAvoided := int64(len(world.Services)) * 320
		s.reportToolUsage(ToolUsage{
			Tool:            "oberth_inspect",
			Scope:           "worktree",
			WorktreeRoot:    root,
			Delta:           true,
			ServicesCount:   len(world.Services),
			AlertsDelivered: len(alerts),
			BytesSaved:      estAvoided,
		})
		return toolOK(body), nil
	}
	full := make([]projectedService, 0, len(world.Services))
	healthy := make([]healthyService, 0, len(world.Services))
	for _, svc := range world.Services {
		if detail == "full" || serviceNeedsFull(svc) {
			full = append(full, projectServiceFull(svc))
		} else {
			healthy = append(healthy, projectHealthy(svc))
		}
	}
	body := map[string]any{
		"revision": world.Revision, "health": world.Health, "coverage": world.Coverage,
		"worktree": wtMeta, "summary": worldSummary(world), "open_notes": openNotes,
		"services": full,
	}
	if len(healthy) > 0 && detail != "full" {
		body["healthy_services"] = healthy
	}
	if detail == "delta" {
		if changed := changedServices(prevFP, world); len(changed) > 0 {
			body["changed_services"] = changed
		}
	}
	if snap.Observation != nil {
		body["observation"] = snap.Observation
	}
	if len(world.BlueprintRuns) > 0 {
		body["blueprint_runs"] = world.BlueprintRuns
	}
	if len(snap.AdHocRuns) > 0 {
		body["ad_hoc_runs"] = snap.AdHocRuns
	}
	if len(snap.UnownedPorts) > 0 {
		body["unowned_ports"] = snap.UnownedPorts
	}
	if len(snap.ExternalContainers) > 0 {
		body["external_containers"] = snap.ExternalContainers
	}
	if len(snap.ComposeHazards) > 0 {
		body["compose_hazards"] = snap.ComposeHazards
	}
	if len(snap.PortConflicts) > 0 {
		body["port_conflicts"] = snap.PortConflicts
	}
	if len(snap.DeclaredCandidates) > 0 {
		body["declared_candidates"] = snap.DeclaredCandidates
	}
	if strings.TrimSpace(snap.Guidance) != "" {
		body["guidance"] = snap.Guidance
	}
	if len(world.Machine) > 0 {
		body["machine"] = world.Machine
	}
	if len(world.StateBranches) > 0 {
		body["state_branches"] = world.StateBranches
	}
	if hasDiagnosis(world) {
		body["diagnosis"] = world.Diagnosis
	}
	if len(alerts) > 0 {
		body["alerts"] = alerts
	}
	s.inspect.remember(scopeKey, world.Revision, world)
	var bytesSaved int64
	if detail != "full" && len(healthy) > 0 {
		// Healthy services are compressed to compact rows instead of full projections.
		bytesSaved = int64(len(healthy)) * 220
	}
	s.reportToolUsage(ToolUsage{
		Tool:            "oberth_inspect",
		Scope:           "worktree",
		WorktreeRoot:    root,
		Delta:           detail == "delta" && baselineRev != "",
		ServicesCount:   len(world.Services),
		RootCauses:      len(world.Diagnosis.RootCauses),
		ImpactedCount:   world.Diagnosis.ImpactedCount(),
		AlertsDelivered: len(alerts),
		BytesSaved:      bytesSaved,
	})
	return toolOK(body), nil
}

func worktreeInfo(root string, snap InspectSnapshot) map[string]any {
	wtRoot := snap.WorktreeRoot
	if wtRoot == "" {
		wtRoot = snap.World.Worktree.Root
	}
	if wtRoot == "" {
		wtRoot = root
	}
	identity := snap.Identity
	if identity == "" {
		identity = snap.World.Worktree.Identity
	}
	group := snap.Group
	if group == "" {
		group = snap.World.Worktree.Group
	}
	branch := snap.Branch
	if branch == "" {
		branch = snap.World.Worktree.Branch
	}
	out := map[string]any{
		"root":             wtRoot,
		"manifest_present": !snap.ManifestMissing,
	}
	if identity != "" {
		out["identity"] = identity
	}
	if group != "" {
		out["group"] = group
	}
	if branch != "" {
		out["branch"] = branch
	}
	return out
}

func hasDiagnosis(world runtimecore.World) bool {
	return world.Health != runtimecore.WorldHealthy ||
		!world.Diagnosis.Healthy ||
		len(world.Diagnosis.RootCauses) > 0 ||
		len(world.Diagnosis.Drifts) > 0 ||
		len(world.Diagnosis.Loops) > 0
}

type logsArgs struct {
	Service  string `json:"service"`
	Worktree string `json:"worktree"`
	Run      string `json:"run"`
	Mode     string `json:"mode"`
	Lines    int    `json:"lines"`
	MaxBytes int    `json:"max_bytes"`
}

func (s *Server) toolLogs(ctx context.Context, params CallToolParams) (CallToolResult, error) {
	var args logsArgs
	if err := decodeArgs(params.Arguments, &args); err != nil {
		return toolRefusal("invalid_params", err.Error())
	}
	if strings.TrimSpace(args.Service) == "" {
		return toolRefusal("invalid_params", "service is required")
	}
	run := strings.TrimSpace(args.Run)
	if run == "" {
		run = "current"
	}
	mode := strings.TrimSpace(args.Mode)
	if mode == "" {
		mode = "first_error"
	}
	if mode != "first_error" && mode != "tail" {
		return toolRefusal("invalid_params", "mode must be 'first_error' or 'tail'")
	}
	lines := args.Lines
	if lines == 0 {
		lines = 50
	}
	if lines < 1 {
		lines = 1
	}
	if lines > 200 {
		lines = 200
	}
	maxBytes := args.MaxBytes
	if maxBytes == 0 {
		maxBytes = 16384
	}
	if maxBytes < 256 {
		maxBytes = 256
	}
	if maxBytes > 65536 {
		maxBytes = 65536
	}
	root, err := s.resolveWorktree(ctx, args.Worktree)
	if err != nil {
		return toolErrFor(params.Name, err), nil
	}
	snap, err := s.opts.Backend.Logs(ctx, LogsRequest{
		WorktreeRoot: root, Service: args.Service, Run: run, Mode: mode, Lines: lines, MaxBytes: maxBytes,
	})
	if err != nil {
		return toolErrFor(params.Name, err), nil
	}
	outLines := snap.Lines
	if outLines == nil {
		outLines = []string{}
	}
	body := map[string]any{
		"worktree": root, "service": firstNonEmpty(snap.Service, args.Service),
		"run": run, "mode": firstNonEmpty(snap.Mode, mode),
		"lines": outLines, "truncated": snap.Truncated,
	}
	if snap.RunID != "" {
		body["run_id"] = snap.RunID
	}
	if snap.PID != 0 {
		body["pid"] = snap.PID
	}
	if snap.Status != "" {
		body["status"] = snap.Status
	}
	if snap.ExitCode != nil {
		body["exit_code"] = *snap.ExitCode
	}
	if snap.Reason != "" {
		body["reason"] = snap.Reason
	}
	if snap.Source != "" {
		body["source"] = snap.Source
	}
	if snap.LogOffset != nil {
		body["log_offset"] = *snap.LogOffset
	}
	if snap.RunStartUnknown {
		body["run_start_unknown"] = true
	}
	if snap.FirstError != nil {
		body["first_error"] = snap.FirstError
	}
	if snap.NoFirstError {
		body["no_first_error"] = true
	}
	alerts := s.collectAlerts(root, s.opts.Backend.LiveNotes(root))
	if len(alerts) > 0 {
		body["alerts"] = alerts
	}
	s.reportToolUsage(ToolUsage{
		Tool:            "oberth_logs",
		WorktreeRoot:    root,
		LogsMode:        firstNonEmpty(snap.Mode, mode),
		AlertsDelivered: len(alerts),
	})
	return toolOK(body), nil
}

type upArgs struct {
	Blueprint        bool     `json:"blueprint"`
	Worktree         string   `json:"worktree"`
	Services         []string `json:"services"`
	NoDeps           bool     `json:"no_deps"`
	Wait             *bool    `json:"wait"`
	WaitTimeout      string   `json:"wait_timeout"`
	AllowOutsideHome bool     `json:"allow_outside_home"`
}

func (s *Server) toolUp(ctx context.Context, params CallToolParams) (CallToolResult, error) {
	var args upArgs
	if err := decodeArgs(params.Arguments, &args); err != nil {
		return toolRefusal("invalid_params", err.Error())
	}
	wait := true
	if args.Wait != nil {
		wait = *args.Wait
	}
	if err := validateWaitTimeout(args.WaitTimeout, wait); err != nil {
		return toolErrFor(params.Name, err), nil
	}
	root, err := s.resolveWorktree(ctx, args.Worktree)
	if err != nil {
		return toolErrFor(params.Name, err), nil
	}
	progress := s.progressBridge(params.Meta)
	snap, err := s.opts.Backend.Up(ctx, UpRequest{
		WorktreeRoot: root, Services: args.Services, NoDeps: args.NoDeps, Blueprint: args.Blueprint,
		Wait: wait, WaitTimeout: args.WaitTimeout, AllowOutsideHome: args.AllowOutsideHome,
	}, progress)
	if err != nil {
		return toolErrFor(params.Name, err), nil
	}
	services := make([]UpServiceResult, len(snap.Services))
	for i, svc := range snap.Services {
		if svc.URL == "" && svc.Port > 0 {
			svc.URL = groups.URL(svc.Port)
		}
		services[i] = svc
	}
	body := map[string]any{
		"ok": snap.OK, "worktree": firstNonEmpty(snap.Worktree, root),
		"services": services,
		"started":  nonNilStrings(snap.Started),
		"skipped":  nonNilStrings(snap.Skipped),
		"errors":   nonNilStrings(snap.Errors),
	}
	if len(snap.Included) > 0 {
		body["included"] = snap.Included
	}
	if snap.Next != "" {
		body["next"] = snap.Next
	}
	alerts := s.collectAlerts(root, s.opts.Backend.LiveNotes(root))
	if len(alerts) > 0 {
		body["alerts"] = alerts
	}
	s.reportToolUsage(ToolUsage{
		Tool:            "oberth_up",
		WorktreeRoot:    firstNonEmpty(snap.Worktree, root),
		ServicesCount:   len(services),
		AlertsDelivered: len(alerts),
	})
	return toolOK(body), nil
}

type restartArgs struct {
	Worktree         string   `json:"worktree"`
	Services         []string `json:"services"`
	All              bool     `json:"all"`
	RunID            string   `json:"run_id"`
	Force            bool     `json:"force"`
	Wait             *bool    `json:"wait"`
	WaitTimeout      string   `json:"wait_timeout"`
	AllowOutsideHome bool     `json:"allow_outside_home"`
}

func (s *Server) toolRestart(ctx context.Context, params CallToolParams) (CallToolResult, error) {
	var args restartArgs
	if err := decodeArgs(params.Arguments, &args); err != nil {
		return toolRefusal("invalid_params", err.Error())
	}
	runID := strings.TrimSpace(args.RunID)
	if runID != "" {
		if len(args.Services) > 0 || args.All || (args.Wait != nil && *args.Wait) || strings.TrimSpace(args.WaitTimeout) != "" {
			return toolRefusal("invalid_params", "run_id cannot combine with services, all, or explicit wait")
		}
	}
	if args.All && len(args.Services) > 0 {
		return toolRefusal("invalid_params", "all cannot combine with services")
	}
	wait := true
	if args.Wait != nil {
		wait = *args.Wait
	}
	if runID != "" {
		wait = false
	}
	if err := validateWaitTimeout(args.WaitTimeout, wait); err != nil {
		return toolErrFor(params.Name, err), nil
	}
	root, err := s.resolveWorktree(ctx, args.Worktree)
	if err != nil {
		return toolErrFor(params.Name, err), nil
	}
	progress := s.progressBridge(params.Meta)
	snap, err := s.opts.Backend.Restart(ctx, RestartRequest{
		WorktreeRoot: root, Services: args.Services, All: args.All, RunID: runID,
		Force: args.Force, Wait: wait, WaitTimeout: args.WaitTimeout, AllowOutsideHome: args.AllowOutsideHome,
	}, progress)
	if err != nil {
		return toolErrFor(params.Name, err), nil
	}
	mode := snap.Mode
	if mode == "" {
		if runID != "" {
			mode = "run"
		} else {
			mode = "manifest"
		}
	}
	body := map[string]any{
		"ok":       snap.OK,
		"worktree": firstNonEmpty(snap.Worktree, root),
		"mode":     mode,
	}
	if snap.Stopped != nil {
		body["stopped"] = snap.Stopped
	}
	if len(snap.Services) > 0 {
		services := make([]UpServiceResult, len(snap.Services))
		for i, svc := range snap.Services {
			if svc.URL == "" && svc.Port > 0 {
				svc.URL = groups.URL(svc.Port)
			}
			services[i] = svc
		}
		body["services"] = services
	}
	if snap.Started != nil {
		body["started"] = snap.Started
	}
	if snap.Skipped != nil {
		body["skipped"] = snap.Skipped
	}
	if snap.Errors != nil {
		body["errors"] = snap.Errors
	}
	if len(snap.Warnings) > 0 {
		body["warnings"] = snap.Warnings
	}
	if snap.Next != "" {
		body["next"] = snap.Next
	}
	if snap.RestartedOf != "" {
		body["restarted_of"] = snap.RestartedOf
	}
	if snap.RunID != "" {
		body["run_id"] = snap.RunID
	}
	if snap.PID != 0 {
		body["pid"] = snap.PID
	}
	if snap.LogPath != "" {
		body["log_path"] = snap.LogPath
	}
	if snap.Error != "" {
		body["error"] = snap.Error
	}
	alerts := s.collectAlerts(root, s.opts.Backend.LiveNotes(root))
	if len(alerts) > 0 {
		body["alerts"] = alerts
	}
	s.reportToolUsage(ToolUsage{
		Tool:            "oberth_restart",
		WorktreeRoot:    firstNonEmpty(snap.Worktree, root),
		ServicesCount:   max(len(snap.Services), 1),
		AlertsDelivered: len(alerts),
	})
	return toolOK(body), nil
}

type downArgs struct {
	Worktree string `json:"worktree"`
	Identity string `json:"identity"`
	Force    bool   `json:"force"`
}

func (s *Server) toolDown(ctx context.Context, params CallToolParams) (CallToolResult, error) {
	var args downArgs
	if err := decodeArgs(params.Arguments, &args); err != nil {
		return toolRefusal("invalid_params", err.Error())
	}
	wt := strings.TrimSpace(args.Worktree)
	id := strings.TrimSpace(args.Identity)
	if wt != "" && id != "" {
		return toolRefusal("invalid_params", "worktree and identity are mutually exclusive")
	}
	root := ""
	if id == "" {
		var err error
		root, err = s.resolveWorktree(ctx, wt)
		if err != nil {
			return toolErrFor(params.Name, err), nil
		}
	}
	snap, err := s.opts.Backend.Down(ctx, DownRequest{WorktreeRoot: root, Identity: id, Force: args.Force})
	if err != nil {
		return toolErrFor(params.Name, err), nil
	}
	results := snap.Results
	if results == nil {
		results = []state.KillResult{}
	}
	body := map[string]any{
		"ok":       snap.OK,
		"affected": nonNilStrings(snap.Affected),
		"released": snap.Released,
		"results":  results,
	}
	if snap.Worktree != "" {
		body["worktree"] = snap.Worktree
	} else if root != "" {
		body["worktree"] = root
	}
	if snap.Identity != "" {
		body["identity"] = snap.Identity
	} else if id != "" {
		body["identity"] = id
	}
	alertRoot := snap.Worktree
	if alertRoot == "" {
		alertRoot = root
	}
	alerts := s.collectAlerts(alertRoot, s.opts.Backend.LiveNotes(alertRoot))
	if len(alerts) > 0 {
		body["alerts"] = alerts
	}
	s.reportToolUsage(ToolUsage{
		Tool:            "oberth_down",
		WorktreeRoot:    alertRoot,
		ServicesCount:   len(snap.Affected),
		AlertsDelivered: len(alerts),
	})
	return toolOK(body), nil
}

func (s *Server) defaultWorktreeHint() string {
	if p := strings.TrimSpace(s.opts.PinnedWorktree); p != "" {
		return p
	}
	roots := s.cachedRoots()
	if len(roots) == 1 && strings.TrimSpace(roots[0]) != "" {
		return strings.TrimSpace(roots[0])
	}
	return strings.TrimSpace(s.opts.DefaultWorktree)
}

func (s *Server) resolveWorktree(ctx context.Context, explicit string) (string, error) {
	trimmed := strings.TrimSpace(explicit)
	root, err := ResolveWorktree(trimmed, s.opts.PinnedWorktree, s.cachedRoots(), s.opts.DefaultWorktree)
	if err != nil {
		return "", err
	}
	if trimmed == "" || filepath.IsAbs(trimmed) {
		return root, nil
	}
	if info, statErr := os.Stat(root); statErr == nil && info.IsDir() {
		return root, nil
	}
	snap, wtErr := s.opts.Backend.Worktrees(ctx, WorktreesRequest{WorktreeDir: s.defaultWorktreeHint()})
	if wtErr != nil {
		return root, nil
	}
	matched, ok, matchErr := MatchKnownWorktree(trimmed, snap.Worktrees)
	if matchErr != nil {
		return "", matchErr
	}
	if ok {
		return matched, nil
	}
	return root, nil
}

func (s *Server) reportToolUsage(u ToolUsage) {
	if s.opts.OnToolCall != nil {
		s.opts.OnToolCall(u)
	}
}

func (s *Server) collectAlerts(root string, doc attn.LiveNotesDocument) []Alert {
	policy := attn.DefaultDeliveryPolicy()
	if s.opts.AlertPolicy != nil {
		policy = *s.opts.AlertPolicy
	}
	alerts, marks := s.alerts.collectWithPolicy(root, doc, policy)
	if len(marks) > 0 {
		if marker, ok := s.opts.Backend.(alertDeliveryMarker); ok {
			marker.MarkAlertsDelivered(root, marks)
		}
	}
	return alerts
}

func (s *Server) progressBridge(meta *CallToolMeta) func(StartProgress) {
	if meta == nil || meta.ProgressToken == nil {
		return nil
	}
	token := meta.ProgressToken
	return func(p StartProgress) {
		s.notifyProgress(token, p)
	}
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func nonNilStrings(in []string) []string {
	if in == nil {
		return []string{}
	}
	return in
}
