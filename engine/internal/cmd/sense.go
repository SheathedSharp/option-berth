package cmd

import (
	"fmt"
	"io"
	"strings"

	"github.com/sheathedsharp/option-berth/engine/internal/berth"
	"github.com/sheathedsharp/option-berth/engine/internal/display"
	"github.com/sheathedsharp/option-berth/engine/internal/runtimecore"
	"github.com/spf13/cobra"
)

var (
	senseAllFlag      bool
	senseSinceRevFlag string
)

var senseCmd = &cobra.Command{
	Use:     "sense",
	Aliases: []string{"status"},
	Short:   "Observe worktree berth topology, live nodes, inlined errors, port conflicts, and CoW state",
	GroupID: commandGroupBerth,
	Args:    cobra.NoArgs,
	RunE:    runSense,
}

func init() {
	senseCmd.Flags().BoolVar(&senseAllFlag, "all", false, "List all Git worktrees and active berths")
	senseCmd.Flags().StringVar(&senseSinceRevFlag, "since-revision", "", "Return compact unchanged receipt if revision matches")
	rootCmd.AddCommand(senseCmd)
}

func runSense(cmd *cobra.Command, _ []string) error {
	root, err := resolveWorktreeRoot("")
	if err != nil {
		return err
	}
	if senseAllFlag {
		res, err := senseAllViaKernelOrLocal(cmd.Context(), root)
		if err != nil {
			return err
		}
		if flagJSON {
			return writeJSONTo(cmd.OutOrStdout(), res)
		}
		printWorktreeInventory(cmd.OutOrStdout(), res)
		return nil
	}
	st, err := senseViaKernelOrLocal(cmd.Context(), berth.SenseRequest{
		WorktreeRoot:  root,
		SinceRevision: strings.TrimSpace(senseSinceRevFlag),
	})
	if err != nil {
		return err
	}
	if flagJSON {
		if senseSinceRevFlag != "" && st.Revision == strings.TrimSpace(senseSinceRevFlag) {
			return writeJSONTo(cmd.OutOrStdout(), map[string]any{
				"unchanged": true,
				"revision":  st.Revision,
				"health":    st.Health,
			})
		}
		return writeJSONTo(cmd.OutOrStdout(), st)
	}
	printBerthState(cmd.OutOrStdout(), st)
	return nil
}

func printBerthState(out io.Writer, st berth.BerthState) {
	healthBadge := formatHealthBadge(st.Health)
	branchTag := ""
	if st.Worktree.Branch != "" {
		branchTag = " [" + st.Worktree.Branch + "]"
	}
	fmt.Fprintf(out, "%s %s%s  %s  %s\n",
		display.Bold("Berth"),
		display.Bold(st.Worktree.Name),
		display.Dim(branchTag),
		healthBadge,
		display.Dim("("+st.Worktree.ID+" · "+shortPath(st.Worktree.Root)+")"))

	if len(st.Nodes) == 0 {
		fmt.Fprintln(out, display.Dim("  No Compose or native services discovered in this worktree."))
	} else {
		fmt.Fprintln(out)
		for _, n := range st.Nodes {
			glyph := display.Dim("○")
			switch n.Lifecycle {
			case berth.LifecycleReady:
				glyph = display.Green("●")
			case berth.LifecycleBorrowed:
				glyph = display.Cyan("⇄")
			case berth.LifecycleCrashed, berth.LifecycleOOMKilled, berth.LifecycleCrashLoop:
				glyph = display.Red("▲")
			case berth.LifecyclePortConflict:
				glyph = display.Yellow("!")
			}
			addr := ""
			if len(n.URLs) > 0 {
				addr = n.URLs[0]
				if len(n.RawAddrs) > 0 {
					addr += " (" + strings.Join(n.RawAddrs, ", ") + ")"
				}
			} else if len(n.RawAddrs) > 0 {
				addr = strings.Join(n.RawAddrs, ", ")
			}
			modeTag := ""
			if n.Mode != "" {
				modeTag = " mode=" + string(n.Mode)
			}
			fmt.Fprintf(out, "  %s %-16s %-13s %s%s\n",
				glyph,
				display.Bold(n.Name),
				string(n.Lifecycle),
				addr,
				display.Dim(modeTag))
			if n.FirstError != "" {
				fmt.Fprintf(out, "      %s %s\n", display.Red("first_error:"), n.FirstError)
			}
		}
	}

	if len(st.PortConflicts) > 0 {
		fmt.Fprintln(out)
		fmt.Fprintln(out, display.Yellow("Port conflicts:"))
		for _, pc := range st.PortConflicts {
			holder := pc.HolderScope
			if pc.HolderContainer != "" {
				holder += " container " + pc.HolderContainer
			} else if pc.HolderPID > 0 {
				holder += fmt.Sprintf(" pid %d (%s)", pc.HolderPID, pc.HolderCmd)
			}
			fmt.Fprintf(out, "  :%d (%s) held by %s\n", pc.Port, pc.Service, holder)
		}
	}

	if len(st.StateUnits) > 0 {
		fmt.Fprintln(out)
		fmt.Fprintln(out, display.Dim("State units:"))
		for _, u := range st.StateUnits {
			target := u.Path
			if target == "" {
				target = u.Volume
			}
			fmt.Fprintf(out, "  %-18s driver=%-7s mode=%-9s strategy=%s  %s\n",
				u.Name, u.Driver, u.Mode, u.Strategy, display.Dim(shortPath(target)))
		}
	}

	if len(st.Diagnosis.NextActions) > 0 {
		fmt.Fprintln(out)
		fmt.Fprintf(out, "%s %s (%s)\n",
			display.Bold("Next:"),
			st.Diagnosis.NextActions[0].Summary,
			display.Cyan(st.Diagnosis.NextActions[0].Command))
	}
}

func formatHealthBadge(h runtimecore.WorldHealth) string {
	switch h {
	case runtimecore.WorldHealthy:
		return display.Green("healthy")
	case runtimecore.WorldBroken:
		return display.Red("broken")
	case runtimecore.WorldDegraded:
		return display.Yellow("degraded")
	case runtimecore.WorldBlind:
		return display.Red("blind")
	default:
		return display.Dim("idle")
	}
}
