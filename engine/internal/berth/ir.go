// Package berth implements Option-Berth v5's canonical Runtime Graph IR,
// zero-config Topology Compiler, Compose virtualization engine, OS-supervised
// native execution, CoW state branching orchestration, and the 3 transactional
// primitives (Sense, Apply, Verify).
package berth

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"regexp"
	"strings"

	"github.com/sheathedsharp/option-berth/engine/internal/groups"
	"github.com/sheathedsharp/option-berth/engine/internal/runtimecore"
)

// StateSchema is the canonical v5 Berth state document version.
const StateSchema = "oberth.berth.state/v5"

// NodeKind classifies how a node in BerthGraph executes.
type NodeKind string

const (
	NodeCompose  NodeKind = "compose_service"
	NodeNative   NodeKind = "native_process"
	NodeExternal NodeKind = "external_container"
)

// NodeMode controls isolation vs sharing for one node in a worktree berth.
type NodeMode string

const (
	ModeIsolate   NodeMode = "isolate"   // Run an isolated instance for this worktree.
	ModeBranch    NodeMode = "branch"    // CoW-clone stateful data from parent/base, then isolate.
	ModeBorrow    NodeMode = "borrow"    // Wire directly to parent/primary worktree's live endpoint.
	ModeEphemeral NodeMode = "ephemeral" // Run a fresh empty isolated stateful instance.
	ModeObserve   NodeMode = "observe"   // Read-only observed node (not managed by this berth).
)

// NodeLifecycle names one node's current observed state.
type NodeLifecycle string

const (
	LifecycleReady        NodeLifecycle = "ready"
	LifecycleStarting     NodeLifecycle = "starting"
	LifecycleCrashed      NodeLifecycle = "crashed"
	LifecycleOOMKilled    NodeLifecycle = "oom_killed"
	LifecycleCrashLoop    NodeLifecycle = "crash_loop"
	LifecyclePortConflict NodeLifecycle = "port_conflict"
	LifecycleBorrowed     NodeLifecycle = "borrowed"
	LifecycleStopped      NodeLifecycle = "stopped"
	LifecycleUnobserved   NodeLifecycle = "unobserved"
)

// PortSpec is one declared or observed port mapping on a graph node.
type PortSpec struct {
	HostPort      int    `json:"host_port"`
	ContainerPort int    `json:"container_port,omitempty"`
	Protocol      string `json:"protocol,omitempty"`
	EnvVar        string `json:"env_var,omitempty"`
}

// VolumeMount describes a Compose volume or host bind mount on a service.
type VolumeMount struct {
	Type     string `json:"type"` // "volume" | "bind" | "tmpfs"
	Source   string `json:"source"`
	Target   string `json:"target"`
	ReadOnly bool   `json:"read_only,omitempty"`
}

// HealthSpec describes how Berth checks real readiness for a node.
type HealthSpec struct {
	HTTPPath string `json:"http_path,omitempty"`
	Command  string `json:"command,omitempty"`
	TCPPort  int    `json:"tcp_port,omitempty"`
}

// GraphNode is one service, container, or native process compiled into BerthGraph.
type GraphNode struct {
	Name          string            `json:"name"`
	Kind          NodeKind          `json:"kind"`
	Source        string            `json:"source,omitempty"`
	Cmd           string            `json:"cmd,omitempty"`
	Cwd           string            `json:"cwd,omitempty"`
	Image         string            `json:"image,omitempty"`
	ContainerName string            `json:"container_name,omitempty"`
	Framework     string            `json:"framework,omitempty"`
	Env           map[string]string `json:"env,omitempty"`
	Ports         []PortSpec        `json:"ports,omitempty"`
	DependsOn     []string          `json:"depends_on,omitempty"`
	Volumes       []VolumeMount     `json:"volumes,omitempty"`
	Health        *HealthSpec       `json:"health,omitempty"`
	Stateful      bool              `json:"stateful,omitempty"`
	StateDriver   string            `json:"state_driver,omitempty"` // "postgres" | "redis" | "sqlite" | "volume" | "fs"
	Optional      bool              `json:"optional,omitempty"`
}

// StateMount describes a stateful persistence surface discovered in a worktree
// (database engine, named Docker volume, SQLite file, or tracked mutable file).
type StateMount struct {
	Name         string   `json:"name"`
	Driver       string   `json:"driver"` // "postgres" | "redis" | "sqlite" | "volume" | "fs"
	Service      string   `json:"service,omitempty"`
	SourcePath   string   `json:"source_path,omitempty"`
	SourceURL    string   `json:"source_url,omitempty"`
	TargetPath   string   `json:"target_path,omitempty"`
	VolumeName   string   `json:"volume_name,omitempty"`
	TrackedByGit bool     `json:"tracked_by_git,omitempty"`
	DefaultMode  NodeMode `json:"default_mode"`
}

// StaticPortRef records a hardcoded localhost:<port> reference found in config
// or source files so Berth can surface unrewritable static coupling explicitly.
type StaticPortRef struct {
	File       string `json:"file"`
	Line       int    `json:"line"`
	Port       int    `json:"port"`
	Snippet    string `json:"snippet"`
	Rewritable bool   `json:"rewritable"`
}

// BerthGraph is the zero-config compiled topology of one Git worktree.
type BerthGraph struct {
	WorktreeID     string                 `json:"worktree_id"`
	Root           string                 `json:"root"`
	Name           string                 `json:"name"`
	Slug           string                 `json:"slug"`
	Branch         string                 `json:"branch,omitempty"`
	IsLinked       bool                   `json:"is_linked,omitempty"`
	ParentRoot     string                 `json:"parent_root,omitempty"`
	ParentID       string                 `json:"parent_id,omitempty"`
	ComposeFile    string                 `json:"compose_file,omitempty"`
	ManifestPath   string                 `json:"manifest_path,omitempty"`
	Sources        []string               `json:"sources,omitempty"`
	Nodes          []GraphNode            `json:"nodes"`
	StateMounts    []StateMount           `json:"state_mounts,omitempty"`
	StaticRefs     []StaticPortRef        `json:"static_refs,omitempty"`
	ComposeHazards []groups.ComposeHazard `json:"compose_hazards,omitempty"`
}

// WorktreeMeta identifies the worktree a BerthState describes.
type WorktreeMeta struct {
	ID              string `json:"id"`
	Root            string `json:"root"`
	Name            string `json:"name"`
	Slug            string `json:"slug"`
	Branch          string `json:"branch,omitempty"`
	IsLinked        bool   `json:"is_linked,omitempty"`
	ParentID        string `json:"parent_id,omitempty"`
	ParentRoot      string `json:"parent_root,omitempty"`
	ComposeFile     string `json:"compose_file,omitempty"`
	ManifestPresent bool   `json:"manifest_present"`
}

// NodeState is the live reduced runtime state of one BerthGraph node.
type NodeState struct {
	Name           string        `json:"name"`
	Kind           NodeKind      `json:"kind"`
	Mode           NodeMode      `json:"mode,omitempty"`
	Lifecycle      NodeLifecycle `json:"lifecycle"`
	Ready          bool          `json:"ready"`
	PID            int           `json:"pid,omitempty"`
	RunID          string        `json:"run_id,omitempty"`
	Container      string        `json:"container,omitempty"`
	ComposeProject string        `json:"compose_project,omitempty"`
	State          string        `json:"state,omitempty"`
	Status         string        `json:"status,omitempty"`
	Ports          []int         `json:"ports,omitempty"`
	UDPPorts       []int         `json:"udp_ports,omitempty"`
	RawAddrs       []string      `json:"raw_addrs,omitempty"`
	URLs           []string      `json:"urls,omitempty"`
	BorrowedFrom   string        `json:"borrowed_from,omitempty"`
	ExitCode       *int          `json:"exit_code,omitempty"`
	OOMKilled      bool          `json:"oom_killed,omitempty"`
	FirstError     string        `json:"first_error,omitempty"`
	CodeStale      bool          `json:"code_stale,omitempty"`
	StateStrategy  string        `json:"state_strategy,omitempty"`
}

// PortConflict describes a declared port currently held by another process or container.
type PortConflict struct {
	Port            int    `json:"port"`
	Service         string `json:"service,omitempty"`
	Source          string `json:"source,omitempty"`
	HolderPID       int    `json:"holder_pid,omitempty"`
	HolderCmd       string `json:"holder_cmd,omitempty"`
	HolderScope     string `json:"holder_scope"` // "this_berth" | "sibling_berth" | "external_host" | "external_container"
	HolderWorktree  string `json:"holder_worktree,omitempty"`
	HolderContainer string `json:"holder_container,omitempty"`
}

// StateUnitStatus summarizes one CoW state branch or shielded tracked DB file.
type StateUnitStatus struct {
	Name        string   `json:"name"`
	Driver      string   `json:"driver"`
	Mode        NodeMode `json:"mode"`
	Strategy    string   `json:"strategy,omitempty"` // "apfs_clonefile" | "linux_reflink" | "regular_copy" | "borrowed"
	Path        string   `json:"path,omitempty"`
	Volume      string   `json:"volume,omitempty"`
	Checkpoints []string `json:"checkpoints,omitempty"`
}

// BerthState is the single canonical runtime projection shared by MCP, CLI, SSE, and Hooks.
type BerthState struct {
	Schema         string                      `json:"schema"`
	Revision       string                      `json:"revision"`
	ObservedAt     string                      `json:"observed_at,omitempty"`
	Worktree       WorktreeMeta                `json:"worktree"`
	Coverage       string                      `json:"coverage"`
	Health         runtimecore.WorldHealth     `json:"health"`
	ProxyPort      int                         `json:"proxy_port,omitempty"`
	Nodes          []NodeState                 `json:"nodes"`
	SiblingNodes   []NodeState                 `json:"sibling_nodes,omitempty"`
	PortConflicts  []PortConflict              `json:"port_conflicts,omitempty"`
	StateUnits     []StateUnitStatus           `json:"state_units,omitempty"`
	ComposeHazards []groups.ComposeHazard      `json:"compose_hazards,omitempty"`
	StaticRefs     []StaticPortRef             `json:"static_refs,omitempty"`
	Diagnosis      runtimecore.CausalDiagnosis `json:"diagnosis"`
	Alerts         []string                    `json:"alerts,omitempty"`
}

// WorktreeSummary is one compact row returned by `berth_sense(all=true)`.
type WorktreeSummary struct {
	ID            string                  `json:"id"`
	Root          string                  `json:"root"`
	Name          string                  `json:"name"`
	Slug          string                  `json:"slug"`
	Branch        string                  `json:"branch,omitempty"`
	IsLinked      bool                    `json:"is_linked,omitempty"`
	Exists        bool                    `json:"exists"`
	Health        runtimecore.WorldHealth `json:"health"`
	RunningNodes  int                     `json:"running_nodes"`
	TotalNodes    int                     `json:"total_nodes"`
	Ports         []int                   `json:"ports,omitempty"`
	URLs          []string                `json:"urls,omitempty"`
	HasCompose    bool                    `json:"has_compose,omitempty"`
	HasManifest   bool                    `json:"has_manifest,omitempty"`
	ActiveProject string                  `json:"active_project,omitempty"`
}

// ComputeRevision hashes the deterministic runtime facts of BerthState
// (excluding wall-clock ObservedAt) into a stable 16-hex revision token.
func (s *BerthState) ComputeRevision() string {
	copyState := *s
	copyState.ObservedAt = ""
	copyState.Revision = ""
	raw, _ := json.Marshal(copyState)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:8])
}

var slugBadChars = regexp.MustCompile(`[^a-z0-9-]+`)

// MakeSlug turns a branch or worktree directory name into an RFC-1123 safe
// lowercase subdomain label suitable for `*.localhost` routing.
func MakeSlug(branch, dirBase string) string {
	src := strings.TrimSpace(branch)
	if src == "" || src == "HEAD" {
		src = strings.TrimSpace(dirBase)
	}
	src = strings.ToLower(src)
	src = strings.ReplaceAll(src, "/", "-")
	src = strings.ReplaceAll(src, "_", "-")
	src = slugBadChars.ReplaceAllString(src, "-")
	src = strings.Trim(src, "-")
	if src == "" {
		return "berth"
	}
	if len(src) > 40 {
		src = strings.TrimRight(src[:40], "-")
	}
	return src
}
