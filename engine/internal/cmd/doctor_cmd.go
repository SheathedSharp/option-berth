package cmd

import (
	"fmt"

	"github.com/sheathedsharp/option-berth/engine/internal/display"
	"github.com/sheathedsharp/option-berth/engine/internal/doctor"
	"github.com/spf13/cobra"
)

var doctorOnlyFlag []string

var doctorCmd = &cobra.Command{
	Use:     "doctor",
	Short:   "Diagnose listener observation, Berth Kernel, Docker engine, CoW support, and agent hooks",
	GroupID: commandGroupAgents,
	Args:    cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		root, _ := resolveWorktreeRoot("")
		rep := doctor.Run(cmd.Context(), doctor.Options{
			WorktreeRoot: root,
			Only:         doctorOnlyFlag,
		})
		if flagJSON {
			_ = writeJSONTo(cmd.OutOrStdout(), rep)
			if !rep.OK {
				return exitCodeError{code: 1}
			}
			return nil
		}
		out := cmd.OutOrStdout()
		for _, c := range rep.Checks {
			badge := display.Green("OK  ")
			if c.Status == doctor.StatusWarn {
				badge = display.Yellow("WARN")
			} else if c.Status == doctor.StatusFail {
				badge = display.Red("FAIL")
			}
			fmt.Fprintf(out, "%s %-22s %s\n", badge, c.ID, c.Summary)
			if c.Detail != "" {
				fmt.Fprintf(out, "     %s\n", display.Dim(c.Detail))
			}
			if c.Hint != "" {
				fmt.Fprintf(out, "     %s %s\n", display.Cyan("hint:"), c.Hint)
			}
		}
		if !rep.OK {
			return exitCodeError{code: 1}
		}
		return nil
	},
}

func init() {
	doctorCmd.Flags().StringSliceVar(&doctorOnlyFlag, "only", nil, "Run only specific check IDs (e.g. listener_observation,kernel_reachable)")
	rootCmd.AddCommand(doctorCmd)
}
