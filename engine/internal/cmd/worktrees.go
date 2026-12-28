package cmd

import (
	"fmt"
	"io"
	"strconv"
	"strings"

	"github.com/sheathedsharp/option-berth/engine/internal/berth"
	"github.com/sheathedsharp/option-berth/engine/internal/display"
	"github.com/spf13/cobra"
)

var worktreesCmd = &cobra.Command{
	Use:     "worktrees",
	Short:   "List all Git worktrees and active berths with ports, health, and *.localhost URLs",
	GroupID: commandGroupBerth,
	Args:    cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		root, err := resolveWorktreeRoot("")
		if err != nil {
			return err
		}
		res, err := senseAllViaKernelOrLocal(cmd.Context(), root)
		if err != nil {
			return err
		}
		if flagJSON {
			return writeJSONTo(cmd.OutOrStdout(), res)
		}
		printWorktreeInventory(cmd.OutOrStdout(), res)
		return nil
	},
}

func init() {
	rootCmd.AddCommand(worktreesCmd)
}

func printWorktreeInventory(out io.Writer, res berth.SenseAllResult) {
	if len(res.Worktrees) == 0 {
		fmt.Fprintln(out, display.Dim("No Git worktrees or active berths found."))
		return
	}
	for _, wt := range res.Worktrees {
		branch := wt.Branch
		if branch == "" {
			branch = "-"
		}
		ports := make([]string, 0, len(wt.Ports))
		for _, p := range wt.Ports {
			ports = append(ports, strconv.Itoa(p))
		}
		portStr := "-"
		if len(ports) > 0 {
			portStr = ":" + strings.Join(ports, ",:")
		}
		urlStr := ""
		if len(wt.URLs) > 0 {
			urlStr = "  " + display.Cyan(wt.URLs[0])
		}
		fmt.Fprintf(out, "%-14s %-16s %-10s nodes=%d  ports=%-14s %s%s\n",
			display.Dim(wt.ID),
			display.Bold(wt.Name),
			formatHealthBadge(wt.Health),
			wt.RunningNodes,
			portStr,
			display.Dim("("+branch+" · "+shortPath(wt.Root)+")"),
			urlStr)
	}
}
