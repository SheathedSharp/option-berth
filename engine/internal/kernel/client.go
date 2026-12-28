package kernel

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/sheathedsharp/option-berth/engine/internal/berth"
	"github.com/sheathedsharp/option-berth/engine/internal/paths"
)

// NoKernelEnv disables automatic kernel startup when set to "1" or "true".
const NoKernelEnv = "BERTH_NO_KERNEL"

// Client talks to the single-writer Berth Kernel over local IPC.
type Client struct {
	socketPath string
	httpClient *http.Client
}

// NewClient creates a client bound to socketPath (defaults to paths.KernelSocket()).
func NewClient(socketPath string) *Client {
	if strings.TrimSpace(socketPath) == "" {
		socketPath = paths.KernelSocket()
	}
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dialIPC(ctx, socketPath)
		},
	}
	return &Client{
		socketPath: socketPath,
		httpClient: &http.Client{Transport: tr},
	}
}

// AutoStartDisabled reports whether BERTH_NO_KERNEL disables background kernel launch.
func AutoStartDisabled() bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv(NoKernelEnv)))
	return v == "1" || v == "true" || v == "yes"
}

// Health pings the running Berth Kernel.
func (c *Client) Health(ctx context.Context) (HealthStatus, error) {
	var out HealthStatus
	if err := c.doJSON(ctx, http.MethodGet, "/v5/health", nil, &out); err != nil {
		return HealthStatus{}, err
	}
	return out, nil
}

// EnsureRunning verifies a Berth Kernel is healthy, spawning `oberth kernel run`
// detached if needed (unless BERTH_NO_KERNEL=1).
func (c *Client) EnsureRunning(ctx context.Context) (HealthStatus, error) {
	hCtx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	st, err := c.Health(hCtx)
	cancel()
	if err == nil && st.OK {
		return st, nil
	}
	if AutoStartDisabled() {
		return HealthStatus{}, errors.New("berth kernel not running (BERTH_NO_KERNEL=1)")
	}
	exe, err := os.Executable()
	if err != nil {
		return HealthStatus{}, fmt.Errorf("locate oberth executable: %w", err)
	}
	cmd := exec.Command(exe, "kernel", "run")
	cmd.Env = append(os.Environ(), paths.KernelSocketEnv+"="+c.socketPath)
	cmd.Stdin = nil
	cmd.Stdout = nil
	cmd.Stderr = nil
	if err := cmd.Start(); err != nil {
		return HealthStatus{}, fmt.Errorf("launch berth kernel: %w", err)
	}
	_ = cmd.Process.Release()

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		pCtx, pCancel := context.WithTimeout(ctx, 250*time.Millisecond)
		st, err := c.Health(pCtx)
		pCancel()
		if err == nil && st.OK {
			return st, nil
		}
		select {
		case <-ctx.Done():
			return HealthStatus{}, ctx.Err()
		case <-time.After(80 * time.Millisecond):
		}
	}
	return HealthStatus{}, fmt.Errorf("berth kernel did not become healthy on %s within 3s", c.socketPath)
}

func (c *Client) Sense(ctx context.Context, req berth.SenseRequest) (berth.BerthState, error) {
	var out berth.BerthState
	if err := c.doJSON(ctx, http.MethodPost, "/v5/sense", req, &out); err != nil {
		return berth.BerthState{}, err
	}
	return out, nil
}

func (c *Client) SenseAll(ctx context.Context, baseDir string, proxyPort int) (berth.SenseAllResult, error) {
	var out berth.SenseAllResult
	body := map[string]any{"base_dir": baseDir, "proxy_port": proxyPort}
	if err := c.doJSON(ctx, http.MethodPost, "/v5/sense-all", body, &out); err != nil {
		return berth.SenseAllResult{}, err
	}
	return out, nil
}

func (c *Client) Apply(ctx context.Context, req berth.ApplyRequest) (berth.ActionReceipt, error) {
	var out berth.ActionReceipt
	if err := c.doJSON(ctx, http.MethodPost, "/v5/apply", req, &out); err != nil {
		return berth.ActionReceipt{}, err
	}
	return out, nil
}

func (c *Client) Verify(ctx context.Context, req berth.VerifyRequest) (berth.VerifyReceipt, error) {
	var out berth.VerifyReceipt
	if err := c.doJSON(ctx, http.MethodPost, "/v5/verify", req, &out); err != nil {
		return berth.VerifyReceipt{}, err
	}
	return out, nil
}

func (c *Client) Protected(ctx context.Context, activeRoot string) ([]berth.ProtectedTarget, error) {
	var out struct {
		Targets []berth.ProtectedTarget `json:"targets"`
	}
	path := "/v5/protected"
	if strings.TrimSpace(activeRoot) != "" {
		path += "?active_root=" + url.QueryEscape(activeRoot)
	}
	if err := c.doJSON(ctx, http.MethodGet, path, nil, &out); err != nil {
		return nil, err
	}
	return out.Targets, nil
}

func (c *Client) Shutdown(ctx context.Context) error {
	var out map[string]any
	return c.doJSON(ctx, http.MethodPost, "/v5/shutdown", nil, &out)
}

// StreamEvents subscribes to `GET /v5/events` and invokes onEvent until ctx cancels.
func (c *Client) StreamEvents(ctx context.Context, onEvent func(Event)) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://berth-kernel/v5/events", nil)
	if err != nil {
		return err
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("kernel events HTTP %d", resp.StatusCode)
	}
	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 0, 16*1024), 512*1024)
	for scanner.Scan() {
		line := scanner.Text()
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if payload == "" {
			continue
		}
		var ev Event
		if err := json.Unmarshal([]byte(payload), &ev); err == nil {
			onEvent(ev)
		}
	}
	return scanner.Err()
}

func (c *Client) doJSON(ctx context.Context, method, path string, in any, out any) error {
	var body io.Reader
	if in != nil {
		raw, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://berth-kernel"+path, body)
	if err != nil {
		return err
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	rawResp, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var errPayload struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(rawResp, &errPayload) == nil && errPayload.Error != "" {
			return errors.New(errPayload.Error)
		}
		return fmt.Errorf("kernel %s %s: HTTP %d: %s", method, path, resp.StatusCode, strings.TrimSpace(string(rawResp)))
	}
	if out != nil && len(rawResp) > 0 {
		return json.Unmarshal(rawResp, out)
	}
	return nil
}
