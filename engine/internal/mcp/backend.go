package mcp

import (
	"context"
	"errors"

	"github.com/sheathedsharp/option-berth/engine/internal/attn"
	"github.com/sheathedsharp/option-berth/engine/internal/groups"
	"github.com/sheathedsharp/option-berth/engine/internal/restartout"
	"github.com/sheathedsharp/option-berth/engine/internal/runtimecore"
	"github.com/sheathedsharp/option-berth/engine/internal/runtimesvc/rpc"
	"github.com/sheathedsharp/option-berth/engine/internal/state"
)

// Backend is the engine surface the MCP server calls. Phase 1 wires a real impl.
type Backend interface {
	Inspect(ctx context.Context, req InspectRequest) (InspectSnapshot, error)
	Worktrees(ctx context.Context, req WorktreesRequest) (WorktreesSnapshot, error)
	Logs(ctx context.Context, req LogsRequest) (LogsSnapshot, error)
	Up(ctx context.Context, req UpRequest, onProgress func(StartProgress)) (UpSnapshot, error)
	Restart(ctx context.Context, req RestartRequest, onProgress func(StartProgress)) (RestartSnapshot, error)
	Down(ctx context.Context, req DownRequest) (DownSnapshot, error)
	LiveNotes(worktreeRoot string) attn.LiveNotesDocument
	Subscribe(ctx context.Context, onChange func(WorktreeChange)) error
}

// CodedError is a stable oberth failure with an optional hint.
type CodedError struct {
	Code    string
	Message string
	Hint    string
}

func (e *CodedError) Error() string { return e.Message }

// ErrorEnvelope is the structured tool error body.
type ErrorEnvelope struct {
	Category string `json:"category"`
	Code     string `json:"code"`
	Message  string `json:"message"`
	Hint     string `json:"hint,omitempty"`
	NextTool string `json:"next_tool,omitempty"`
}

// InspectRequest scopes one inspect read.
type InspectRequest struct {
	WorktreeRoot string
	Services     []string
	Gone         bool
}

// InspectSnapshot is the inspect tool's source facts.
type InspectSnapshot struct {
	World              runtimecore.World
	Observation        *rpc.ObservationStatus
	AdHocRuns          []AdHocRun
	UnownedPorts       []UnownedPort
	ExternalContainers []ExternalContainer
	ComposeHazards     []groups.ComposeHazard
	PortConflicts      []PortConflict
	DeclaredCandidates []DeclaredCandidate
	Guidance           string
	ManifestMissing    bool
	WorktreeRoot       string
	Identity           string
	Branch             string
	Group              string
}

// ExternalContainer is a Docker Compose container (running, exited, restarting,
// etc.) attributed to this worktree or a sibling worktree of the same
// repository that is not owned by a managed oberth service run.
type ExternalContainer struct {
	Name           string `json:"name"`
	Image          string `json:"image,omitempty"`
	State          string `json:"state,omitempty"`
	Status         string `json:"status,omitempty"`
	Ports          []int  `json:"ports,omitempty"`
	ComposeService string `json:"compose_service,omitempty"`
	ComposeProject string `json:"compose_project,omitempty"`
	Scope          string `json:"scope"`
	WorkingDir     string `json:"working_dir,omitempty"`
}

// PortConflict describes a declared project port (for example, published by
// Docker Compose) currently held by another listener outside this worktree's
// running stack.
type PortConflict struct {
	Port            int    `json:"port"`
	Service         string `json:"service,omitempty"`
	Source          string `json:"source,omitempty"`
	HolderPID       int    `json:"holder_pid,omitempty"`
	HolderCmd       string `json:"holder_cmd,omitempty"`
	HolderScope     string `json:"holder_scope"`
	HolderWorktree  string `json:"holder_worktree,omitempty"`
	HolderContainer string `json:"holder_container,omitempty"`
}

// DeclaredCandidate is a runnable service declared in compose, package.json, or
// a Procfile before an oberth.yaml manifest exists.
type DeclaredCandidate struct {
	Name   string `json:"name"`
	Cmd    string `json:"cmd"`
	Port   int    `json:"port,omitempty"`
	Source string `json:"source,omitempty"`
}

// AdHocRun is a non-manifest run the inspect projection may surface.
type AdHocRun struct {
	Name      string `json:"name"`
	RunID     string `json:"run_id,omitempty"`
	Group     string `json:"group,omitempty"`
	PID       int    `json:"pid,omitempty"`
	Cmd       string `json:"cmd,omitempty"`
	Ports     []int  `json:"ports,omitempty"`
	StartedAt string `json:"started_at,omitempty"`
}

// UnownedPort is a listener this worktree does not own.
type UnownedPort struct {
	Port    int    `json:"port"`
	PID     int    `json:"pid,omitempty"`
	Command string `json:"command,omitempty"`
}

// WorktreesRequest lists known checkouts.
type WorktreesRequest struct {
	WorktreeDir string
	Gone        bool
}

// WorktreeEntry is one known checkout row.
type WorktreeEntry struct {
	Root               string              `json:"root"`
	Identity           string              `json:"identity,omitempty"`
	Group              string              `json:"group,omitempty"`
	Branch             string              `json:"branch,omitempty"`
	Exists             bool                `json:"exists"`
	ManifestPresent    *bool               `json:"manifest_present,omitempty"`
	LastSeen           string              `json:"last_seen,omitempty"`
	Status             string              `json:"status,omitempty"`
	RunningServices    *int                `json:"running_services,omitempty"`
	DeclaredServices   *int                `json:"declared_services,omitempty"`
	Ports              []int               `json:"ports,omitempty"`
	ExternalContainers []ExternalContainer `json:"external_containers,omitempty"`
	Health             string              `json:"health,omitempty"`
	OpenAlerts         *int                `json:"open_alerts,omitempty"`
}

// WorktreesSnapshot is worktrees list output.
type WorktreesSnapshot struct {
	StateInventoryError string          `json:"state_inventory_error,omitempty"`
	Worktrees           []WorktreeEntry `json:"worktrees"`
}

// LogsRequest selects a service log slice.
type LogsRequest struct {
	WorktreeRoot string
	Service      string
	Run          string
	Mode         string
	Lines        int
	MaxBytes     int
}

// LogMatch is one matched error line in first_error mode.
type LogMatch struct {
	Line int    `json:"line"`
	Text string `json:"text"`
}

// LogsSnapshot is bounded structured log output.
type LogsSnapshot struct {
	Service         string    `json:"service"`
	RunID           string    `json:"run_id,omitempty"`
	PID             int       `json:"pid,omitempty"`
	Status          string    `json:"status,omitempty"`
	ExitCode        *int      `json:"exit_code,omitempty"`
	Reason          string    `json:"reason,omitempty"`
	Mode            string    `json:"mode"`
	Source          string    `json:"source,omitempty"`
	LogOffset       *int64    `json:"log_offset,omitempty"`
	RunStartUnknown bool      `json:"run_start_unknown,omitempty"`
	FirstError      *LogMatch `json:"first_error,omitempty"`
	NoFirstError    bool      `json:"no_first_error,omitempty"`
	Lines           []string  `json:"lines"`
	Truncated       bool      `json:"truncated,omitempty"`
}

// UpRequest starts services.
type UpRequest struct {
	Blueprint        bool
	WorktreeRoot     string
	Services         []string
	NoDeps           bool
	Wait             bool
	WaitTimeout      string
	AllowOutsideHome bool
}

// UpSnapshot is the up tool result source.
type UpSnapshot struct {
	OK       bool              `json:"ok"`
	Worktree string            `json:"worktree"`
	Services []UpServiceResult `json:"services"`
	Started  []string          `json:"started"`
	Skipped  []string          `json:"skipped"`
	Errors   []string          `json:"errors"`
	Included []string          `json:"included,omitempty"`
	Next     string            `json:"next,omitempty"`
}

// UpServiceResult is one service row after up or restart.
type UpServiceResult struct {
	Name       string            `json:"name"`
	State      string            `json:"state,omitempty"`
	Ready      *bool             `json:"ready,omitempty"`
	PID        int               `json:"pid,omitempty"`
	RunID      string            `json:"run_id,omitempty"`
	Port       int               `json:"port,omitempty"`
	URL        string            `json:"url,omitempty"`
	Reason     string            `json:"reason,omitempty"`
	Error      string            `json:"error,omitempty"`
	Hint       string            `json:"hint,omitempty"`
	PortHolder *state.PortHolder `json:"port_holder,omitempty"`
	IncludedBy []string          `json:"included_by,omitempty"`
}

// RestartRequest restarts services or one run.
type RestartRequest struct {
	WorktreeRoot     string
	Services         []string
	All              bool
	RunID            string
	Force            bool
	Wait             bool
	WaitTimeout      string
	AllowOutsideHome bool
}

// RestartSnapshot is the restart tool result source.
type RestartSnapshot struct {
	OK          bool                 `json:"ok"`
	Worktree    string               `json:"worktree,omitempty"`
	Mode        string               `json:"mode,omitempty"`
	Stopped     *rpc.KillEnvelope    `json:"stopped,omitempty"`
	Services    []UpServiceResult    `json:"services,omitempty"`
	Started     []string             `json:"started,omitempty"`
	Skipped     []string             `json:"skipped,omitempty"`
	Errors      []string             `json:"errors,omitempty"`
	Warnings    []restartout.Warning `json:"warnings,omitempty"`
	Next        string               `json:"next,omitempty"`
	RestartedOf string               `json:"restarted_of,omitempty"`
	RunID       string               `json:"run_id,omitempty"`
	PID         int                  `json:"pid,omitempty"`
	LogPath     string               `json:"log_path,omitempty"`
	Error       string               `json:"error,omitempty"`
}

// DownRequest stops a worktree or identity.
type DownRequest struct {
	WorktreeRoot string
	Identity     string
	Force        bool
}

// DownSnapshot is the down tool result source.
type DownSnapshot struct {
	OK       bool               `json:"ok"`
	Worktree string             `json:"worktree,omitempty"`
	Identity string             `json:"identity,omitempty"`
	Affected []string           `json:"affected"`
	Released int                `json:"released,omitempty"`
	Results  []state.KillResult `json:"results"`
}

// StartProgress is one progress tick during up/restart.
type StartProgress struct {
	Progress float64
	Total    float64
	Message  string
}

// WorktreeChange is emitted when a subscribed worktree changes.
type WorktreeChange struct {
	Identity string
	Root     string
}

// ClassifyError maps engine errors into MCP structured failures.
func ClassifyError(err error) ErrorEnvelope {
	if err == nil {
		return ErrorEnvelope{Category: "fault", Code: "internal", Message: "nil error"}
	}
	var coded *CodedError
	if errors.As(err, &coded) {
		return envelopeForCode(coded.Code, coded.Message, coded.Hint)
	}
	var re *rpc.Error
	if errors.As(err, &re) {
		return envelopeForCode(re.Data.Code, firstNonEmpty(re.Data.Detail, re.Message), re.Data.Hint)
	}
	if errors.Is(err, context.Canceled) {
		return envelopeForCode("interrupted", "interrupted", "")
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return envelopeForCode("timeout", "timed out", "")
	}
	return envelopeForCode("internal", err.Error(), "")
}

func envelopeForCode(code, msg, hint string) ErrorEnvelope {
	category := categoryForCode(code)
	env := ErrorEnvelope{
		Category: category,
		Code:     code,
		Message:  msg,
		Hint:     hint,
	}
	env.NextTool = nextToolForCode(code)
	return env
}

func categoryForCode(code string) string {
	switch code {
	case "invalid_params", "not_found", "invalid_config", "ambiguous", "permission_denied", "invalid_selector", "outside_home", "conflict", "session_not_found":
		return "refusal"
	case "runtime_service_busy", "runtime_service_unavailable", "observation_empty", "observation_unrecognized", "observation_incomplete", "observation_blind", "observation_bind_denied", "interrupted", "timeout", "claim_conflict":
		return "condition"
	default:
		return "fault"
	}
}

func nextToolForCode(code string) string {
	switch code {
	case "not_found":
		return "oberth_inspect"
	case "port_occupied":
		return "oberth_inspect"
	case "crashed":
		return "oberth_logs"
	default:
		return ""
	}
}
