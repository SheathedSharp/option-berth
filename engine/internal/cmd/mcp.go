package cmd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/sheathedsharp/option-berth/engine/internal/buildinfo"
	"github.com/sheathedsharp/option-berth/engine/internal/groups"
	"github.com/sheathedsharp/option-berth/engine/internal/mcp"
	"github.com/spf13/cobra"
)

var (
	mcpWorktreeFlag    string
	mcpReadOnlyFlag    bool
	mcpPrintConfigFlag string
)

var mcpCmd = &cobra.Command{
	Use:     "mcp",
	Short:   "Serve option-berth over Model Context Protocol (stdio)",
	GroupID: commandGroupAgents,
	Hidden:  false,
	Long: "Start a stdio Model Context Protocol (MCP) server backed by the same runtime facts chain\n" +
		"as the CLI: five fixed O(1) tools (oberth_inspect, oberth_logs, oberth_up, oberth_restart,\n" +
		"oberth_down), read-only MCP resources with change notifications, and deduplicated\n" +
		"Attention alerts shared with hook delivery cursors. Diagnostics go to stderr only; stdout\n" +
		"carries newline-delimited JSON-RPC.\n\n" +
		"MCP owns the agent's daily inspect/log/up/restart/down loop. Setup, manifest editing,\n" +
		"destructive port takeover (`oberth up --replace`), ad-hoc `start`/`kill`, `doctor`,\n" +
		"`hooks`, and `attn config` stay on the CLI by design.\n\n" +
		"Use --print-config to print a reviewable client snippet without modifying disk.",
	Args: cobra.MaximumNArgs(1),
	RunE: mcpRun,
}

func init() {
	mcpCmd.Flags().StringVar(&mcpWorktreeFlag, "worktree", "",
		"Pin a default worktree root when callers omit the worktree parameter")
	mcpCmd.Flags().BoolVar(&mcpReadOnlyFlag, "read-only", false,
		"Expose only read-only tools (oberth_inspect, oberth_logs) and refuse mutations")
	mcpCmd.Flags().StringVar(&mcpPrintConfigFlag, "print-config", "",
		"Print reviewable MCP client config (generic, claude, codex, cursor) and exit")
	mcpCmd.Flags().Lookup("print-config").NoOptDefVal = "generic"
	rootCmd.AddCommand(mcpCmd)
}

func mcpRun(cmd *cobra.Command, args []string) error {
	printChanged := cmd.Flags().Changed("print-config")
	if !printChanged && len(args) > 0 {
		return usageError{fmt.Errorf("unexpected argument %q", args[0])}
	}

	pinned, err := resolveMCPWorktreePin(mcpWorktreeFlag)
	if err != nil {
		return err
	}

	if printChanged {
		target := strings.TrimSpace(mcpPrintConfigFlag)
		if len(args) == 1 {
			if target != "" && target != "generic" {
				return usageError{fmt.Errorf("unexpected argument %q", args[0])}
			}
			target = strings.TrimSpace(args[0])
		}
		bin := executableOrDefault()
		rendered, err := mcp.RenderClientConfig(target, bin, pinned, mcpReadOnlyFlag)
		if err != nil {
			return usageError{err}
		}
		_, err = fmt.Fprint(cmd.OutOrStdout(), rendered)
		return err
	}

	ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	policy := activeAttentionPolicy()
	srv := mcp.NewServer(mcp.Options{
		Backend:         newCmdMCPBackend(noRuntimeServiceFlag),
		PinnedWorktree:  pinned,
		DefaultWorktree: mcpDefaultWorktreeFromCWD(),
		ReadOnly:        mcpReadOnlyFlag,
		Version:         buildinfo.VersionValue(),
		ErrOut:          os.Stderr,
		AlertPolicy:     &policy,
		OnToolCall:      recordMCPToolUsage,
	})
	err = srv.Serve(ctx, os.Stdin, os.Stdout)
	if errors.Is(err, context.Canceled) {
		return context.Canceled
	}
	return err
}

func resolveMCPWorktreePin(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil
	}
	abs, err := filepath.Abs(filepath.Clean(trimmed))
	if err != nil {
		return "", usageError{fmt.Errorf("resolving --worktree %q: %w", raw, err)}
	}
	return abs, nil
}

func mcpDefaultWorktreeFromCWD() string {
	cwd, err := os.Getwd()
	if err != nil {
		return ""
	}
	clean := filepath.Clean(cwd)
	home, homeErr := os.UserHomeDir()
	cleanHome := ""
	if homeErr == nil {
		cleanHome = filepath.Clean(home)
	}
	for dir := clean; ; {
		parent := filepath.Dir(dir)
		if parent == dir {
			return ""
		}
		if cleanHome != "" && dir == cleanHome {
			return ""
		}
		for _, name := range groups.ConfigNames() {
			if st, err := os.Stat(filepath.Join(dir, name)); err == nil && st.Mode().IsRegular() {
				return dir
			}
		}
		dir = parent
	}
}

func executableOrDefault() string {
	exe, err := os.Executable()
	if err != nil || strings.TrimSpace(exe) == "" {
		return "oberth"
	}
	return filepath.Clean(exe)
}
