package statebranch

import (
	"context"
	"fmt"
	"os/exec"
	"strings"
	"sync"

	"github.com/sheathedsharp/option-berth/engine/internal/groups"
)

// SnapshotRequest asks a Provider to capture a clean, consistent golden base
// snapshot (or checkpoint) from master or from an existing branch.
type SnapshotRequest struct {
	WorktreeID   string               `json:"worktree_id"`
	WorktreeRoot string               `json:"worktree_root"`
	Resource     groups.StateResource `json:"resource"`
	ManifestDir  string               `json:"manifest_dir,omitempty"`
	TargetDir    string               `json:"target_dir"`
	Branch       *BranchRecord        `json:"branch,omitempty"`
	Label        string               `json:"label,omitempty"`
	RefreshBase  bool                 `json:"refresh_base,omitempty"`
}

// SnapshotResult describes the materialized snapshot.
type SnapshotResult struct {
	SnapshotID string          `json:"snapshot_id,omitempty"`
	Path       string          `json:"path"`
	Strategy   StorageStrategy `json:"storage_strategy"`
	Bytes      int64           `json:"bytes"`
	Detail     string          `json:"detail,omitempty"`
}

// ForkRequest asks a Provider to create or ensure a worktree-isolated state
// branch for Resource inside BranchDir.
type ForkRequest struct {
	WorktreeID      string               `json:"worktree_id"`
	WorktreeRoot    string               `json:"worktree_root"`
	Resource        groups.StateResource `json:"resource"`
	ManifestDir     string               `json:"manifest_dir,omitempty"`
	BranchDir       string               `json:"branch_dir"`
	BasePool        *BasePool            `json:"-"`
	BaseSnapshotID  string               `json:"base_snapshot_id,omitempty"`
	BaseSnapshotDir string               `json:"base_snapshot_dir,omitempty"`
	ForkedFrom      string               `json:"forked_from,omitempty"`
	Existing        *BranchRecord        `json:"existing,omitempty"`
	RefreshBase     bool                 `json:"refresh_base,omitempty"`
}

// ForkResult returns the updated BranchRecord produced by Fork.
type ForkResult struct {
	Record BranchRecord `json:"record"`
}

// StatusRequest asks a Provider to observe live runtime/disk status of a branch.
type StatusRequest struct {
	Resource    groups.StateResource `json:"resource"`
	ManifestDir string               `json:"manifest_dir,omitempty"`
	Record      BranchRecord         `json:"record"`
}

// StatusResult carries the refreshed live BranchRecord.
type StatusResult struct {
	Record BranchRecord `json:"record"`
}

// RewindRequest asks a Provider to roll a branch back to TargetPath (either a
// named checkpoint snapshot or the initial base snapshot) and TargetConfigDelta.
type RewindRequest struct {
	Resource          groups.StateResource `json:"resource"`
	ManifestDir       string               `json:"manifest_dir,omitempty"`
	Record            BranchRecord         `json:"record"`
	TargetName        string               `json:"target_name"`
	TargetPath        string               `json:"target_path"`
	TargetConfigDelta map[string]string    `json:"target_config_delta,omitempty"`
}

// RewindResult carries the restored BranchRecord.
type RewindResult struct {
	Record BranchRecord `json:"record"`
}

// DestroyRequest asks a Provider to stop any dedicated child process and tear
// down branch-owned state (never touching master data).
type DestroyRequest struct {
	Resource     groups.StateResource `json:"resource"`
	ManifestDir  string               `json:"manifest_dir,omitempty"`
	Record       BranchRecord         `json:"record"`
	BranchesRoot string               `json:"branches_root"`
}

// DestroyResult reports cleanup outcome.
type DestroyResult struct {
	Destroyed      bool   `json:"destroyed"`
	ReclaimedBytes int64  `json:"reclaimed_bytes,omitempty"`
	Detail         string `json:"detail,omitempty"`
}

// DiffRequest asks a Provider to inspect minimal deltas since fork.
type DiffRequest struct {
	Resource    groups.StateResource `json:"resource"`
	ManifestDir string               `json:"manifest_dir,omitempty"`
	Record      BranchRecord         `json:"record"`
}

// SuspendRequest / WakeRequest pause or resume dedicated compute while keeping
// CoW disk state intact.
type SuspendRequest struct {
	Resource    groups.StateResource `json:"resource"`
	ManifestDir string               `json:"manifest_dir,omitempty"`
	Record      BranchRecord         `json:"record"`
}

// PromoteRequest asks for a strictly read-only export of branch deltas.
type PromoteRequest struct {
	Resource    groups.StateResource `json:"resource"`
	ManifestDir string               `json:"manifest_dir,omitempty"`
	Record      BranchRecord         `json:"record"`
}

// Provider is the open 5-primitive contract shared by every built-in driver
// (`fs`, `redis`, `postgres`) and every external plugin (`command` or
// `oberth-state-<driver>`).
type Provider interface {
	Name() string
	Capabilities() Capabilities
	Snapshot(ctx context.Context, req SnapshotRequest) (SnapshotResult, error)
	Fork(ctx context.Context, req ForkRequest) (ForkResult, error)
	Status(ctx context.Context, req StatusRequest) (StatusResult, error)
	Rewind(ctx context.Context, req RewindRequest) (RewindResult, error)
	Destroy(ctx context.Context, req DestroyRequest) (DestroyResult, error)
}

// Differ is an optional provider capability for inspecting branch deltas.
type Differ interface {
	Diff(ctx context.Context, req DiffRequest) (StateDiff, error)
}

// Suspender is an optional provider capability for pausing/resuming dedicated
// child middleware compute without losing CoW data on disk.
type Suspender interface {
	Suspend(ctx context.Context, req SuspendRequest) (BranchRecord, error)
	Wake(ctx context.Context, req SuspendRequest) (BranchRecord, error)
}

// Promoter is an optional provider capability for read-only delta export.
type Promoter interface {
	Promote(ctx context.Context, req PromoteRequest) (PromoteExport, error)
}

// Registry resolves open driver names to built-in or external Providers.
type Registry struct {
	mu      sync.RWMutex
	drivers map[string]Provider
}

// NewRegistry builds a Registry populated with all built-in drivers.
func NewRegistry() *Registry {
	r := &Registry{drivers: make(map[string]Provider)}
	r.Register(NewFSDriver())
	r.Register(NewSQLiteDriver())
	r.Register(NewRedisDriver())
	r.Register(NewPostgresDriver())
	return r
}

// Register installs or replaces a driver by lowercase name.
func (r *Registry) Register(p Provider) {
	if p == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.drivers[strings.ToLower(strings.TrimSpace(p.Name()))] = p
}

// Resolve selects the Provider for a StateResource:
//  1. Explicit `provider.exec` on the resource -> ExecProvider.
//  2. Built-in / registered driver matching `resource.Driver`.
//  3. External executable `oberth-state-<driver>` discovered on PATH.
//
// No closed driver enum: any new middleware works immediately via (1) or (3).
func (r *Registry) Resolve(res groups.StateResource, manifestDir string) (Provider, error) {
	if res.Provider != nil && strings.TrimSpace(res.Provider.Exec) != "" {
		return NewExecProvider(res.Driver, res.Provider.Exec, res.Provider.Args, manifestDir), nil
	}
	name := strings.ToLower(strings.TrimSpace(res.Driver))
	if name == "" {
		return nil, fmt.Errorf("state resource %q has empty driver", res.Name)
	}
	r.mu.RLock()
	p, ok := r.drivers[name]
	r.mu.RUnlock()
	if ok {
		return p, nil
	}
	if name == "command" {
		return nil, fmt.Errorf("state resource %q uses driver \"command\" without provider.exec", res.Name)
	}
	if bin, err := exec.LookPath("oberth-state-" + name); err == nil {
		return NewExecProvider(name, bin, nil, manifestDir), nil
	}
	return nil, fmt.Errorf("unknown state driver %q for resource %q (built-in: fs, redis, postgres, command; or install `oberth-state-%s` on PATH)", res.Driver, res.Name, name)
}

// ListBuiltins returns the sorted names of registered in-process drivers.
func (r *Registry) ListBuiltins() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]string, 0, len(r.drivers))
	for name := range r.drivers {
		out = append(out, name)
	}
	return out
}
