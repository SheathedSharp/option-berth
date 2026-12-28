package kernel

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/sheathedsharp/option-berth/engine/internal/berth"
	"github.com/sheathedsharp/option-berth/engine/internal/paths"
)

// NoKernelEnv disables automatic kernel startup when set to "1" or "true".
const NoKernelEnv = "BERTH_NO_KERNEL"

// Client talks to the single-writer Berth Kernel over local IPC (newline-delimited JSON).
type Client struct {
	socketPath string
}

// NewClient creates a client bound to socketPath (defaults to paths.KernelSocket()).
func NewClient(socketPath string) *Client {
	if strings.TrimSpace(socketPath) == "" {
		socketPath = paths.KernelSocket()
	}
	return &Client{socketPath: socketPath}
}

// AutoStartDisabled reports whether BERTH_NO_KERNEL disables background kernel launch.
func AutoStartDisabled() bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv(NoKernelEnv)))
	return v == "1" || v == "true" || v == "yes"
}

// Health pings the running Berth Kernel.
func (c *Client) Health(ctx context.Context) (HealthStatus, error) {
	var out HealthStatus
	if err := c.call(ctx, "health", nil, &out); err != nil {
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
	if err := c.call(ctx, "sense", req, &out); err != nil {
		return berth.BerthState{}, err
	}
	return out, nil
}

func (c *Client) SenseAll(ctx context.Context, baseDir string, proxyPort int) (berth.SenseAllResult, error) {
	var out berth.SenseAllResult
	body := map[string]any{"base_dir": baseDir, "proxy_port": proxyPort}
	if err := c.call(ctx, "sense_all", body, &out); err != nil {
		return berth.SenseAllResult{}, err
	}
	return out, nil
}

func (c *Client) Apply(ctx context.Context, req berth.ApplyRequest) (berth.ActionReceipt, error) {
	var out berth.ActionReceipt
	if err := c.call(ctx, "apply", req, &out); err != nil {
		return berth.ActionReceipt{}, err
	}
	return out, nil
}

func (c *Client) Verify(ctx context.Context, req berth.VerifyRequest) (berth.VerifyReceipt, error) {
	var out berth.VerifyReceipt
	if err := c.call(ctx, "verify", req, &out); err != nil {
		return berth.VerifyReceipt{}, err
	}
	return out, nil
}

func (c *Client) Protected(ctx context.Context, activeRoot string) ([]berth.ProtectedTarget, error) {
	var out struct {
		Targets []berth.ProtectedTarget `json:"targets"`
	}
	if err := c.call(ctx, "protected", map[string]any{"active_root": activeRoot}, &out); err != nil {
		return nil, err
	}
	return out.Targets, nil
}

func (c *Client) Shutdown(ctx context.Context) error {
	var out map[string]any
	return c.call(ctx, "shutdown", nil, &out)
}

// StreamEvents subscribes to live kernel events over IPC until ctx cancels.
func (c *Client) StreamEvents(ctx context.Context, onEvent func(Event)) error {
	conn, err := dialIPC(ctx, c.socketPath)
	if err != nil {
		return err
	}
	defer conn.Close()
	go func() {
		<-ctx.Done()
		_ = conn.Close()
	}()

	reqBytes, _ := json.Marshal(rpcRequest{Method: "events"})
	reqBytes = append(reqBytes, '\n')
	if _, err := conn.Write(reqBytes); err != nil {
		return err
	}

	scanner := bufio.NewScanner(conn)
	scanner.Buffer(make([]byte, 0, 16*1024), 512*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var ev Event
		if err := json.Unmarshal([]byte(line), &ev); err == nil {
			onEvent(ev)
		}
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return scanner.Err()
}

func (c *Client) call(ctx context.Context, method string, params any, out any) error {
	if ctx == nil {
		ctx = context.Background()
	}
	conn, err := dialIPC(ctx, c.socketPath)
	if err != nil {
		return err
	}
	defer conn.Close()
	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	} else {
		_ = conn.SetDeadline(time.Now().Add(60 * time.Second))
	}

	var rawParams json.RawMessage
	if params != nil {
		b, err := json.Marshal(params)
		if err != nil {
			return err
		}
		rawParams = b
	}
	reqBytes, err := json.Marshal(rpcRequest{Method: method, Params: rawParams})
	if err != nil {
		return err
	}
	if _, err := conn.Write(append(reqBytes, '\n')); err != nil {
		return err
	}

	scanner := bufio.NewScanner(conn)
	scanner.Buffer(make([]byte, 0, 16*1024), 8<<20)
	if !scanner.Scan() {
		if sErr := scanner.Err(); sErr != nil {
			return sErr
		}
		return errors.New("berth kernel closed connection without response")
	}
	var resp struct {
		OK     bool            `json:"ok"`
		Result json.RawMessage `json:"result,omitempty"`
		Error  string          `json:"error,omitempty"`
	}
	if err := json.Unmarshal(scanner.Bytes(), &resp); err != nil {
		return err
	}
	if !resp.OK {
		if resp.Error != "" {
			return errors.New(resp.Error)
		}
		return fmt.Errorf("kernel %s failed", method)
	}
	if out != nil && len(resp.Result) > 0 {
		return json.Unmarshal(resp.Result, out)
	}
	return nil
}
