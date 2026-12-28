package cmd

import (
	"fmt"
	"io"
	"sort"
	"strings"
	"time"

	"github.com/sheathedsharp/option-berth/engine/internal/berth"
	"github.com/sheathedsharp/option-berth/engine/internal/display"
	"github.com/spf13/cobra"
)

var (
	applyOnly       []string
	applyBorrowDeps bool
	applyParent     string
	applyEphemeral  bool
	applyBuild      bool
	applyForce      bool
	applyWait       bool
	applyNoWait     bool
	applyWaitDur    time.Duration
	applyAdHocName  string
	applyAdHocCmd   string
	applyAdHocPort  int
)

var upCmd = &cobra.Command{
	Use:     "up",
	Short:   "Bring up this worktree's isolated berth (auto port remap, CoW state, *.localhost proxy)",
	GroupID: commandGroupBerth,
	Args:    cobra.NoArgs,
	RunE:    func(cmd *cobra.Command, _ []string) error { return runApply(cmd, berth.ActionUp, "") },
}

var forkCmd = &cobra.Command{
	Use:     "fork",
	Short:   "Fork this worktree's berth and CoW state from its parent worktree (or --from)",
	GroupID: commandGroupBerth,
	Args:    cobra.NoArgs,
	RunE:    func(cmd *cobra.Command, _ []string) error { return runApply(cmd, berth.ActionFork, "") },
}

var restartCmd = &cobra.Command{
	Use:     "restart [service...]",
	Short:   "Restart this worktree's isolated berth or selected services",
	GroupID: commandGroupBerth,
	RunE: func(cmd *cobra.Command, args []string) error {
		if len(args) > 0 && len(applyOnly) == 0 {
			applyOnly = args
		}
		return runApply(cmd, berth.ActionRestart, "")
	},
}

var checkpointCmd = &cobra.Command{
	Use:     "checkpoint [name]",
	Short:   "Capture a point-in-time CoW state checkpoint for this berth",
	GroupID: commandGroupBerth,
	Args:    cobra.MaximumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		cp := ""
		if len(args) == 1 {
			cp = args[0]
		}
		return runApply(cmd, berth.ActionCheckpoint, cp)
	},
}

var resetCmd = &cobra.Command{
	Use:     "reset [checkpoint|base]",
	Short:   "Rewind this berth's CoW state to a checkpoint (or `base`) and restart cleanly",
	GroupID: commandGroupBerth,
	Args:    cobra.MaximumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		cp := ""
		if len(args) == 1 {
			cp = args[0]
		}
		return runApply(cmd, berth.ActionReset, cp)
	},
}

var downCmd = &cobra.Command{
	Use:     "down",
	Short:   "Stop ONLY this worktree's isolated berth (Compose project + supervised native runs)",
	GroupID: commandGroupBerth,
	Args:    cobra.NoArgs,
	RunE:    func(cmd *cobra.Command, _ []string) error { return runApply(cmd, berth.ActionDown, "") },
}

func bindUpFlags(c *cobra.Command) {
	c.Flags().StringSliceVar(&applyOnly, "only", nil, "Only start/restart these service names")
	c.Flags().BoolVar(&applyBorrowDeps, "borrow-deps", false, "Borrow transitive dependencies of --only from the parent worktree")
	c.Flags().StringVar(&applyParent, "parent", "", "Source parent worktree path for fork/borrow (defaults to Git main checkout)")
	c.Flags().StringVar(&applyParent, "from", "", "Alias for --parent")
	c.Flags().BoolVar(&applyEphemeral, "ephemeral", false, "Start stateful services clean instead of CoW-branching from parent")
	c.Flags().BoolVar(&applyBuild, "build", false, "Rebuild container images on Compose up")
	c.Flags().BoolVar(&applyWait, "wait", true, "Wait for TCP/HTTP readiness before returning")
	c.Flags().BoolVar(&applyNoWait, "no-wait", false, "Return without waiting for TCP readiness")
	c.Flags().DurationVar(&applyWaitDur, "wait-timeout", 35*time.Second, "Maximum readiness wait duration")
	c.Flags().StringVar(&applyAdHocName, "name", "", "Name for an ad-hoc supervised native command")
	c.Flags().StringVar(&applyAdHocCmd, "cmd", "", "Run an ad-hoc shell command supervised inside this berth")
	c.Flags().IntVar(&applyAdHocPort, "port", 0, "Preferred TCP port for --cmd (auto-remapped on collision)")
}

func init() {
	bindUpFlags(upCmd)
	bindUpFlags(forkCmd)
	bindUpFlags(restartCmd)
	resetCmd.Flags().BoolVar(&applyNoWait, "no-wait", false, "Return without waiting for TCP readiness")
	downCmd.Flags().BoolVar(&applyForce, "force", false, "Force stop and remove isolated berth volumes & shielded DB copies")

	rootCmd.AddCommand(upCmd, forkCmd, restartCmd, checkpointCmd, resetCmd, downCmd)
}

func runApply(cmd *cobra.Command, action berth.ApplyAction, cpName string) error {
	root, err := resolveWorktreeRoot("")
	if err != nil {
		return err
	}
	req := berth.ApplyRequest{
		WorktreeRoot:   root,
		Action:         action,
		Only:           applyOnly,
		BorrowDeps:     applyBorrowDeps,
		ParentWorktree: applyParent,
		Ephemeral:      applyEphemeral,
		CheckpointName: cpName,
		Build:          applyBuild,
		Force:          applyForce,
		Wait:           applyWait && !applyNoWait,
		WaitTimeout:    applyWaitDur,
		AdHocName:      applyAdHocName,
		AdHocCmd:       applyAdHocCmd,
		AdHocPort:      applyAdHocPort,
	}
	receipt, applyErr := applyViaKernelOrLocal(cmd.Context(), req)
	if flagJSON {
		_ = writeJSONTo(cmd.OutOrStdout(), receipt)
		if applyErr != nil || !receipt.OK {
			return exitCodeError{code: 1}
		}
		return nil
	}
	printActionReceipt(cmd.OutOrStdout(), receipt)
	if applyErr != nil {
		return exitCodeError{code: 1, err: applyErr}
	}
	if !receipt.OK {
		return exitCodeError{code: 1}
	}
	return nil
}

func printActionReceipt(out io.Writer, r berth.ActionReceipt) {
	glyph := display.GlyphOK()
	if !r.OK {
		glyph = display.Red("✗")
	}
	fmt.Fprintf(out, "%s berth %s  %s  (%s)\n",
		glyph,
		display.Bold(string(r.Action)),
		formatHealthBadge(r.Health),
		display.Dim(r.WorktreeID))
	if r.ComposeProject != "" {
		fmt.Fprintf(out, "  project:  %s\n", r.ComposeProject)
	}
	if len(r.ActiveNodes) > 0 {
		fmt.Fprintf(out, "  active:   %s\n", strings.Join(r.ActiveNodes, ", "))
	}
	if len(r.BorrowedNodes) > 0 {
		fmt.Fprintf(out, "  borrowed: %s\n", strings.Join(r.BorrowedNodes, ", "))
	}
	if len(r.Stopped) > 0 {
		fmt.Fprintf(out, "  stopped:  %s\n", strings.Join(r.Stopped, ", "))
	}
	if len(r.RemappedPorts) > 0 {
		oldPorts := make([]int, 0, len(r.RemappedPorts))
		for p := range r.RemappedPorts {
			oldPorts = append(oldPorts, p)
		}
		sort.Ints(oldPorts)
		parts := make([]string, 0, len(oldPorts))
		for _, oldP := range oldPorts {
			parts = append(parts, fmt.Sprintf("%d→%d", oldP, r.RemappedPorts[oldP]))
		}
		fmt.Fprintf(out, "  remapped: %s\n", strings.Join(parts, ", "))
	}
	if len(r.URLs) > 0 {
		names := make([]string, 0, len(r.URLs))
		for k := range r.URLs {
			names = append(names, k)
		}
		sort.Strings(names)
		for _, n := range names {
			fmt.Fprintf(out, "  url %-12s %s\n", n+":", display.Cyan(r.URLs[n]))
		}
	} else if len(r.Endpoints) > 0 {
		names := make([]string, 0, len(r.Endpoints))
		for k := range r.Endpoints {
			names = append(names, k)
		}
		sort.Strings(names)
		for _, n := range names {
			fmt.Fprintf(out, "  addr %-11s %s\n", n+":", strings.Join(r.Endpoints[n], ", "))
		}
	}
	if r.Checkpoint != "" {
		fmt.Fprintf(out, "  checkpoint: %s\n", display.Bold(r.Checkpoint))
	}
	for _, note := range r.Notes {
		fmt.Fprintf(out, "  note:     %s\n", display.Dim(note))
	}
	if r.Error != "" {
		fmt.Fprintf(out, "  error:    %s\n", display.Red(r.Error))
	}
}
