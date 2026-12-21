package statebranch

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
)

// ExecProvider adapts any external executable (shell script, Python, Go, Rust,
// Docker wrapper, Neon/Dolt CLI, ZFS helper) to the open 5-primitive Provider
// protocol.
//
// Wire contract:
//   - Invocation: `<exec> [args...] <primitive>`
//     where `<primitive>` is one of:
//     capabilities | snapshot | fork | status | rewind | destroy |
//     diff | suspend | wake | promote
//   - Stdin: JSON-encoded request struct (empty `{}` for `capabilities`).
//   - Stdout: JSON-encoded response struct matching the Go result type.
//   - Stderr: human/diagnostic text surfaced when exit code != 0.
type ExecProvider struct {
	driverName  string
	execPath    string
	extraArgs   []string
	manifestDir string
}

// NewExecProvider creates an ExecProvider resolving relative paths against manifestDir.
func NewExecProvider(driverName, execPath string, extraArgs []string, manifestDir string) *ExecProvider {
	resolved := strings.TrimSpace(execPath)
	if resolved != "" && !filepath.IsAbs(resolved) && strings.ContainsAny(resolved, `/\`) && manifestDir != "" {
		resolved = filepath.Join(manifestDir, filepath.FromSlash(resolved))
	}
	return &ExecProvider{
		driverName:  driverName,
		execPath:    resolved,
		extraArgs:   append([]string(nil), extraArgs...),
		manifestDir: manifestDir,
	}
}

func (p *ExecProvider) Name() string {
	if strings.TrimSpace(p.driverName) != "" {
		return p.driverName
	}
	return "command"
}

func (p *ExecProvider) Capabilities() Capabilities {
	var caps Capabilities
	if err := p.invoke(context.Background(), "capabilities", map[string]any{}, &caps); err != nil {
		// Conservative default when an external plugin omits the optional capabilities verb.
		return Capabilities{Checkpoint: true, Diff: true}
	}
	return caps
}

func (p *ExecProvider) Snapshot(ctx context.Context, req SnapshotRequest) (SnapshotResult, error) {
	var res SnapshotResult
	if err := p.invoke(ctx, "snapshot", req, &res); err != nil {
		return SnapshotResult{}, err
	}
	if res.Strategy == "" {
		res.Strategy = StrategyExternal
	}
	return res, nil
}

func (p *ExecProvider) Fork(ctx context.Context, req ForkRequest) (ForkResult, error) {
	var res ForkResult
	if err := p.invoke(ctx, "fork", req, &res); err != nil {
		return ForkResult{}, err
	}
	if res.Record.StorageStrategy == "" {
		res.Record.StorageStrategy = StrategyExternal
	}
	if res.Record.State == "" {
		res.Record.State = StateReady
	}
	return res, nil
}

func (p *ExecProvider) Status(ctx context.Context, req StatusRequest) (StatusResult, error) {
	var res StatusResult
	if err := p.invoke(ctx, "status", req, &res); err != nil {
		return StatusResult{}, err
	}
	return res, nil
}

func (p *ExecProvider) Rewind(ctx context.Context, req RewindRequest) (RewindResult, error) {
	var res RewindResult
	if err := p.invoke(ctx, "rewind", req, &res); err != nil {
		return RewindResult{}, err
	}
	return res, nil
}

func (p *ExecProvider) Destroy(ctx context.Context, req DestroyRequest) (DestroyResult, error) {
	var res DestroyResult
	if err := p.invoke(ctx, "destroy", req, &res); err != nil {
		return DestroyResult{}, err
	}
	return res, nil
}

func (p *ExecProvider) Diff(ctx context.Context, req DiffRequest) (StateDiff, error) {
	var res StateDiff
	if err := p.invoke(ctx, "diff", req, &res); err != nil {
		return StateDiff{}, err
	}
	return res, nil
}

func (p *ExecProvider) Suspend(ctx context.Context, req SuspendRequest) (BranchRecord, error) {
	var res BranchRecord
	if err := p.invoke(ctx, "suspend", req, &res); err != nil {
		return BranchRecord{}, err
	}
	if res.State == "" {
		res.State = StateSuspended
	}
	return res, nil
}

func (p *ExecProvider) Wake(ctx context.Context, req SuspendRequest) (BranchRecord, error) {
	var res BranchRecord
	if err := p.invoke(ctx, "wake", req, &res); err != nil {
		return BranchRecord{}, err
	}
	if res.State == "" {
		res.State = StateRunning
	}
	return res, nil
}

func (p *ExecProvider) Promote(ctx context.Context, req PromoteRequest) (PromoteExport, error) {
	var res PromoteExport
	if err := p.invoke(ctx, "promote", req, &res); err != nil {
		return PromoteExport{}, err
	}
	res.ReadOnly = true
	return res, nil
}

func (p *ExecProvider) invoke(ctx context.Context, primitive string, input any, out any) error {
	payload, err := json.Marshal(input)
	if err != nil {
		return fmt.Errorf("provider %s %s: marshal request: %w", p.execPath, primitive, err)
	}
	args := make([]string, 0, len(p.extraArgs)+1)
	args = append(args, p.extraArgs...)
	args = append(args, primitive)

	cmd := exec.CommandContext(ctx, p.execPath, args...)
	if p.manifestDir != "" {
		cmd.Dir = p.manifestDir
	}
	cmd.Stdin = bytes.NewReader(payload)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		diag := strings.TrimSpace(stderr.String())
		if diag != "" {
			return fmt.Errorf("state provider %q %s failed: %w (%s)", p.execPath, primitive, err, diag)
		}
		return fmt.Errorf("state provider %q %s failed: %w", p.execPath, primitive, err)
	}
	raw := bytes.TrimSpace(stdout.Bytes())
	if len(raw) == 0 {
		return nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("state provider %q %s returned invalid JSON: %w (output: %q)", p.execPath, primitive, err, string(raw))
	}
	return nil
}
