package mcp_test

import (
	"context"
	"sync"
	"sync/atomic"

	"github.com/sheathedsharp/option-berth/engine/internal/attn"
	"github.com/sheathedsharp/option-berth/engine/internal/mcp"
	"github.com/sheathedsharp/option-berth/engine/internal/runtimecore"
)

type mockBackend struct {
	mu sync.Mutex

	inspectSnap mcp.InspectSnapshot
	inspectErr  error
	logsSnap    mcp.LogsSnapshot
	logsErr     error
	lastLogs    mcp.LogsRequest
	lastDown    mcp.DownRequest
	worktrees   mcp.WorktreesSnapshot
	liveNotes   attn.LiveNotesDocument

	lastUpProgNil      bool
	lastUpBlueprint    bool
	lastRestartProgNil bool
	liveNotesCalls     atomic.Int32

	upBlock      chan struct{}
	upCalls      atomic.Int32
	restartCalls atomic.Int32

	subMu     sync.Mutex
	subReady  chan struct{}
	subCancel context.CancelFunc
	subChange func(mcp.WorktreeChange)
}

func (m *mockBackend) Inspect(ctx context.Context, req mcp.InspectRequest) (mcp.InspectSnapshot, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.inspectErr != nil {
		return mcp.InspectSnapshot{}, m.inspectErr
	}
	s := m.inspectSnap
	if req.WorktreeRoot != "" {
		s.WorktreeRoot = req.WorktreeRoot
	}
	return s, nil
}

func (m *mockBackend) Worktrees(ctx context.Context, req mcp.WorktreesRequest) (mcp.WorktreesSnapshot, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.worktrees, nil
}

func (m *mockBackend) Logs(ctx context.Context, req mcp.LogsRequest) (mcp.LogsSnapshot, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.lastLogs = req
	if m.logsErr != nil {
		return mcp.LogsSnapshot{}, m.logsErr
	}
	s := m.logsSnap
	s.Service = req.Service
	s.Mode = req.Mode
	return s, nil
}

func (m *mockBackend) Up(ctx context.Context, req mcp.UpRequest, onProgress func(mcp.StartProgress)) (mcp.UpSnapshot, error) {
	m.upCalls.Add(1)
	m.mu.Lock()
	m.lastUpProgNil = onProgress == nil
	m.lastUpBlueprint = req.Blueprint
	m.mu.Unlock()
	if onProgress != nil {
		onProgress(mcp.StartProgress{Progress: 1, Total: 2, Message: "starting"})
		onProgress(mcp.StartProgress{Progress: 2, Total: 2, Message: "ready"})
	}
	if m.upBlock != nil {
		select {
		case <-ctx.Done():
			return mcp.UpSnapshot{}, ctx.Err()
		case <-m.upBlock:
		}
	}
	return mcp.UpSnapshot{OK: true, Worktree: req.WorktreeRoot, Started: req.Services}, nil
}

func (m *mockBackend) Restart(ctx context.Context, req mcp.RestartRequest, onProgress func(mcp.StartProgress)) (mcp.RestartSnapshot, error) {
	m.restartCalls.Add(1)
	m.mu.Lock()
	m.lastRestartProgNil = onProgress == nil
	m.mu.Unlock()
	if onProgress != nil {
		onProgress(mcp.StartProgress{Progress: 1, Total: 1, Message: "restarting"})
	}
	return mcp.RestartSnapshot{OK: true, Worktree: req.WorktreeRoot}, nil
}

func (m *mockBackend) Down(ctx context.Context, req mcp.DownRequest) (mcp.DownSnapshot, error) {
	m.mu.Lock()
	m.lastDown = req
	m.mu.Unlock()
	return mcp.DownSnapshot{OK: true, Worktree: req.WorktreeRoot, Identity: req.Identity}, nil
}

func (m *mockBackend) LiveNotes(worktreeRoot string) attn.LiveNotesDocument {
	m.liveNotesCalls.Add(1)
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.liveNotes
}

func (m *mockBackend) Subscribe(ctx context.Context, onChange func(mcp.WorktreeChange)) error {
	m.subMu.Lock()
	if m.subCancel != nil {
		m.subCancel()
	}
	subCtx, cancel := context.WithCancel(ctx)
	m.subCancel = cancel
	m.subChange = onChange
	ready := m.subReady
	m.subMu.Unlock()
	if ready != nil {
		select {
		case ready <- struct{}{}:
		default:
		}
	}
	<-subCtx.Done()
	return subCtx.Err()
}

func (m *mockBackend) emitChange(chg mcp.WorktreeChange) {
	m.subMu.Lock()
	fn := m.subChange
	m.subMu.Unlock()
	if fn != nil {
		fn(chg)
	}
}

func portPtr(n int) *int { return &n }

func sampleWorld(root, revision string) runtimecore.World {
	p := 3000
	return runtimecore.World{
		Schema: runtimecore.WorldSchema, Revision: revision, Coverage: runtimecore.CoverageObservable,
		Health:   runtimecore.WorldHealthy,
		Worktree: runtimecore.WorldIdentity{Root: root, Identity: "wt_sample"},
		Services: []runtimecore.ServiceRuntime{
			{Name: "api", State: runtimecore.ServiceReady, Ready: true, Running: true, PortActual: &p},
			{Name: "web", State: runtimecore.ServiceCrashed, Ready: false, Drifts: []runtimecore.Drift{{Kind: runtimecore.DriftServiceCrashed, Severity: runtimecore.SeverityHigh, Summary: "crashed"}}},
		},
	}
}
