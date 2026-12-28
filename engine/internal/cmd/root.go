package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/sheathedsharp/option-berth/engine/internal/berth"
	"github.com/sheathedsharp/option-berth/engine/internal/buildinfo"
	"github.com/sheathedsharp/option-berth/engine/internal/display"
	"github.com/sheathedsharp/option-berth/engine/internal/groups"
	"github.com/sheathedsharp/option-berth/engine/internal/kernel"
	"github.com/sheathedsharp/option-berth/engine/internal/paths"
	"github.com/spf13/cobra"
)

const (
	commandGroupBerth      = "berth"
	commandGroupOperations = "operations"
	commandGroupAgents     = "agents"
)

var (
	flagJSON    bool
	flagProject string
	flagNoColor bool
)

type usageError struct{ err error }

func (e usageError) Error() string { return e.err.Error() }
func (e usageError) Unwrap() error { return e.err }

type exitCodeError struct {
	code int
	err  error
}

func (e exitCodeError) Error() string {
	if e.err == nil {
		return ""
	}
	return e.err.Error()
}
func (e exitCodeError) Unwrap() error { return e.err }

type hintError struct {
	Code    string `json:"code"`
	Message string `json:"error"`
	Hint    string `json:"hint,omitempty"`
}

func (e hintError) Error() string {
	if e.Hint != "" {
		return e.Message + " (" + e.Hint + ")"
	}
	return e.Message
}

func failHint(code, msg, hint string) error {
	return hintError{Code: code, Message: msg, Hint: hint}
}

var rootCmd = &cobra.Command{
	Use:   "oberth",
	Short: "Option-Berth v5 — Zero-config Worktree Berth Microkernel for parallel AI coding agents",
	Long: "Option-Berth v5 turns every Git worktree into a zero-config, isolated Berth:\n" +
		"  • Automatic conflict-free port remapping + built-in *.localhost HTTP/WS reverse proxy\n" +
		"  • CoW state branching (APFS/reflink SQLite shield, Docker volumes, Postgres/Redis)\n" +
		"  • Selective service borrowing (`oberth up --only web --borrow-deps`)\n" +
		"  • 3-primitive MCP server (`berth_sense`, `berth_apply`, `berth_verify`) + cross-worktree guard",
	SilenceUsage:  true,
	SilenceErrors: true,
	PersistentPreRunE: func(cmd *cobra.Command, _ []string) error {
		if flagNoColor || os.Getenv("NO_COLOR") != "" {
			display.NoColor = true
		}
		return checkRetiredEnv()
	},
	RunE: func(cmd *cobra.Command, args []string) error {
		return runSense(cmd, args)
	},
}

func init() {
	rootCmd.AddGroup(
		&cobra.Group{ID: commandGroupBerth, Title: "Berth Lifecycle:"},
		&cobra.Group{ID: commandGroupOperations, Title: "State & Kernel:"},
		&cobra.Group{ID: commandGroupAgents, Title: "Agents & Diagnostics:"},
	)
	rootCmd.PersistentFlags().BoolVar(&flagJSON, "json", false, "Output structured JSON")
	rootCmd.PersistentFlags().StringVarP(&flagProject, "project", "C", "", "Target worktree directory (defaults to current working directory)")
	rootCmd.PersistentFlags().BoolVar(&flagNoColor, "no-color", false, "Disable ANSI colors")
}

// Execute runs the root CLI and exits with stable process exit codes:
// 0 = success, 1 = runtime failure / failed check, 2 = invalid usage / retired env.
func Execute() {
	rootCmd.Version = buildinfo.Version
	err := rootCmd.Execute()
	if err == nil {
		return
	}
	code := 1
	var ue usageError
	var ec exitCodeError
	var he hintError
	switch {
	case errors.As(err, &ec):
		code = ec.code
	case errors.As(err, &ue):
		code = 2
	case strings.Contains(err.Error(), "unknown flag") || strings.Contains(err.Error(), "unknown command"):
		code = 2
	}
	if err.Error() != "" {
		if flagJSON {
			payload := map[string]any{"ok": false, "error": err.Error()}
			if errors.As(err, &he) {
				payload["code"] = he.Code
				payload["error"] = he.Message
				if he.Hint != "" {
					payload["hint"] = he.Hint
				}
			}
			enc := json.NewEncoder(os.Stderr)
			enc.SetEscapeHTML(false)
			_ = enc.Encode(payload)
		} else {
			fmt.Fprintln(os.Stderr, "error:", err.Error())
		}
	}
	os.Exit(code)
}

func checkRetiredEnv() error {
	if err := paths.RejectRetiredRuntimeServiceEnvironment(os.Getenv); err != nil {
		return exitCodeError{code: 2, err: err}
	}
	return nil
}

func resolveWorktreeRoot(flagVal string) (string, error) {
	dir := strings.TrimSpace(flagVal)
	if dir == "" {
		dir = strings.TrimSpace(flagProject)
	}
	if dir == "" {
		wd, err := os.Getwd()
		if err != nil {
			return "", err
		}
		dir = wd
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", usageError{fmt.Errorf("resolve worktree %q: %w", dir, err)}
	}
	return abs, nil
}

func nearestConfig(dir string) (*groups.Config, error) {
	cur := filepath.Clean(dir)
	for {
		for _, name := range append([]string{"berth.yaml"}, groups.ConfigNames()...) {
			cand := filepath.Join(cur, name)
			if info, err := os.Stat(cand); err == nil && !info.IsDir() {
				return groups.Load(cand)
			}
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	return nil, failHint("not_found", fmt.Sprintf("no oberth.yaml found at or above %s", dir), "add an optional oberth.yaml or run zero-config `oberth up`")
}

func printJSON(v any) error {
	return writeJSONTo(rootCmd.OutOrStdout(), v)
}

func writeJSONTo(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	return enc.Encode(v)
}

func shortPath(p string) string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return p
	}
	if p == home {
		return "~"
	}
	if strings.HasPrefix(p, home+string(filepath.Separator)) {
		return "~" + p[len(home):]
	}
	return p
}

// runViaKernelOrLocal routes through a live Berth Kernel when available (auto-starting
// on mutating actions unless BERTH_NO_KERNEL=1), falling back seamlessly to in-process
// execution inside restricted sandboxes.
func senseViaKernelOrLocal(ctx context.Context, req berth.SenseRequest) (berth.BerthState, error) {
	c := kernel.NewClient("")
	pCtx, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
	h, err := c.Health(pCtx)
	cancel()
	if err == nil && h.OK {
		if st, kErr := c.Sense(ctx, req); kErr == nil {
			return st, nil
		}
	}
	return berth.Sense(ctx, req)
}

func senseAllViaKernelOrLocal(ctx context.Context, baseDir string) (berth.SenseAllResult, error) {
	c := kernel.NewClient("")
	pCtx, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
	h, err := c.Health(pCtx)
	cancel()
	if err == nil && h.OK {
		if res, kErr := c.SenseAll(ctx, baseDir, h.ProxyPort); kErr == nil {
			return res, nil
		}
	}
	return berth.SenseAll(ctx, baseDir, 0)
}

func applyViaKernelOrLocal(ctx context.Context, req berth.ApplyRequest) (berth.ActionReceipt, error) {
	c := kernel.NewClient("")
	if !kernel.AutoStartDisabled() {
		if req.Action != berth.ActionDown {
			if h, err := c.EnsureRunning(ctx); err == nil && h.OK {
				return c.Apply(ctx, req)
			}
		} else {
			pCtx, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
			h, err := c.Health(pCtx)
			cancel()
			if err == nil && h.OK {
				return c.Apply(ctx, req)
			}
		}
	}
	return berth.Apply(ctx, req)
}

func verifyViaKernelOrLocal(ctx context.Context, req berth.VerifyRequest) (berth.VerifyReceipt, error) {
	c := kernel.NewClient("")
	pCtx, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
	h, err := c.Health(pCtx)
	cancel()
	if err == nil && h.OK {
		if res, kErr := c.Verify(ctx, req); kErr == nil {
			return res, nil
		}
	}
	return berth.Verify(ctx, req)
}
