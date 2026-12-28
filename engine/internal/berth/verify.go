package berth

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os/exec"
	"strings"
	"time"
)

// VerifyRequest configures one single-shot `berth_verify` proof pass.
type VerifyRequest struct {
	WorktreeRoot  string
	URLs          []string // Explicit HTTP URLs to probe (empty = auto-probe listening HTTP nodes)
	HTTPPath      string   // Optional path suffix for auto-derived HTTP probes (default "/")
	CheckGitClean bool     // Verify no unintended tracked Git modifications
	CheckSiblings bool     // Verify sibling berths remain intact
	ProxyPort     int
	Timeout       time.Duration
}

// ProbeOutcome records one HTTP or TCP probe result.
type ProbeOutcome struct {
	Target     string `json:"target"`
	OK         bool   `json:"ok"`
	StatusCode int    `json:"status_code,omitempty"`
	LatencyMs  int64  `json:"latency_ms"`
	Error      string `json:"error,omitempty"`
}

// VerifyReceipt is the compact closed-loop verification receipt returned by `berth_verify`.
type VerifyReceipt struct {
	OK              bool              `json:"ok"`
	WorktreeID      string            `json:"worktree_id"`
	Health          string            `json:"health"`
	Probes          []ProbeOutcome    `json:"probes,omitempty"`
	NodeErrors      map[string]string `json:"node_errors,omitempty"`
	GitDirtyTracked []string          `json:"git_dirty_tracked,omitempty"`
	SiblingAlerts   []string          `json:"sibling_alerts,omitempty"`
	Summary         string            `json:"summary"`
}

// Verify executes bounded HTTP/TCP probes, scans all berth nodes for errors,
// inspects tracked Git cleanliness, and verifies sibling berths remain intact
// in ONE transactional call.
func Verify(ctx context.Context, req VerifyRequest) (VerifyReceipt, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if req.Timeout <= 0 {
		req.Timeout = 10 * time.Second
	}
	st, err := Sense(ctx, SenseRequest{
		WorktreeRoot: req.WorktreeRoot,
		ProxyPort:    req.ProxyPort,
	})
	if err != nil {
		return VerifyReceipt{OK: false, Summary: err.Error()}, err
	}

	receipt := VerifyReceipt{
		OK:         true,
		WorktreeID: st.Worktree.ID,
		Health:     string(st.Health),
		NodeErrors: map[string]string{},
	}

	// 1. Collect any crashed/erroring nodes from Sense.
	for _, n := range st.Nodes {
		if n.Lifecycle == LifecycleCrashed || n.Lifecycle == LifecycleOOMKilled || n.Lifecycle == LifecycleCrashLoop {
			receipt.OK = false
			msg := string(n.Lifecycle)
			if n.FirstError != "" {
				msg += ": " + n.FirstError
			}
			receipt.NodeErrors[n.Name] = msg
		}
	}

	// 2. Build bounded HTTP/TCP probe targets.
	targets := append([]string(nil), req.URLs...)
	if len(targets) == 0 {
		suffix := strings.TrimSpace(req.HTTPPath)
		if suffix == "" {
			suffix = "/"
		}
		if !strings.HasPrefix(suffix, "/") {
			suffix = "/" + suffix
		}
		for _, n := range st.Nodes {
			if !n.Ready {
				continue
			}
			for _, p := range n.Ports {
				if isHTTPPort(p) {
					targets = append(targets, fmt.Sprintf("http://127.0.0.1:%d%s", p, suffix))
				} else {
					targets = append(targets, fmt.Sprintf("tcp://127.0.0.1:%d", p))
				}
			}
		}
	}

	client := &http.Client{
		Timeout: minDuration(req.Timeout, 4*time.Second),
		Transport: &http.Transport{
			Proxy: nil,
		},
	}
	for _, target := range targets {
		outcome := runSingleProbe(ctx, client, target)
		receipt.Probes = append(receipt.Probes, outcome)
		if !outcome.OK {
			receipt.OK = false
		}
	}

	// 3. Check Git tracked cleanliness (read-only).
	if req.CheckGitClean {
		dirty := readDirtyTrackedFiles(ctx, st.Worktree.Root)
		if len(dirty) > 0 {
			receipt.GitDirtyTracked = dirty
			receipt.OK = false
		}
	}

	// 4. Verify sibling berths have no crashed containers.
	if req.CheckSiblings {
		for _, sib := range st.SiblingNodes {
			if !isRunningState(sib.State) {
				receipt.SiblingAlerts = append(receipt.SiblingAlerts, fmt.Sprintf("sibling container %s is %s (%s)", sib.Container, sib.State, sib.Status))
				receipt.OK = false
			}
		}
	}

	if len(receipt.NodeErrors) == 0 {
		receipt.NodeErrors = nil
	}
	if receipt.OK {
		receipt.Summary = fmt.Sprintf("verified %d probe(s); health=%s; zero errors", len(receipt.Probes), receipt.Health)
	} else {
		var reasons []string
		if len(receipt.NodeErrors) > 0 {
			reasons = append(reasons, fmt.Sprintf("%d failed node(s)", len(receipt.NodeErrors)))
		}
		failedProbes := 0
		for _, p := range receipt.Probes {
			if !p.OK {
				failedProbes++
			}
		}
		if failedProbes > 0 {
			reasons = append(reasons, fmt.Sprintf("%d failed probe(s)", failedProbes))
		}
		if len(receipt.GitDirtyTracked) > 0 {
			reasons = append(reasons, fmt.Sprintf("%d dirty tracked file(s)", len(receipt.GitDirtyTracked)))
		}
		if len(receipt.SiblingAlerts) > 0 {
			reasons = append(reasons, fmt.Sprintf("%d sibling alert(s)", len(receipt.SiblingAlerts)))
		}
		receipt.Summary = "verify failed: " + strings.Join(reasons, ", ")
	}
	return receipt, nil
}

func runSingleProbe(ctx context.Context, client *http.Client, target string) ProbeOutcome {
	start := time.Now()
	if strings.HasPrefix(target, "tcp://") {
		addr := strings.TrimPrefix(target, "tcp://")
		host, port, err := net.SplitHostPort(addr)
		if err != nil || !isLoopbackHost(host) {
			return ProbeOutcome{Target: target, OK: false, Error: "refusing non-loopback TCP probe host"}
		}
		d := net.Dialer{Timeout: 2 * time.Second}
		conn, err := d.DialContext(ctx, "tcp", net.JoinHostPort(host, port))
		ms := time.Since(start).Milliseconds()
		if err != nil {
			return ProbeOutcome{Target: target, OK: false, LatencyMs: ms, Error: err.Error()}
		}
		_ = conn.Close()
		return ProbeOutcome{Target: target, OK: true, LatencyMs: ms}
	}
	parsed, err := url.Parse(target)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || !isLoopbackHost(parsed.Hostname()) {
		return ProbeOutcome{Target: target, OK: false, Error: "refusing non-loopback HTTP probe URL"}
	}
	safeURL := &url.URL{
		Scheme:   parsed.Scheme,
		Host:     parsed.Host,
		Path:     parsed.Path,
		RawQuery: parsed.RawQuery,
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, safeURL.String(), nil)
	if err != nil {
		return ProbeOutcome{Target: target, OK: false, Error: err.Error()}
	}
	resp, err := client.Do(req)
	ms := time.Since(start).Milliseconds()
	if err != nil {
		return ProbeOutcome{Target: target, OK: false, LatencyMs: ms, Error: err.Error()}
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	ok := resp.StatusCode >= 200 && resp.StatusCode < 500
	out := ProbeOutcome{Target: target, OK: ok, StatusCode: resp.StatusCode, LatencyMs: ms}
	if !ok {
		out.Error = fmt.Sprintf("HTTP %d", resp.StatusCode)
	}
	return out
}

func isLoopbackHost(host string) bool {
	h := strings.ToLower(strings.TrimSpace(host))
	if h == "127.0.0.1" || h == "localhost" || h == "::1" || strings.HasSuffix(h, ".localhost") {
		return true
	}
	if ip := net.ParseIP(h); ip != nil && ip.IsLoopback() {
		return true
	}
	return false
}

func readDirtyTrackedFiles(ctx context.Context, root string) []string {
	cmd := exec.CommandContext(ctx, "git", "--no-pager", "--no-optional-locks", "-C", root, "status", "--porcelain", "-uno")
	out, err := cmd.Output()
	if err != nil || len(out) == 0 {
		return nil
	}
	var dirty []string
	for _, line := range strings.Split(strings.TrimRight(string(out), "\n"), "\n") {
		if strings.TrimSpace(line) != "" {
			dirty = append(dirty, strings.TrimSpace(line))
		}
	}
	return dirty
}

func minDuration(a, b time.Duration) time.Duration {
	if a < b {
		return a
	}
	return b
}
