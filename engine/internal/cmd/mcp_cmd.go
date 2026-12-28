package cmd

import (
	"fmt"
	"os"

	"github.com/sheathedsharp/option-berth/engine/internal/buildinfo"
	"github.com/sheathedsharp/option-berth/engine/internal/mcp"
	"github.com/spf13/cobra"
)

var (
	mcpWorktreeFlag    string
	mcpReadOnlyFlag    bool
	mcpPrintConfigFlag string
	mcpCfgTargetFlag   string
	mcpCfgBinaryFlag   string
)

var mcpCmd = &cobra.Command{
	Use:     "mcp",
	Short:   "Serve the 3-primitive Option-Berth v5 MCP server over stdio (berth_sense, berth_apply, berth_verify)",
	GroupID: commandGroupAgents,
	Args:    cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		if cmd.Flags().Changed("print-config") {
			bin, _ := os.Executable()
			if bin == "" {
				bin = "oberth"
			}
			out, err := mcp.RenderClientConfig(mcpPrintConfigFlag, bin, mcpWorktreeFlag, mcpReadOnlyFlag)
			if err != nil {
				return usageError{err}
			}
			fmt.Fprint(cmd.OutOrStdout(), out)
			return nil
		}
		defaultWT, _ := os.Getwd()
		srv := mcp.NewServer(mcp.Options{
			Backend:         mcp.NewKernelBackend(""),
			PinnedWorktree:  mcpWorktreeFlag,
			DefaultWorktree: defaultWT,
			ReadOnly:        mcpReadOnlyFlag,
			Version:         buildinfo.Version,
			ErrOut:          cmd.ErrOrStderr(),
		})
		return srv.Serve(cmd.Context(), cmd.InOrStdin(), cmd.OutOrStdout())
	},
}

var mcpConfigCmd = &cobra.Command{
	Use:   "config",
	Short: "Print MCP client config snippet for Claude, Codex, Cursor, or generic MCP hosts",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		bin := mcpCfgBinaryFlag
		if bin == "" {
			bin = "oberth"
		}
		out, err := mcp.RenderClientConfig(mcpCfgTargetFlag, bin, mcpWorktreeFlag, mcpReadOnlyFlag)
		if err != nil {
			return usageError{err}
		}
		fmt.Fprint(cmd.OutOrStdout(), out)
		return nil
	},
}

func init() {
	mcpCmd.PersistentFlags().StringVar(&mcpWorktreeFlag, "worktree", "", "Pin MCP server to a default worktree path")
	mcpCmd.PersistentFlags().BoolVar(&mcpReadOnlyFlag, "read-only", false, "Expose only read-only tools (berth_sense, berth_verify)")
	mcpCmd.Flags().StringVar(&mcpPrintConfigFlag, "print-config", "", "Print reviewable MCP client config snippet (generic, claude, codex, cursor) and exit")
	mcpCmd.Flags().Lookup("print-config").NoOptDefVal = "generic"
	mcpConfigCmd.Flags().StringVar(&mcpCfgTargetFlag, "target", "generic", "Target client: generic, claude, codex, cursor")
	mcpConfigCmd.Flags().StringVar(&mcpCfgBinaryFlag, "binary", "oberth", "Binary path to emit in client config")
	mcpCmd.AddCommand(mcpConfigCmd)
	rootCmd.AddCommand(mcpCmd)
}
