package cmd

import (
	"fmt"

	"github.com/sheathedsharp/option-berth/engine/internal/buildinfo"
	"github.com/spf13/cobra"
)

var versionCmd = &cobra.Command{
	Use:     "version",
	Short:   "Print Option-Berth engine version and build metadata",
	GroupID: commandGroupAgents,
	Args:    cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		if flagJSON {
			return writeJSONTo(cmd.OutOrStdout(), map[string]any{
				"version": buildinfo.Version,
				"commit":  buildinfo.Commit,
				"built":   buildinfo.Date,
			})
		}
		fmt.Fprintf(cmd.OutOrStdout(), "oberth %s (%s)\n", buildinfo.Version, buildinfo.Commit)
		return nil
	},
}

// Hidden __onboard entrypoint invoked by install.sh on interactive installs.
var onboardCmd = &cobra.Command{
	Use:    "__onboard",
	Hidden: true,
	RunE: func(cmd *cobra.Command, _ []string) error {
		noHooks, _ := cmd.Flags().GetBool("no-hooks")
		markSkipped, _ := cmd.Flags().GetBool("mark-skipped")
		if markSkipped || noHooks {
			return nil
		}
		hooksAgentFlag = "detected"
		hooksGlobalFlag = true
		hooksBinaryFlag = "oberth"
		return runHooksInstall(cmd, nil)
	},
}

func init() {
	onboardCmd.Flags().Bool("no-hooks", false, "")
	onboardCmd.Flags().Bool("mark-skipped", false, "")
	onboardCmd.Flags().Bool("upgrade", false, "")
	onboardCmd.Flags().String("from", "", "")
	rootCmd.AddCommand(versionCmd, onboardCmd)
}
