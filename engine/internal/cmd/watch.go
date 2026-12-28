package cmd

import (
	"encoding/json"
	"fmt"

	"github.com/sheathedsharp/option-berth/engine/internal/display"
	"github.com/sheathedsharp/option-berth/engine/internal/kernel"
	"github.com/spf13/cobra"
)

var watchCmd = &cobra.Command{
	Use:     "watch",
	Short:   "Stream real-time Berth Kernel events (SSE) across all worktrees",
	GroupID: commandGroupOperations,
	Args:    cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		c := kernel.NewClient("")
		if _, err := c.EnsureRunning(cmd.Context()); err != nil {
			return err
		}
		out := cmd.OutOrStdout()
		return c.StreamEvents(cmd.Context(), func(ev kernel.Event) {
			if flagJSON {
				raw, _ := json.Marshal(ev)
				fmt.Fprintln(out, string(raw))
				return
			}
			fmt.Fprintf(out, "%s %-16s %-14s %s %s\n",
				display.Dim(ev.Timestamp),
				display.Bold(ev.Type),
				ev.Slug,
				ev.Action,
				ev.Message)
		})
	},
}

func init() {
	rootCmd.AddCommand(watchCmd)
}
