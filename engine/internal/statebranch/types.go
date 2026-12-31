// Package statebranch implements horizontal, multi-worktree stateful middleware
// branching for option-berth.
//
// Design axes (orthogonal, composable, open):
//  1. Coordinated Worktree State Units: a worktree's `state:` resources
//     (databases, caches, queues, data dirs) fork, checkpoint, rewind, diff,
//     suspend, promote and destroy together under one worktree identity.
//  2. Storage CoW × Compute/Config Overlay × Binding × Master Safety:
//     built-in and external drivers share APFS/reflink CoW cloning, minimal
//     config delta overlays, conflict-free binding allocation, and fail-closed
//     master write guards (never cloning live hot PGDATA, never deleting
//     unmarked paths outside BERTH_HOME/branches/).
//  3. Full agent-native lifecycle: fork (from master or sibling worktree),
//     checkpoint, rewind, diff, suspend/wake, read-only promote export, destroy,
//     and gone-worktree prune.
//  4. Host resource governance: shared immutable golden base pool, open delta
//     budgets (0 = unlimited), and idle child-engine auto-suspend.
//  5. Open 5-primitive Provider Protocol (snapshot/fork/status/rewind/destroy)
//     supporting built-in drivers (`fs`, `redis`, `postgres`) and any external
//     `command` or `oberth-state-<driver>` executable over JSON stdin/stdout.
package statebranch

import (
	"time"

	"github.com/sheathedsharp/option-berth/engine/internal/groups"
)

// IsolationMode controls how a worktree interacts with a stateful resource.
type IsolationMode string

const (
	ModeBranch    IsolationMode = groups.StateModeBranch
	ModeEphemeral IsolationMode = groups.StateModeEphemeral
	ModeShared    IsolationMode = groups.StateModeShared
	ModeReadonly  IsolationMode = groups.StateModeReadonly
)

// ComputeMode controls whether a worktree runs a dedicated child engine, shares
// a logical namespace on the master engine, or holds filesystem state only.
type ComputeMode string

const (
	ComputeDedicated ComputeMode = groups.StateComputeDedicated
	ComputeShared    ComputeMode = groups.StateComputeShared
	ComputeNone      ComputeMode = groups.StateComputeNone
)

// StorageStrategy names the honest physical mechanism used to materialize a
// state branch. A regular byte copy is never reported as CoW.
type StorageStrategy string

const (
	StrategyAPFSClonefile   StorageStrategy = "apfs_clonefile"
	StrategyLinuxReflink    StorageStrategy = "linux_reflink"
	StrategyRegularCopy     StorageStrategy = "regular_copy"
	StrategyLogicalDB       StorageStrategy = "logical_db"
	StrategySharedReference StorageStrategy = "shared_reference"
	StrategyExternal        StorageStrategy = "external"
	StrategyNone            StorageStrategy = "none"
)

// BranchState is the live lifecycle state of one resource branch.
type BranchState string

const (
	StateNotCreated BranchState = "not_created"
	StateReady      BranchState = "ready"
	StateRunning    BranchState = "running"
	StateSuspended  BranchState = "suspended"
	StateStopped    BranchState = "stopped"
	StateBroken     BranchState = "broken"
)

// BudgetStatus reports delta usage against an optional resource budget.
type BudgetStatus string

const (
	BudgetUnlimited BudgetStatus = "unlimited"
	BudgetOK        BudgetStatus = "ok"
	BudgetWarning   BudgetStatus = "warning"
	BudgetExceeded  BudgetStatus = "exceeded"
)

// OwnerMarkerFile is placed inside every branch workspace created by
// option-berth. Destroy refuses to delete any directory missing this marker.
const OwnerMarkerFile = ".oberth-branch-owner.json"

// OwnerMarker proves a directory belongs to option-berth's branch store and
// never points at user source code or master middleware data.
type OwnerMarker struct {
	CheckoutID string    `json:"checkout_id,omitempty"`
	CreatedBy  string    `json:"created_by"`
	WorktreeID string    `json:"worktree_id"`
	Worktree   string    `json:"worktree"`
	Resource   string    `json:"resource,omitempty"`
	Driver     string    `json:"driver,omitempty"`
	CreatedAt  time.Time `json:"created_at"`
}

// Capabilities declares which optional axes a Provider supports.
type Capabilities struct {
	CoW         bool `json:"cow"`
	Checkpoint  bool `json:"checkpoint"`
	ConfigDelta bool `json:"config_delta"`
	Diff        bool `json:"diff"`
	Suspend     bool `json:"suspend"`
	Promote     bool `json:"promote"`
	SiblingFork bool `json:"sibling_fork"`
}

// CheckpointRecord describes one point-in-time CoW snapshot of a branch.
type CheckpointRecord struct {
	Name        string            `json:"name"`
	CreatedAt   time.Time         `json:"created_at"`
	Path        string            `json:"path,omitempty"`
	Strategy    StorageStrategy   `json:"storage_strategy,omitempty"`
	Bytes       int64             `json:"bytes,omitempty"`
	ConfigDelta map[string]string `json:"config_delta,omitempty"`
}

// BranchRecord is the durable, single-truth record of one branched resource
// inside a worktree's coordinated state unit.
type BranchRecord struct {
	WorktreeID       string             `json:"worktree_id"`
	WorktreeRoot     string             `json:"worktree_root"`
	Resource         string             `json:"resource"`
	Driver           string             `json:"driver"`
	Mode             IsolationMode      `json:"mode"`
	Compute          ComputeMode        `json:"compute"`
	State            BranchState        `json:"state"`
	StorageStrategy  StorageStrategy    `json:"storage_strategy"`
	BranchDir        string             `json:"branch_dir,omitempty"`
	DataDir          string             `json:"data_dir,omitempty"`
	ConfigPath       string             `json:"config_path,omitempty"`
	BaseSnapshotID   string             `json:"base_snapshot_id,omitempty"`
	BaseSnapshotDir  string             `json:"base_snapshot_dir,omitempty"`
	ForkedFrom       string             `json:"forked_from,omitempty"`
	Bindings         map[string]string  `json:"bindings,omitempty"`
	ConfigDelta      map[string]string  `json:"config_delta,omitempty"`
	PID              int                `json:"pid,omitempty"`
	ProcessStartedAt time.Time          `json:"process_started_at,omitzero"`
	Port             int                `json:"port,omitempty"`
	LogPath          string             `json:"log_path,omitempty"`
	DeltaBytes       int64              `json:"delta_bytes"`
	MaxDeltaBytes    int64              `json:"max_delta_bytes,omitempty"`
	BudgetStatus     BudgetStatus       `json:"budget_status"`
	IdleSuspend      string             `json:"idle_suspend,omitempty"`
	Checkpoints      []CheckpointRecord `json:"checkpoints,omitempty"`
	ProviderData     map[string]string  `json:"provider_data,omitempty"`
	Detail           string             `json:"detail,omitempty"`
	Hint             string             `json:"hint,omitempty"`
	CreatedAt        time.Time          `json:"created_at"`
	UpdatedAt        time.Time          `json:"updated_at"`
	LastActiveAt     time.Time          `json:"last_active_at"`
}

// UnitRecord is the coordinated state unit for one git worktree.
type UnitRecord struct {
	WorktreeID   string                  `json:"worktree_id"`
	WorktreeRoot string                  `json:"worktree_root"`
	ProjectName  string                  `json:"project_name,omitempty"`
	Exists       bool                    `json:"exists"`
	Branches     map[string]BranchRecord `json:"branches"`
	TotalDelta   int64                   `json:"total_delta_bytes"`
	CreatedAt    time.Time               `json:"created_at"`
	UpdatedAt    time.Time               `json:"updated_at"`
}

// ConfigChange records one minimal configuration key delta relative to master.
type ConfigChange struct {
	Key       string `json:"key"`
	BaseValue string `json:"base_value,omitempty"`
	NewValue  string `json:"new_value"`
	Kind      string `json:"kind"` // added | modified | unchanged
}

// FileChange records one changed file between a branch and its fork base.
type FileChange struct {
	Path      string `json:"path"`
	Kind      string `json:"kind"` // added | modified | removed
	BaseBytes int64  `json:"base_bytes,omitempty"`
	NewBytes  int64  `json:"new_bytes,omitempty"`
}

// StateDiff summarizes what mutated inside one branched resource since fork.
type StateDiff struct {
	Resource      string         `json:"resource"`
	Driver        string         `json:"driver"`
	Mode          IsolationMode  `json:"mode"`
	BaseRef       string         `json:"base_ref,omitempty"`
	DeltaBytes    int64          `json:"delta_bytes"`
	ConfigChanges []ConfigChange `json:"config_changes,omitempty"`
	FileChanges   []FileChange   `json:"file_changes,omitempty"`
	Summary       string         `json:"summary,omitempty"`
}

// PromoteExport is a strictly read-only export of a branch's minimal deltas
// for human review. Promoting never mutates master directly.
type PromoteExport struct {
	Resource    string         `json:"resource"`
	Driver      string         `json:"driver"`
	ReadOnly    bool           `json:"read_only"`
	ConfigPatch string         `json:"config_patch,omitempty"`
	Changes     []ConfigChange `json:"config_changes,omitempty"`
	FileChanges []FileChange   `json:"file_changes,omitempty"`
	ApplyHint   string         `json:"apply_hint,omitempty"`
}

// PruneItem describes one orphaned worktree branch or unreferenced golden base
// considered during prune.
type PruneItem struct {
	Kind         string `json:"kind"` // branch_unit | golden_base
	ID           string `json:"id"`
	WorktreeRoot string `json:"worktree_root,omitempty"`
	Path         string `json:"path"`
	ReclaimedB   int64  `json:"reclaimed_bytes"`
	Removed      bool   `json:"removed"`
	Error        string `json:"error,omitempty"`
}

// PruneReport summarizes a prune run (or --dry-run preview).
type PruneReport struct {
	DryRun          bool        `json:"dry_run"`
	Items           []PruneItem `json:"items"`
	ReclaimedBytes  int64       `json:"reclaimed_bytes"`
	RemovedUnits    int         `json:"removed_units"`
	RemovedBases    int         `json:"removed_bases"`
	ActiveUnitsKept int         `json:"active_units_kept"`
}

// SuspendIdleItem describes one branch suspended due to idle budget.
type SuspendIdleItem struct {
	WorktreeID string `json:"worktree_id"`
	Resource   string `json:"resource"`
	IdleFor    string `json:"idle_for"`
	Suspended  bool   `json:"suspended"`
	Error      string `json:"error,omitempty"`
}

// SuspendIdleReport summarizes an idle-governance pass.
type SuspendIdleReport struct {
	Items []SuspendIdleItem `json:"items"`
}
