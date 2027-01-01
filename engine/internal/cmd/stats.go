package cmd

import (
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/sheathedsharp/option-berth/engine/internal/display"
	"github.com/sheathedsharp/option-berth/engine/internal/impact"
	"github.com/sheathedsharp/option-berth/engine/internal/mcp"
	"github.com/sheathedsharp/option-berth/engine/internal/paths"
	"github.com/sheathedsharp/option-berth/engine/internal/runtimecore"
	"github.com/sheathedsharp/option-berth/engine/internal/terminal"
	"github.com/spf13/cobra"
)

var (
	statsJSONFlag    bool
	statsExplainFlag bool
	statsResetFlag   bool
	statsYesFlag     bool
)

var statsCmd = &cobra.Command{
	Use:     "stats",
	Short:   "How often oberth has assisted your coding agents, and estimated savings",
	GroupID: commandGroupFacts,
	Long: "Show verified local assistance counts recorded since installation alongside\n" +
		"transparent, evidence-driven estimates of saved tokens, steps, and time.\n\n" +
		"Measured counts come only from real MCP tool calls, delivered agent hooks, and\n" +
		"CLI --json operations on this machine (stored append-only with no day or\n" +
		"worktree cap). Estimated savings scale with observed evidence (bytes filtered,\n" +
		"services orchestrated, root causes collapsed) and can be inspected with\n" +
		"--explain or overridden per action under `impact:` in ~/.option-berth/config.yaml.\n\n" +
		"Set `impact.enabled: false` in config.yaml or BERTH_NO_IMPACT=1 to turn off\n" +
		"local recording.",
	Args: cobra.NoArgs,
	RunE: statsRun,
}

func init() {
	statsCmd.Flags().BoolVar(&statsJSONFlag, "json", false, "Output as JSON")
	statsCmd.Flags().BoolVar(&statsExplainFlag, "explain", false, "Show estimation weights and evidence scaling rules")
	statsCmd.Flags().BoolVar(&statsResetFlag, "reset", false, "Clear the local usage ledger")
	statsCmd.Flags().BoolVar(&statsYesFlag, "yes", false, "Confirm resetting without an interactive prompt")
	rootCmd.AddCommand(statsCmd)
}

func inspectEvidence(services int, diagnosis *runtimecore.CausalDiagnosis) map[string]int64 {
	ev := map[string]int64{}
	if services > 0 {
		ev[impact.MetricServices] = int64(services)
	}
	if diagnosis != nil && len(diagnosis.RootCauses) > 0 {
		ev[impact.MetricRootCauses] = int64(len(diagnosis.RootCauses))
		if n := diagnosis.ImpactedCount(); n > 0 {
			ev[impact.MetricImpacted] = int64(n)
		}
	}
	return ev
}

func recordImpact(ev impact.Event) {
	if loadedConfig != nil && !impact.Enabled(loadedConfig.Impact) {
		return
	}
	if impact.DisabledByEnv() {
		return
	}
	_ = impact.Record(paths.Dir(), ev)
}

func recordMCPToolUsage(u mcp.ToolUsage) {
	var action string
	switch u.Tool {
	case "oberth_inspect":
		if u.Scope == "worktrees" {
			action = impact.ActionWorktrees
		} else if u.Delta {
			action = impact.ActionInspectDelta
		} else {
			action = impact.ActionInspect
		}
	case "oberth_logs":
		if u.LogsMode == "first_error" {
			action = impact.ActionLogsFirstError
		} else {
			action = impact.ActionLogsTail
		}
	case "oberth_up":
		action = impact.ActionUp
	case "oberth_restart":
		action = impact.ActionRestart
	case "oberth_down":
		action = impact.ActionDown
	default:
		action = u.Tool
	}
	ev := map[string]int64{}
	if u.ServicesCount > 0 {
		ev[impact.MetricServices] = int64(u.ServicesCount)
	}
	if u.RootCauses > 0 {
		ev[impact.MetricRootCauses] = int64(u.RootCauses)
	}
	if u.ImpactedCount > 0 {
		ev[impact.MetricImpacted] = int64(u.ImpactedCount)
	}
	if u.AlertsDelivered > 0 {
		ev[impact.MetricAlerts] = int64(u.AlertsDelivered)
	}
	if u.BytesSaved > 0 {
		ev[impact.MetricBytesSaved] = u.BytesSaved
	}
	recordImpact(impact.Event{
		Action:       action,
		Channel:      impact.ChannelMCP,
		WorktreeRoot: u.WorktreeRoot,
		Evidence:     ev,
	})
}

func statsRun(cmd *cobra.Command, _ []string) error {
	if statsResetFlag {
		if !statsYesFlag {
			if !terminal.Interactive() || statsJSONFlag {
				return usageError{fmt.Errorf("--reset in non-interactive mode requires --yes")}
			}
			session := terminal.NewSession(os.Stderr)
			picked, err := session.Select(terminal.Page{
				Title:    "Clear local usage ledger",
				Subtitle: "oberth stats",
				Prompt:   "Remove " + shortPath(paths.ImpactEventsPath()) + "?",
			}, []terminal.Choice{
				{Value: "cancel", Label: "Cancel", Detail: "keep existing local stats"},
				{Value: "reset", Label: "Clear ledger", Detail: "delete recorded local usage events"},
			}, 0)
			if err != nil || picked != 1 {
				return nil
			}
		}
		if err := impact.Reset(paths.Dir()); err != nil {
			return err
		}
		if statsJSONFlag {
			return printJSON(map[string]any{"reset": true, "path": paths.ImpactEventsPath()})
		}
		fmt.Fprintln(cmd.OutOrStdout(), "Local usage ledger cleared.")
		return nil
	}

	home := paths.Dir()
	summary := impact.Summarize(home, loadedConfig.Impact, time.Now())
	if statsJSONFlag {
		return printJSON(summary)
	}
	printStats(cmd.OutOrStdout(), summary, statsExplainFlag)
	return nil
}

func printStats(w io.Writer, s impact.Summary, explain bool) {
	since := s.Measured.InstalledSince
	header := display.Bold("option-berth impact")
	if since != "" {
		header += "  " + display.Dim("since "+since)
	}
	if !s.Enabled {
		header += "  " + display.Yellow("(recording paused)")
	}
	fmt.Fprintln(w, header)
	fmt.Fprintln(w)

	if s.Measured.AgentAssists == 0 && s.Measured.HumanOps == 0 {
		fmt.Fprintln(w, "  "+display.Dim("No agent assists recorded yet."))
		fmt.Fprintln(w, "  "+display.Dim("Wire your coding agent with `oberth hooks` and start working in a repo with oberth.yaml."))
		if explain {
			fmt.Fprintln(w)
			printStatsExplain(w, s)
		}
		return
	}

	// Measured facts block.
	fmt.Fprintln(w, "  "+display.Bold("Measured (local facts)"))
	row := func(label, val string) {
		fmt.Fprintf(w, "    %s %s\n", display.Dim(display.PadDisplay(label, 18)), val)
	}
	row("agent assists", display.Bold(fmt.Sprintf("%d", s.Measured.AgentAssists))+formatChannelBreakdown(s.Measured.ByChannel))
	if s.Measured.TodayAssists > 0 || s.Measured.Last7DaysAssists > 0 || s.Measured.ActiveDays > 0 {
		row("activity", fmt.Sprintf("%d today · %d last 7 days · %d active %s",
			s.Measured.TodayAssists,
			s.Measured.Last7DaysAssists,
			s.Measured.ActiveDays,
			pluralWord(s.Measured.ActiveDays, "day")))
	}
	if s.Measured.WorktreesServed > 0 {
		row("worktrees", fmt.Sprintf("%d %s",
			s.Measured.WorktreesServed,
			pluralWord(s.Measured.WorktreesServed, "worktree")))
	}
	if evLine := formatEvidenceTotals(s.Measured.EvidenceTotals); evLine != "" {
		row("evidence", evLine)
	}
	if s.Measured.HumanOps > 0 {
		row("human CLI ops", fmt.Sprintf("%d %s",
			s.Measured.HumanOps,
			display.Dim("(tracked separately from agent assists)")))
	}
	if len(s.Estimated.Breakdown) > 0 {
		var parts []string
		for _, item := range s.Estimated.Breakdown {
			parts = append(parts, fmt.Sprintf("%s (%d)", shortActionName(item.Action), item.Count))
		}
		row("actions", strings.Join(parts, " · "))
	}

	// Estimated savings block.
	fmt.Fprintln(w)
	fmt.Fprintf(w, "  %s  %s\n",
		display.Bold("Estimated savings"),
		display.Dim("model: "+s.Estimated.Model))
	estParts := []string{
		display.Green("~"+impact.FormatTokens(s.Estimated.TokensSaved)) + " tokens",
		display.Green("~"+impact.FormatSteps(s.Estimated.StepsSaved)) + " steps",
		display.Green("~"+impact.FormatDuration(s.Estimated.SecondsSaved)) + " time",
	}
	if s.Estimated.EstimatedUSD != nil {
		estParts = append(estParts, display.Green(fmt.Sprintf("~$%.2f", *s.Estimated.EstimatedUSD))+
			display.Dim(fmt.Sprintf(" (@$%.2f/1M)", s.Estimated.USDPerMillionTokens)))
	}
	fmt.Fprintf(w, "    %s\n", strings.Join(estParts, "  ·  "))

	if explain {
		fmt.Fprintln(w)
		printStatsExplain(w, s)
	} else {
		fmt.Fprintln(w)
		fmt.Fprintln(w, "  "+display.Dim("Estimates scale with local measured evidence (not billed token telemetry)."))
		fmt.Fprintln(w, "  "+display.Dim("Inspect formula: `oberth stats --explain` · Customize: `impact:` in `oberth config edit`"))
	}
}

func printStatsExplain(w io.Writer, s impact.Summary) {
	fmt.Fprintf(w, "  %s\n", display.Bold("Baseline weights & evidence scaling"))
	fmt.Fprintf(w, "    %s  %s  %s  %s  %s\n",
		display.Dim(display.PadDisplay("ACTION", 18)),
		display.Dim(display.PadDisplay("BASE TOK", 9)),
		display.Dim(display.PadDisplay("STEPS", 6)),
		display.Dim(display.PadDisplay("SEC", 6)),
		display.Dim("BASIS"))
	for _, entry := range impact.DefaultWeights(loadedConfig.Impact) {
		fmt.Fprintf(w, "    %s  %s  %s  %s  %s\n",
			display.PadDisplay(entry.Action, 18),
			display.PadDisplay(fmt.Sprintf("%d", entry.Tokens), 9),
			display.PadDisplay(fmt.Sprintf("%.1f", entry.Steps), 6),
			display.PadDisplay(fmt.Sprintf("%.0fs", entry.Seconds), 6),
			display.Dim(entry.Basis))
	}
	fmt.Fprintln(w)
	fmt.Fprintln(w, "  "+display.Dim("Evidence multipliers: bytes_saved/4 tokens · +250 tok/+0.25 step per extra service · +3500 tok per root cause · +1200 tok per collapsed downstream service · +3500 tok per inline alert."))
	fmt.Fprintln(w, "  "+display.Dim("Override any action weight or set $/1M rate under `impact:` in "+shortPath(paths.ConfigPath())))
}

func formatEvidenceTotals(ev map[string]int64) string {
	var parts []string
	if n := ev[impact.MetricRootCauses]; n > 0 {
		parts = append(parts, fmt.Sprintf("%d root %s collapsed", n, pluralWord(int(n), "cause")))
	}
	if n := ev[impact.MetricImpacted]; n > 0 {
		parts = append(parts, fmt.Sprintf("%d downstream %s traced", n, pluralWord(int(n), "service")))
	}
	if n := ev[impact.MetricAlerts]; n > 0 {
		parts = append(parts, fmt.Sprintf("%d inline %s", n, pluralWord(int(n), "alert")))
	}
	if n := ev[impact.MetricBytesSaved]; n > 0 {
		parts = append(parts, impact.FormatBytes(n)+" payload avoided")
	}
	if n := ev[impact.MetricPortsReleased]; n > 0 {
		parts = append(parts, fmt.Sprintf("%d %s released", n, pluralWord(int(n), "port")))
	}
	return strings.Join(parts, " · ")
}

func formatChannelBreakdown(byChannel map[string]int) string {
	var parts []string
	if n := byChannel[impact.ChannelMCP]; n > 0 {
		parts = append(parts, fmt.Sprintf("%d mcp", n))
	}
	if n := byChannel[impact.ChannelHook]; n > 0 {
		parts = append(parts, fmt.Sprintf("%d hooks", n))
	}
	if n := byChannel[impact.ChannelCLIJSON]; n > 0 {
		parts = append(parts, fmt.Sprintf("%d cli --json", n))
	}
	if len(parts) == 0 {
		return ""
	}
	return "  " + display.Dim("("+strings.Join(parts, " · ")+")")
}

func shortActionName(action string) string {
	switch action {
	case impact.ActionInspect:
		return "inspect"
	case impact.ActionInspectDelta:
		return "delta inspect"
	case impact.ActionLogsFirstError:
		return "first-error logs"
	case impact.ActionLogsTail:
		return "logs"
	case impact.ActionHookPostTool:
		return "mid-turn alerts"
	case impact.ActionHookStop:
		return "stop guards"
	default:
		return action
	}
}
