package cmd

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/sheathedsharp/option-berth/engine/internal/display"
	"github.com/sheathedsharp/option-berth/engine/internal/impact"
	"github.com/sheathedsharp/option-berth/engine/internal/runtimecore"
	"github.com/sheathedsharp/option-berth/engine/internal/runtimesvc/rpc"
	"github.com/spf13/cobra"
)

var runtimeInspectJSONFlag bool

var runtimeInspectCmd = &cobra.Command{
	Use:   "inspect [path]",
	Short: "One worktree's runtime world: services, drifts, root causes and next actions",
	Long: "Read the Runtime World for a worktree: each declared service's lifecycle state,\n" +
		"the drift between the declaration and the run, and the causal diagnosis that\n" +
		"collapses a dependency cascade into the failure that started it.\n\n" +
		"The world is reduced from the facts `status` already collects, so it works with\n" +
		"or without a running Runtime Service. With the service up, its loop signals are\n" +
		"joined in; with it down, the document is still a complete local read.\n\n" +
		"With --json the Runtime World is printed as one document. The human view\n" +
		"orders the same facts as a health verdict, a service table, root causes with the\n" +
		"services they impact, and the next actions in priority order.",
	Args: cobra.MaximumNArgs(1),
	RunE: runRuntimeInspect,
}

func init() {
	runtimeInspectCmd.Flags().BoolVar(&runtimeInspectJSONFlag, "json", false, "Output as JSON")
	runtimeCmd.AddCommand(runtimeInspectCmd)
}

func runRuntimeInspect(cmd *cobra.Command, args []string) error {
	dir, err := statusDir(args)
	if err != nil {
		return err
	}
	inspected, err := execInspect(cmd.Context(), inspectExecOpts{
		WorktreeDir:      dir,
		NoRuntimeService: noRuntimeServiceFlag,
	})
	if err != nil {
		return err
	}
	world := inspected.World
	if runtimeInspectJSONFlag {
		ev := map[string]int64{}
		if n := len(world.Services); n > 0 {
			ev[impact.MetricServices] = int64(n)
		}
		if rc := len(world.Diagnosis.RootCauses); rc > 0 {
			ev[impact.MetricRootCauses] = int64(rc)
		}
		imp := 0
		for _, cause := range world.Diagnosis.RootCauses {
			imp += len(cause.Impacted)
		}
		if imp > 0 {
			ev[impact.MetricImpacted] = int64(imp)
		}
		recordImpact(impact.Event{
			Action:       impact.ActionInspect,
			Channel:      impact.ChannelCLIJSON,
			WorktreeRoot: world.Worktree.Root,
			Evidence:     ev,
		})
		return printJSON(world)
	}
	printRuntimeInspect(world)
	return nil
}

// runtimeInspectWorld is the read behind the command: the status document's
// facts, bounded first errors, and the Runtime Service's loop signals when it
// has the capability. The reduction itself is pure.
func runtimeInspectWorld(ctx context.Context, dir string) (runtimecore.World, error) {
	doc, err := buildStatusDocument(ctx, dir, false, nil)
	if err != nil {
		return runtimecore.World{}, err
	}
	return runtimeInspectWorldFromDoc(ctx, doc, noRuntimeServiceFlag)
}

// runtimeInspectWorldFromDoc reduces one status snapshot; loops join when allowed.
func runtimeInspectWorldFromDoc(ctx context.Context, doc statusDocument, noRuntimeService bool) (runtimecore.World, error) {
	firstErrors := runtimeInspectFirstErrors(doc)
	world := runtimecore.ReduceWorld(runtimecore.WorldInput{
		ObservedAt:    time.Now().UTC().Format(time.RFC3339),
		Group:         doc.Worktree,
		BlueprintRuns: doc.BlueprintRuns,
		Ports:         doc.worldPorts(),
		Observation:   doc.Observation,
		Exits:         inspectExitEvidence(doc),
		FirstErrors:   firstErrors,
		Loops:         runtimeInspectLoopsWith(ctx, doc.Worktree.Name, doc.Scope.Root, noRuntimeService),
		StateBranches: doc.stateBranches,
	})
	applyExternalDiagnosis(&world, doc.ExternalContainers, doc.PortConflicts)
	return world, nil
}

// runtimeInspectLoopsWith joins the Runtime Service's loop window when that service
// is up and announces the capability. A missing service, an older service or a
// failed call all mean the same thing here: no loop evidence, not an error.
func runtimeInspectLoopsWith(ctx context.Context, group, root string, noRuntimeService bool) []runtimecore.LoopSignal {
	client := dialOrNilWith(ctx, noRuntimeService)
	if client == nil {
		return nil
	}
	defer client.Close()
	if !slices.Contains(client.Hello().Capabilities, rpc.CapabilityRuntimeWorld) {
		return nil
	}
	var result rpc.RuntimeWorldReadResult
	if err := client.Call(ctx, "runtime.world.read", rpc.RuntimeWorldReadParams{
		Group: group, WorktreePath: root,
	}, &result); err != nil {
		return nil
	}
	return result.World.Diagnosis.Loops
}

// runtimeInspectFirstErrors reads the first error line of the newest failed run
// for each service. The read is bounded by the run's own log offset and one
// fixed byte budget, falling back to the run's bounded exit tail lines when the
// log file is missing, rotated or printed past the budget before failing.
func runtimeInspectFirstErrors(doc statusDocument) map[string]string {
	out := map[string]string{}
	seen := map[string]bool{}
	// A service's current last_exit names the generation whose error is still
	// relevant. An older failed run is history, even when it is in the bounded
	// exit list; reading its first error would attach stale evidence to a
	// service that is now running.
	current := map[string]string{}
	for _, service := range doc.Worktree.Services {
		if service.LastExit != nil {
			current[service.Name] = service.LastExit.RunID
		}
	}
	for _, run := range doc.Exits {
		if run.Name == "" || seen[run.Name] || !isFailureReason(run.Reason) {
			continue
		}
		if want, known := current[run.Name]; known && want != "" && run.ID != want {
			continue
		}
		seen[run.Name] = true
		offset := int64(0)
		if run.LogOffset != nil {
			offset = *run.LogOffset
		}
		if text := runtimecore.FirstErrorFromExit(run.LogPath, offset, run.LastLines); text != "" {
			out[run.Name] = text
		}
	}
	return out
}

func inspectExitEvidence(doc statusDocument) []runtimecore.ExitEvidence {
	out := make([]runtimecore.ExitEvidence, 0, len(doc.Exits))
	for _, run := range doc.Exits {
		code := 0
		if run.ExitCode != nil {
			code = *run.ExitCode
		}
		out = append(out, runtimecore.ExitEvidence{
			Service: run.Name, RunID: run.ID, Reason: run.Reason, Code: code,
			At: run.ExitedAt, LogPath: run.LogPath,
		})
	}
	return out
}

// inspectRuleWidth is how wide the section dividers draw. The human view has
// no terminal-size read of its own (a status read may be piped), so the rule is
// a fixed, modest width rather than a guess about the window.
const inspectRuleWidth = 64

// printRuntimeInspect is the human view: the same facts the JSON document
// carries, ordered from the worktree verdict down to the first action.
func printRuntimeInspect(world runtimecore.World) {
	head := display.Bold(world.Worktree.Group)
	if world.Worktree.Branch != "" {
		head += " " + display.Accent("["+world.Worktree.Branch+"]")
	}
	if world.Worktree.Root != "" {
		head += "  " + display.Dim(shortPath(world.Worktree.Root))
	}
	fmt.Println(head)
	fmt.Printf("  %s %s %s\n", display.PadDisplay(display.Dim("health"), 10),
		healthGlyph(world.Health), healthText(world.Health))
	if world.Coverage != runtimecore.CoverageObservable {
		fmt.Printf("  %s %s\n", display.PadDisplay(display.Dim("coverage"), 10), display.Yellow(world.Coverage))
	}
	if world.Diagnosis.Summary != "" {
		fmt.Printf("  %s %s\n", display.PadDisplay(display.Dim("summary"), 10), world.Diagnosis.Summary)
	}

	printRuntimeInspectServices(world)
	printRuntimeInspectStateBranches(world)
	printRuntimeInspectRootCauses(world)
	printRuntimeInspectLoops(world)
	printRuntimeInspectActions(world)
}

// inspectSection is the one divider-and-title shape every section below uses.
func inspectSection(title string) {
	fmt.Println()
	fmt.Printf("  %s\n", display.Rule(inspectRuleWidth))
	fmt.Printf("  %s\n", display.Bold(title))
}

func printRuntimeInspectServices(world runtimecore.World) {
	if len(world.Services) == 0 {
		return
	}
	inspectSection("services")
	fmt.Printf("  %s %s %s %s %s\n",
		display.PadDisplay(display.Dim("service"), 16),
		display.PadDisplay(display.Dim("state"), 14),
		display.PadDisplay(display.Dim("port"), 12),
		display.PadDisplay(display.Dim("health"), 10),
		display.Dim("drift"))
	for _, service := range world.Services {
		drifts := make([]string, 0, len(service.Drifts))
		for _, drift := range service.Drifts {
			drifts = append(drifts, string(drift.Kind))
		}
		driftText := "-"
		if len(drifts) > 0 {
			driftText = strings.Join(drifts, ", ")
		}
		fmt.Printf("  %s %s %s %s %s\n",
			// The glyph rides in the name cell: it is the row's verdict, and the
			// state column keeps its own word so the two channels agree.
			display.PadDisplay(lifecycleGlyph(service.State)+" "+service.Name, 16),
			display.PadDisplay(lifecycleText(service.State), 14),
			display.PadDisplay(portCell(service), 12),
			display.PadDisplay(healthCell(service), 10),
			driftText)
	}
}

func printRuntimeInspectStateBranches(world runtimecore.World) {
	if len(world.StateBranches) == 0 {
		return
	}
	inspectSection("state branches")
	fmt.Printf("  %s %s %s %s %s\n",
		display.PadDisplay(display.Dim("resource"), 16),
		display.PadDisplay(display.Dim("driver"), 12),
		display.PadDisplay(display.Dim("state"), 14),
		display.PadDisplay(display.Dim("port"), 10),
		display.Dim("detail"))
	for _, sb := range world.StateBranches {
		portText := "-"
		if sb.Port > 0 {
			portText = fmt.Sprint(sb.Port)
		}
		detail := sb.Detail
		if detail == "" && sb.BudgetStatus == "exceeded" {
			detail = "budget exceeded"
		}
		if detail == "" {
			detail = "-"
		}
		fmt.Printf("  %s %s %s %s %s\n",
			display.PadDisplay(sb.Name, 16),
			display.PadDisplay(sb.Driver, 12),
			display.PadDisplay(sb.State, 14),
			display.PadDisplay(portText, 10),
			detail)
	}
}

// printRuntimeInspectRootCauses draws each cause behind a vertical bar: the bar
// is what makes a cause and its evidence read as one block instead of four
// unrelated lines.
func printRuntimeInspectRootCauses(world runtimecore.World) {
	if len(world.Diagnosis.RootCauses) == 0 {
		return
	}
	inspectSection("root causes")
	for _, root := range world.Diagnosis.RootCauses {
		bar := display.Red("│")
		fmt.Printf("  %s %s · %s · %s\n", bar, display.Red(root.Service), root.Kind, root.Summary)
		if len(root.Impacted) > 0 {
			fmt.Printf("  %s   impacted: %s\n", bar, strings.Join(root.Impacted, ", "))
		}
		if root.FirstError != "" {
			fmt.Printf("  %s   first error: %s\n", bar, root.FirstError)
		}
		if root.Command != "" {
			fmt.Printf("  %s   next: %s\n", bar, display.Dim(root.Command))
		}
	}
}

func printRuntimeInspectLoops(world runtimecore.World) {
	if len(world.Diagnosis.Loops) == 0 {
		return
	}
	inspectSection("loops")
	for _, loop := range world.Diagnosis.Loops {
		fmt.Printf("  %s · %s · %s\n", loop.Service, loop.Kind, loop.Summary)
	}
}

func printRuntimeInspectActions(world runtimecore.World) {
	if len(world.Diagnosis.NextActions) == 0 {
		return
	}
	inspectSection("next")
	for _, action := range world.Diagnosis.NextActions {
		// The safety class is the permission the action needs, and colour is the
		// second channel: green may be run as-is, yellow restarts something
		// local, red needs the person's decision.
		fmt.Printf("  %d. %s %s\n", action.Priority, safetyLabel(action.Safety), action.Command)
	}
}

// safetyLabel paints one action's safety class. An unknown class stays plain:
// this build does not know what it permits.
func safetyLabel(safety string) string {
	switch safety {
	case runtimecore.SafetyReadOnly:
		return display.Green("[" + safety + "]")
	case runtimecore.SafetyLocalRestart:
		return display.Yellow("[" + safety + "]")
	case runtimecore.SafetyHumanDecision:
		return display.Red("[" + safety + "]")
	default:
		return "[" + safety + "]"
	}
}

// lifecycleGlyph is the row verdict for one service, matching the colour
// lifecycleText uses.
func lifecycleGlyph(state runtimecore.ServiceLifecycleState) string {
	switch state {
	case runtimecore.ServiceReady:
		return display.GlyphOK()
	case runtimecore.ServiceCrashed, runtimecore.ServiceCrashLoop, runtimecore.ServicePortConflict,
		runtimecore.ServiceDegraded:
		return display.GlyphErr()
	case runtimecore.ServiceStarting, runtimecore.ServiceBlockedByDep:
		return display.GlyphWarn()
	default:
		return display.GlyphIdle()
	}
}

func lifecycleText(state runtimecore.ServiceLifecycleState) string {
	switch state {
	case runtimecore.ServiceReady:
		return display.Green(string(state))
	case runtimecore.ServiceCrashed, runtimecore.ServiceCrashLoop, runtimecore.ServicePortConflict,
		runtimecore.ServiceDegraded:
		return display.Red(string(state))
	case runtimecore.ServiceStarting, runtimecore.ServiceBlockedByDep:
		return display.Yellow(string(state))
	default:
		return display.Dim(string(state))
	}
}

func portCell(service runtimecore.ServiceRuntime) string {
	if service.PortActual != nil {
		return fmt.Sprint(*service.PortActual)
	}
	if service.PortDeclared != nil {
		return "declared " + fmt.Sprint(*service.PortDeclared)
	}
	if service.PortAuto {
		return "auto"
	}
	return "-"
}

func healthCell(service runtimecore.ServiceRuntime) string {
	if service.Health == nil || service.Health.Status == "" {
		return "-"
	}
	switch service.Health.Status {
	case "ok":
		return display.Green(service.Health.Status)
	case "fail":
		return display.Red(service.Health.Status)
	default:
		return display.Yellow(service.Health.Status)
	}
}

// healthGlyph is the worktree verdict as a shape, so the header reads before
// the word is parsed.
func healthGlyph(health runtimecore.WorldHealth) string {
	switch health {
	case runtimecore.WorldHealthy:
		return display.GlyphOK()
	case runtimecore.WorldBroken:
		return display.GlyphErr()
	case runtimecore.WorldDegraded, runtimecore.WorldDrifted, runtimecore.WorldBlind:
		return display.GlyphWarn()
	default:
		return display.GlyphIdle()
	}
}

func healthText(health runtimecore.WorldHealth) string {
	switch health {
	case runtimecore.WorldHealthy:
		return display.Green(string(health))
	case runtimecore.WorldBroken:
		return display.Red(string(health))
	case runtimecore.WorldDegraded, runtimecore.WorldDrifted, runtimecore.WorldBlind:
		return display.Yellow(string(health))
	default:
		return display.Dim(string(health))
	}
}
