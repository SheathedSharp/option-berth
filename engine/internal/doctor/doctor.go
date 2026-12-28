package doctor

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/sheathedsharp/option-berth/engine/internal/agenthooks"
	"github.com/sheathedsharp/option-berth/engine/internal/berth"
	"github.com/sheathedsharp/option-berth/engine/internal/kernel"
	"github.com/sheathedsharp/option-berth/engine/internal/ports"
	"github.com/sheathedsharp/option-berth/engine/internal/statebranch"
)

// Status values for a single doctor check.
const (
	StatusOK   = "ok"
	StatusWarn = "warn"
	StatusFail = "fail"
)

// Check is one structured diagnostic result.
type Check struct {
	ID      string `json:"id"`
	Status  string `json:"status"`
	Summary string `json:"summary"`
	Detail  string `json:"detail,omitempty"`
	Hint    string `json:"hint,omitempty"`
}

// Report is the JSON contract for `oberth doctor --json`.
type Report struct {
	OK     bool    `json:"ok"`
	Checks []Check `json:"checks"`
}

// Options configures a doctor run.
type Options struct {
	WorktreeRoot string
	Only         []string
	SocketPath   string
}

var (
	probeListenersFn = ports.ProbeListenerObservation
	dockerInfoFn     = func(ctx context.Context) (string, error) {
		cCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		out, err := exec.CommandContext(cCtx, "docker", "info", "--format", "{{.ServerVersion}}").CombinedOutput()
		return strings.TrimSpace(string(out)), err
	}
)

// AllCheckIDs lists the built-in v5 diagnostic checks in deterministic order.
func AllCheckIDs() []string {
	return []string{
		"listener_observation",
		"kernel_reachable",
		"docker_engine",
		"cow_support",
		"hooks_wiring",
		"berths_health",
	}
}

// Run executes the selected diagnostic checks and returns a compact Report.
func Run(ctx context.Context, opts Options) Report {
	if ctx == nil {
		ctx = context.Background()
	}
	selected := map[string]bool{}
	explicit := len(opts.Only) > 0
	for _, raw := range opts.Only {
		for _, part := range strings.Split(raw, ",") {
			if id := strings.TrimSpace(part); id != "" {
				selected[id] = true
			}
		}
	}

	want := func(id string) bool {
		if !explicit {
			return true
		}
		return selected[id]
	}

	checks := make([]Check, 0)
	if want("listener_observation") {
		checks = append(checks, checkListenerObservation(ctx, opts.SocketPath))
	}
	if want("kernel_reachable") {
		checks = append(checks, checkKernelReachable(ctx, opts.SocketPath, explicit))
	}
	if want("docker_engine") {
		checks = append(checks, checkDockerEngine(ctx))
	}
	if want("cow_support") {
		checks = append(checks, checkCoWSupport())
	}
	if want("hooks_wiring") {
		checks = append(checks, checkHooksWiring(opts.WorktreeRoot))
	}
	if want("berths_health") {
		checks = append(checks, checkBerthsHealth())
	}

	ok := true
	for _, c := range checks {
		if c.Status == StatusFail {
			ok = false
			break
		}
	}
	return Report{OK: ok, Checks: checks}
}

func checkListenerObservation(ctx context.Context, socketPath string) Check {
	probe := probeListenersFn(ctx)
	kernelState := "stopped"
	c := kernel.NewClient(socketPath)
	hCtx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	if h, err := c.Health(hCtx); err == nil && h.OK {
		kernelState = "observable"
	}
	cancel()

	detail := fmt.Sprintf("cli: %s, kernel: %s", probe.State, kernelState)
	if probe.Source != "" {
		detail += fmt.Sprintf(" (source=%s)", probe.Source)
	}
	if probe.State == ports.ObservationObservable {
		return Check{
			ID:      "listener_observation",
			Status:  StatusOK,
			Summary: "host TCP listeners are observable",
			Detail:  detail,
		}
	}
	return Check{
		ID:      "listener_observation",
		Status:  StatusFail,
		Summary: fmt.Sprintf("host TCP listener observation is %s", probe.State),
		Detail:  detail,
		Hint:    probe.Hint,
	}
}

func checkKernelReachable(ctx context.Context, socketPath string, strict bool) Check {
	c := kernel.NewClient(socketPath)
	hCtx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	h, err := c.Health(hCtx)
	cancel()
	if err == nil && h.OK {
		return Check{
			ID:      "kernel_reachable",
			Status:  StatusOK,
			Summary: fmt.Sprintf("berth kernel running (pid=%d, proxy=:%d)", h.PID, h.ProxyPort),
			Detail:  fmt.Sprintf("socket=%s active_berths=%d routes=%d", h.Socket, h.ActiveBerths, len(h.Routes)),
		}
	}
	status := StatusWarn
	if strict {
		status = StatusFail
	}
	return Check{
		ID:      "kernel_reachable",
		Status:  status,
		Summary: "berth kernel is not running (auto-starts on first `oberth up`)",
		Detail:  fmt.Sprintf("socket=%s", socketPath),
		Hint:    "Run `oberth up` or `oberth kernel run` to start the Berth Kernel and *.localhost proxy.",
	}
}

func checkDockerEngine(ctx context.Context) Check {
	ver, err := dockerInfoFn(ctx)
	if err != nil {
		return Check{
			ID:      "docker_engine",
			Status:  StatusWarn,
			Summary: "Docker engine unavailable (native berths still work)",
			Detail:  err.Error(),
		}
	}
	return Check{
		ID:      "docker_engine",
		Status:  StatusOK,
		Summary: fmt.Sprintf("Docker engine reachable (server %s)", ver),
	}
}

func checkCoWSupport() Check {
	dir, err := os.MkdirTemp("", "oberth-cow-check-*")
	if err != nil {
		return Check{ID: "cow_support", Status: StatusWarn, Summary: "unable to probe CoW support", Detail: err.Error()}
	}
	defer os.RemoveAll(dir)
	src := filepath.Join(dir, "a.db")
	dst := filepath.Join(dir, "b.db")
	if err := os.WriteFile(src, []byte("probe"), 0o600); err != nil {
		return Check{ID: "cow_support", Status: StatusWarn, Summary: "unable to write CoW probe file", Detail: err.Error()}
	}
	rep, err := statebranch.CloneFile(src, dst)
	if err != nil {
		return Check{ID: "cow_support", Status: StatusWarn, Summary: "CoW clone probe failed", Detail: err.Error()}
	}
	return Check{
		ID:      "cow_support",
		Status:  StatusOK,
		Summary: fmt.Sprintf("filesystem state cloning ready (%s)", rep.Strategy),
		Detail:  string(rep.Strategy),
	}
}

func checkHooksWiring(worktreeRoot string) Check {
	home, _ := os.UserHomeDir()
	probes := agenthooks.ProbeAgents(home, worktreeRoot, "oberth")
	var wired []string
	for _, p := range probes {
		if p.HookConfiguredGlobal || p.HookConfiguredRepo {
			wired = append(wired, p.Agent.Slug())
		}
	}
	if len(wired) == 0 {
		return Check{
			ID:      "hooks_wiring",
			Status:  StatusWarn,
			Summary: "no coding-agent hooks configured yet",
			Hint:    "Run `oberth hooks install --agent detected --global` to wire PreToolUse/PostToolUse/Stop and MCP.",
		}
	}
	return Check{
		ID:      "hooks_wiring",
		Status:  StatusOK,
		Summary: fmt.Sprintf("hooks & MCP wired for: %s", strings.Join(wired, ", ")),
	}
}

func checkBerthsHealth() Check {
	recs, err := berth.ListRecords()
	if err != nil {
		return Check{ID: "berths_health", Status: StatusWarn, Summary: "could not read berth ledger", Detail: err.Error()}
	}
	return Check{
		ID:      "berths_health",
		Status:  StatusOK,
		Summary: fmt.Sprintf("%d active berth record(s)", len(recs)),
	}
}
