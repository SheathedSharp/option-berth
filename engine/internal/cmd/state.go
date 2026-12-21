package cmd

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/sheathedsharp/option-berth/engine/internal/display"
	"github.com/sheathedsharp/option-berth/engine/internal/groups"
	"github.com/sheathedsharp/option-berth/engine/internal/statebranch"
	"github.com/spf13/cobra"
)

var (
	stateProjectFlag     string
	stateJSONFlag        bool
	stateFromFlag        string
	stateOnlyFlag        []string
	stateRefreshBaseFlag bool
	stateForceFlag       bool
	stateDryRunFlag      bool
	stateWorktreeFlag    string
	stateIdentityFlag    string
	stateYesFlag         bool
)

var stateCmd = &cobra.Command{
	Use:     "state",
	Short:   "Manage worktree-isolated middleware state branches (CoW fork, checkpoint, rewind, diff, prune)",
	GroupID: commandGroupOperations,
	Long: "Manage the coordinated stateful middleware branches declared under `state:`\n" +
		"in oberth.yaml (Postgres, Redis, filesystem/data dirs, and custom external\n" +
		"providers). Each worktree gets its own copy-on-write data branch, minimal\n" +
		"config delta overlay, and isolated bindings without mutating master.\n\n" +
		"`oberth up` automatically forks/wakes declared state branches and expands\n" +
		"`${state.<name>.<field>}` into services. Use `oberth state` for explicit\n" +
		"versioned workflows: checkpoint before risky migrations, rewind in\n" +
		"milliseconds, diff minimal config/data deltas, export read-only promote\n" +
		"patches, or prune orphaned clones after deleting a worktree.",
}

var stateStatusCmd = &cobra.Command{
	Use:   "status",
	Short: "Show this worktree's state branches, CoW strategy, deltas, bindings and checkpoints",
	Args:  cobra.NoArgs,
	RunE:  stateStatusRun,
}

var stateForkCmd = &cobra.Command{
	Use:   "fork",
	Short: "Fork or ensure this worktree's coordinated state branches from master or a sibling worktree",
	Args:  cobra.NoArgs,
	RunE:  stateForkRun,
}

var stateCheckpointCmd = &cobra.Command{
	Use:   "checkpoint [label]",
	Short: "Capture a coordinated point-in-time CoW snapshot of this worktree's state branches",
	Args:  cobra.MaximumNArgs(1),
	RunE:  stateCheckpointRun,
}

var stateRewindCmd = &cobra.Command{
	Use:   "rewind [checkpoint|base]",
	Short: "Roll this worktree's state branches back to a named checkpoint or initial `base`",
	Args:  cobra.MaximumNArgs(1),
	RunE:  stateRewindRun,
}

var stateDiffCmd = &cobra.Command{
	Use:   "diff [resource]",
	Short: "Show minimal config overrides and data changes relative to fork base",
	Args:  cobra.MaximumNArgs(1),
	RunE:  stateDiffRun,
}

var stateSuspendCmd = &cobra.Command{
	Use:   "suspend",
	Short: "Stop dedicated child middleware engines while keeping CoW disk data and config deltas",
	Args:  cobra.NoArgs,
	RunE:  stateSuspendRun,
}

var stateWakeCmd = &cobra.Command{
	Use:   "wake",
	Short: "Resume suspended dedicated child middleware engines for this worktree",
	Args:  cobra.NoArgs,
	RunE:  stateWakeRun,
}

var statePromoteCmd = &cobra.Command{
	Use:   "promote [resource]",
	Short: "Export a read-only diff/patch of minimal branch changes for human review (never mutates master)",
	Args:  cobra.MaximumNArgs(1),
	RunE:  statePromoteRun,
}

var stateDestroyCmd = &cobra.Command{
	Use:   "destroy",
	Short: "Stop and delete this worktree's (or a gone worktree's) owned state branch clones",
	Args:  cobra.NoArgs,
	RunE:  stateDestroyRun,
}

var statePruneCmd = &cobra.Command{
	Use:   "prune",
	Short: "Reclaim state branches whose git worktree no longer exists and unreferenced golden bases",
	Args:  cobra.NoArgs,
	RunE:  statePruneRun,
}

func init() {
	stateCmd.PersistentFlags().StringVar(&stateProjectFlag, "project", "", "Worktree directory (defaults to current working directory)")
	stateCmd.PersistentFlags().BoolVar(&stateJSONFlag, "json", false, "Output as JSON")

	stateForkCmd.Flags().StringVar(&stateFromFlag, "from", "", "Fork from a sibling worktree path, wt_... identity, or <wt_...>:<checkpoint>")
	stateForkCmd.Flags().StringSliceVar(&stateOnlyFlag, "only", nil, "Fork only the named state resources")
	stateForkCmd.Flags().BoolVar(&stateRefreshBaseFlag, "refresh-base", false, "Refresh the shared golden base snapshot from master before cloning")
	stateForkCmd.Flags().BoolVar(&stateForceFlag, "force", false, "Recreate branches even if already present")

	stateDestroyCmd.Flags().StringVar(&stateWorktreeFlag, "worktree", "", "Destroy state branches for this worktree root path (even if directory is gone)")
	stateDestroyCmd.Flags().StringVar(&stateIdentityFlag, "identity", "", "Destroy state branches for this wt_... identity")
	stateDestroyCmd.Flags().BoolVarP(&stateYesFlag, "yes", "y", false, "Skip confirmation")

	statePruneCmd.Flags().BoolVar(&stateDryRunFlag, "dry-run", false, "Preview what would be reclaimed without deleting anything")

	stateCmd.AddCommand(
		stateStatusCmd,
		stateForkCmd,
		stateCheckpointCmd,
		stateRewindCmd,
		stateDiffCmd,
		stateSuspendCmd,
		stateWakeCmd,
		statePromoteCmd,
		stateDestroyCmd,
		statePruneCmd,
	)
	rootCmd.AddCommand(stateCmd)
}

func resolveStateWorktreeAndConfig(requireConfig bool) (string, *groups.Config, error) {
	dir := strings.TrimSpace(stateProjectFlag)
	if dir == "" {
		wd, err := os.Getwd()
		if err != nil {
			return "", nil, err
		}
		dir = wd
	}
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return "", nil, usageError{fmt.Errorf("resolving --project %q: %w", dir, err)}
	}
	cfg, cfgErr := nearestConfig(absDir)
	if cfgErr != nil {
		if requireConfig {
			return "", nil, cfgErr
		}
		return absDir, nil, nil
	}
	return cfg.Dir, cfg, nil
}

func stateStatusRun(cmd *cobra.Command, _ []string) error {
	wt, cfg, err := resolveStateWorktreeAndConfig(false)
	if err != nil {
		return err
	}
	unit, err := statebranch.DefaultManager().StatusUnit(cmd.Context(), wt, cfg)
	if err != nil {
		return err
	}
	if stateJSONFlag {
		return printJSON(unit)
	}
	printStateUnit(cmd.OutOrStdout(), unit)
	return nil
}

func stateForkRun(cmd *cobra.Command, _ []string) error {
	wt, cfg, err := resolveStateWorktreeAndConfig(true)
	if err != nil {
		return err
	}
	if len(cfg.State) == 0 {
		return failHint("not_found", cfg.Path+" declares no `state:` resources",
			"add a `state:` list to oberth.yaml (drivers: fs, redis, postgres, command)")
	}
	unit, err := statebranch.DefaultManager().ForkUnit(cmd.Context(), wt, cfg, statebranch.ForkOptions{
		Only:          stateOnlyFlag,
		From:          stateFromFlag,
		RefreshBase:   stateRefreshBaseFlag,
		ForceRecreate: stateForceFlag,
	})
	if err != nil {
		return err
	}
	if stateJSONFlag {
		return printJSON(unit)
	}
	printStateUnit(cmd.OutOrStdout(), unit)
	return nil
}

func stateCheckpointRun(cmd *cobra.Command, args []string) error {
	wt, cfg, err := resolveStateWorktreeAndConfig(true)
	if err != nil {
		return err
	}
	label := ""
	if len(args) == 1 {
		label = args[0]
	}
	unit, createdLabel, err := statebranch.DefaultManager().CheckpointUnit(cmd.Context(), wt, cfg, label)
	if err != nil {
		return err
	}
	if stateJSONFlag {
		return printJSON(map[string]any{
			"checkpoint": createdLabel,
			"unit":       unit,
		})
	}
	fmt.Fprintf(cmd.OutOrStdout(), "%s checkpoint %s recorded for %s (%d resource(s))\n",
		display.GlyphOK(), display.Bold(createdLabel), display.Dim(unit.WorktreeID), len(unit.Branches))
	return nil
}

func stateRewindRun(cmd *cobra.Command, args []string) error {
	wt, cfg, err := resolveStateWorktreeAndConfig(true)
	if err != nil {
		return err
	}
	target := ""
	if len(args) == 1 {
		target = args[0]
	}
	unit, err := statebranch.DefaultManager().RewindUnit(cmd.Context(), wt, cfg, target)
	if err != nil {
		return err
	}
	if stateJSONFlag {
		return printJSON(unit)
	}
	targetLabel := target
	if targetLabel == "" {
		targetLabel = "latest checkpoint"
	}
	fmt.Fprintf(cmd.OutOrStdout(), "%s rewound %s to %s\n",
		display.GlyphOK(), display.Bold(unit.WorktreeID), display.Bold(targetLabel))
	printStateUnit(cmd.OutOrStdout(), unit)
	return nil
}

func stateDiffRun(cmd *cobra.Command, args []string) error {
	wt, cfg, err := resolveStateWorktreeAndConfig(true)
	if err != nil {
		return err
	}
	filter := ""
	if len(args) == 1 {
		filter = args[0]
	}
	diffs, err := statebranch.DefaultManager().DiffUnit(cmd.Context(), wt, cfg, filter)
	if err != nil {
		return err
	}
	if stateJSONFlag {
		return printJSON(map[string]any{"diffs": diffs})
	}
	out := cmd.OutOrStdout()
	if len(diffs) == 0 {
		fmt.Fprintln(out, display.Dim("No branched state resources to diff."))
		return nil
	}
	for _, d := range diffs {
		fmt.Fprintf(out, "%s %s  %s\n",
			display.Bold(d.Resource),
			display.Dim(fmt.Sprintf("(%s, %s, delta %s)", d.Driver, d.Mode, formatByteSize(d.DeltaBytes))),
			display.Dim(d.Summary))
		for _, c := range d.ConfigChanges {
			if c.Kind == "modified" {
				fmt.Fprintf(out, "  config %s: %s → %s\n", display.Bold(c.Key), display.Dim(c.BaseValue), display.Yellow(c.NewValue))
			} else if c.Kind == "added" {
				fmt.Fprintf(out, "  config %s: %s\n", display.Bold(c.Key), display.Green("+ "+c.NewValue))
			}
		}
		for _, f := range d.FileChanges {
			switch f.Kind {
			case "added":
				fmt.Fprintf(out, "  file   %s %s\n", display.Green("+"), f.Path)
			case "removed":
				fmt.Fprintf(out, "  file   %s %s\n", display.Red("-"), f.Path)
			default:
				fmt.Fprintf(out, "  file   %s %s (%s → %s)\n", display.Yellow("~"), f.Path, formatByteSize(f.BaseBytes), formatByteSize(f.NewBytes))
			}
		}
	}
	return nil
}

func stateSuspendRun(cmd *cobra.Command, _ []string) error {
	wt, cfg, err := resolveStateWorktreeAndConfig(false)
	if err != nil {
		return err
	}
	unit, err := statebranch.DefaultManager().SuspendUnit(cmd.Context(), wt, cfg)
	if err != nil {
		return err
	}
	if stateJSONFlag {
		return printJSON(unit)
	}
	fmt.Fprintf(cmd.OutOrStdout(), "%s suspended dedicated state engines for %s (CoW data preserved)\n",
		display.GlyphOK(), display.Bold(unit.WorktreeID))
	return nil
}

func stateWakeRun(cmd *cobra.Command, _ []string) error {
	wt, cfg, err := resolveStateWorktreeAndConfig(true)
	if err != nil {
		return err
	}
	unit, err := statebranch.DefaultManager().WakeUnit(cmd.Context(), wt, cfg)
	if err != nil {
		return err
	}
	if stateJSONFlag {
		return printJSON(unit)
	}
	printStateUnit(cmd.OutOrStdout(), unit)
	return nil
}

func statePromoteRun(cmd *cobra.Command, args []string) error {
	wt, cfg, err := resolveStateWorktreeAndConfig(true)
	if err != nil {
		return err
	}
	filter := ""
	if len(args) == 1 {
		filter = args[0]
	}
	exports, err := statebranch.DefaultManager().PromoteUnit(cmd.Context(), wt, cfg, filter)
	if err != nil {
		return err
	}
	if stateJSONFlag {
		return printJSON(map[string]any{"exports": exports, "read_only": true})
	}
	out := cmd.OutOrStdout()
	if len(exports) == 0 {
		fmt.Fprintln(out, display.Dim("No state changes to export."))
		return nil
	}
	for _, e := range exports {
		fmt.Fprintf(out, "%s %s %s\n", display.Bold(e.Resource), display.Dim("("+e.Driver+")"), display.Dim("[read-only export]"))
		if strings.TrimSpace(e.ConfigPatch) != "" {
			fmt.Fprintln(out, strings.TrimRight(e.ConfigPatch, "\n"))
		}
		if len(e.FileChanges) > 0 {
			fmt.Fprintf(out, "  changed files: %d\n", len(e.FileChanges))
		}
		if e.ApplyHint != "" {
			fmt.Fprintln(out, display.Dim("  hint: "+e.ApplyHint))
		}
	}
	return nil
}

func stateDestroyRun(cmd *cobra.Command, _ []string) error {
	target := strings.TrimSpace(stateIdentityFlag)
	var cfg *groups.Config
	if target == "" {
		if wt := strings.TrimSpace(stateWorktreeFlag); wt != "" {
			abs, err := filepath.Abs(wt)
			if err != nil {
				return usageError{err}
			}
			target = abs
		} else {
			wt, loaded, err := resolveStateWorktreeAndConfig(false)
			if err != nil {
				return err
			}
			target = wt
			cfg = loaded
		}
	}
	reclaimed, err := statebranch.DefaultManager().DestroyUnit(cmd.Context(), target, cfg)
	if err != nil {
		return err
	}
	if stateJSONFlag {
		return printJSON(map[string]any{
			"destroyed":       true,
			"target":          target,
			"reclaimed_bytes": reclaimed,
		})
	}
	fmt.Fprintf(cmd.OutOrStdout(), "%s destroyed state branch unit for %s (reclaimed %s; master untouched)\n",
		display.GlyphOK(), display.Bold(target), formatByteSize(reclaimed))
	return nil
}

func statePruneRun(cmd *cobra.Command, _ []string) error {
	rep, err := statebranch.DefaultManager().PruneGone(cmd.Context(), stateDryRunFlag)
	if err != nil {
		return err
	}
	if stateJSONFlag {
		return printJSON(rep)
	}
	out := cmd.OutOrStdout()
	if len(rep.Items) == 0 {
		fmt.Fprintf(out, "%s Nothing to prune (%d active worktree state unit(s) kept).\n",
			display.GlyphOK(), rep.ActiveUnitsKept)
		return nil
	}
	verb := "Pruned"
	unitsCount, basesCount := rep.RemovedUnits, rep.RemovedBases
	if rep.DryRun {
		verb = "Would prune"
		unitsCount, basesCount = 0, 0
		for _, it := range rep.Items {
			switch it.Kind {
			case "branch_unit":
				unitsCount++
			case "golden_base":
				basesCount++
			}
		}
	}
	fmt.Fprintf(out, "%s %d orphaned worktree unit(s), %d unreferenced golden base(s) (%s); kept %d active unit(s)\n",
		display.Bold(verb), unitsCount, basesCount, formatByteSize(rep.ReclaimedBytes), rep.ActiveUnitsKept)
	for _, it := range rep.Items {
		status := display.Green("removed")
		if rep.DryRun {
			status = display.Yellow("dry-run")
		} else if it.Error != "" {
			status = display.Red("error: " + it.Error)
		}
		fmt.Fprintf(out, "  %-12s %-20s %s  (%s)\n", it.Kind, it.ID, status, formatByteSize(it.ReclaimedB))
	}
	return nil
}

func printStateUnit(out io.Writer, u statebranch.UnitRecord) {
	fmt.Fprintf(out, "%s %s  %s\n",
		display.Bold("Worktree state"),
		display.Dim(u.WorktreeID),
		display.Dim("("+shortPath(u.WorktreeRoot)+")"))
	if len(u.Branches) == 0 {
		fmt.Fprintln(out, display.Dim("  No `state:` resources declared or branched for this worktree."))
		return
	}
	names := make([]string, 0, len(u.Branches))
	for name := range u.Branches {
		names = append(names, name)
	}
	sort.Strings(names)
	resW, drvW := 8, 6
	for _, name := range names {
		b := u.Branches[name]
		if w := display.DisplayWidth(b.Resource); w > resW {
			resW = w
		}
		if w := display.DisplayWidth(b.Driver); w > drvW {
			drvW = w
		}
	}
	fmt.Fprintln(out)
	for _, name := range names {
		b := u.Branches[name]
		glyph := display.Dim("○")
		stateLabel := string(b.State)
		switch b.State {
		case statebranch.StateRunning, statebranch.StateReady:
			glyph = display.Green("●")
			stateLabel = display.Green(stateLabel)
		case statebranch.StateSuspended, statebranch.StateStopped:
			glyph = display.Yellow("◐")
			stateLabel = display.Yellow(stateLabel)
		case statebranch.StateBroken:
			glyph = display.Red("▲")
			stateLabel = display.Red(stateLabel)
		}
		fmt.Fprintf(out, "  %s %s  %s  %s  %s\n",
			glyph,
			display.PadDisplay(display.Bold(b.Resource), resW),
			display.PadDisplay(display.Dim(b.Driver), drvW),
			display.PadDisplay(stateLabel, 9),
			display.Dim(fmt.Sprintf("mode=%s compute=%s cow=%s delta=%s budget=%s",
				b.Mode, b.Compute, b.StorageStrategy, formatByteSize(b.DeltaBytes), b.BudgetStatus)))
		if url := b.Bindings["url"]; url != "" {
			fmt.Fprintf(out, "      %s %s\n", display.Dim("url:   "), url)
		} else if dir := b.Bindings["dir"]; dir != "" {
			fmt.Fprintf(out, "      %s %s\n", display.Dim("dir:   "), shortPath(dir))
		}
		if cfg := b.Bindings["config"]; cfg != "" {
			fmt.Fprintf(out, "      %s %s\n", display.Dim("config:"), shortPath(cfg))
		}
		if len(b.Checkpoints) > 0 {
			cpNames := make([]string, 0, len(b.Checkpoints))
			for _, cp := range b.Checkpoints {
				cpNames = append(cpNames, cp.Name)
			}
			fmt.Fprintf(out, "      %s %s\n", display.Dim("checkpoints:"), strings.Join(cpNames, ", "))
		}
		if b.Detail != "" {
			fmt.Fprintf(out, "      %s %s\n", display.Dim("note:  "), b.Detail)
		}
	}
	fmt.Fprintf(out, "\n%s %s\n", display.Dim("Total delta:"), formatByteSize(u.TotalDelta))
}

func formatByteSize(b int64) string {
	const unit = 1024
	if b < unit {
		return fmt.Sprintf("%d B", b)
	}
	div, exp := int64(unit), 0
	for n := b / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(b)/float64(div), "KMGTPE"[exp])
}
