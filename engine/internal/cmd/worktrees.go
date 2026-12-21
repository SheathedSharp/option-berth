package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"

	attnengine "github.com/sheathedsharp/option-berth/engine/internal/attn/engine"
	"github.com/sheathedsharp/option-berth/engine/internal/display"
	"github.com/sheathedsharp/option-berth/engine/internal/git"
	"github.com/sheathedsharp/option-berth/engine/internal/groups"
	"github.com/sheathedsharp/option-berth/engine/internal/impact"
	"github.com/sheathedsharp/option-berth/engine/internal/paths"
	"github.com/sheathedsharp/option-berth/engine/internal/runtimesvc/client"
	"github.com/sheathedsharp/option-berth/engine/internal/runtimesvc/rpc"
	"github.com/sheathedsharp/option-berth/engine/internal/state"
	"github.com/sheathedsharp/option-berth/engine/internal/store"
	"github.com/spf13/cobra"
)

var (
	worktreesJSONFlag bool
	worktreesGoneFlag bool
)

// worktreesCmd is the read-only half of the worktree lifecycle: which
// `${worktree}` identities this runtime service has seen, and which of their checkouts
// are gone. It never deletes a database, a data directory or a ledger row;
// removing data stays a person's decision.
var worktreesCmd = &cobra.Command{
	Use:     "worktrees",
	Short:   "Overview of all worktrees: services, ports, alerts, and gone checkouts",
	GroupID: commandGroupFacts,
	Long: "Read-only overview of every `${worktree}` identity this machine has recorded,\n" +
		"joined at read time with live service counts, active ports, branches, and\n" +
		"persisted Attention alerts when available. A row outlives its directory: after\n" +
		"a worktree is deleted or moved, the identity still names the database or data\n" +
		"directory built from it (`app_${worktree}`, `.data/${worktree}`).\n\n" +
		"`--gone` keeps only identities whose checkout no longer exists at the recorded\n" +
		"path. The command is read-only: it never starts the runtime service, never\n" +
		"removes ledger rows or data, and never stops a process. Use\n" +
		"`oberth down --identity <wt_...>` to stop services left running by a gone checkout.",
	Args: cobra.NoArgs,
	RunE: worktreesRun,
}

func init() {
	worktreesCmd.Flags().BoolVar(&worktreesJSONFlag, "json", false, "Output as JSON")
	worktreesCmd.Flags().BoolVar(&worktreesGoneFlag, "gone", false,
		"Only identities whose checkout no longer exists")
	rootCmd.AddCommand(worktreesCmd)
}

// worktreeIdentityRow is one line of the public document. Existence is a
// filesystem fact read now, not a stored flag: a checkout that comes back at
// the same path has the same identity again. Runtime fields (status, service
// counts, ports) are joined at read time from groups.list and omitted when no
// runtime service answers; health and open_alerts come from persisted Attention
// notes when present and are omitted otherwise.
type worktreeIdentityRow struct {
	Identity string `json:"identity"`
	Root     string `json:"root"`
	Group    string `json:"group,omitempty"`
	Branch   string `json:"branch,omitempty"`
	Exists   bool   `json:"exists"`
	LastSeen string `json:"last_seen,omitempty"`
	Status   string `json:"status,omitempty"`
	// RunningServices is how many declared services are running for this
	// identity now. It is absent when no runtime service answered: the ledger does not
	// store runtime facts, and zero would claim a measurement the command did
	// not make.
	RunningServices  *int   `json:"running_services,omitempty"`
	DeclaredServices *int   `json:"declared_services,omitempty"`
	Ports            []int  `json:"ports,omitempty"`
	Health           string `json:"health,omitempty"`
	OpenAlerts       *int   `json:"open_alerts,omitempty"`
	StateBranches    *int   `json:"state_branches,omitempty"`
	StateDeltaBytes  *int64 `json:"state_delta_bytes,omitempty"`
}

type worktreesDocument struct {
	Worktrees        []worktreeIdentityRow `json:"worktrees"`
	runtimeReachable bool
	runtimeNote      string
}

type worktreeRuntimeFact struct {
	Branch           string
	Status           string
	RunningServices  int
	DeclaredServices int
	Ports            []int
}

func worktreesRun(cmd *cobra.Command, _ []string) error {
	doc, err := execWorktrees(cmd.Context(), worktreesExecOpts{
		Gone:             worktreesGoneFlag,
		NoRuntimeService: noRuntimeServiceFlag,
	})
	if err != nil {
		return err
	}
	if worktreesJSONFlag {
		recordImpact(impact.Event{
			Action:   impact.ActionWorktrees,
			Channel:  impact.ChannelCLIJSON,
			Evidence: map[string]int64{impact.MetricServices: int64(len(doc.Worktrees))},
		})
		return printJSON(doc)
	}
	printWorktrees(os.Stdout, doc.Worktrees, worktreesDisplayOpts{
		GoneOnly:         worktreesGoneFlag,
		RuntimeReachable: doc.runtimeReachable,
		RuntimeNote:      doc.runtimeNote,
		CurrentRoot:      currentWorktreeRoot(),
	})
	return nil
}

// worktreeRuntimeFactsByIdentityWith asks the runtime service for live group
// facts per `${worktree}` identity. The ledger is the authority on identity;
// this is a read-time join against group facts. No runtime service means no
// entries and reachable=false, so JSON omits runtime fields rather than
// claiming a zero the command did not observe.
func worktreeRuntimeFactsByIdentityWith(ctx context.Context, noRuntimeService bool) (map[string]worktreeRuntimeFact, bool, string) {
	if noRuntimeService {
		return nil, false, ""
	}
	c, err := dialRuntimeService(ctx)
	if err != nil {
		var mismatch *client.ProtocolMismatchError
		if errors.As(err, &mismatch) {
			return nil, false, mismatch.Error()
		}
		return nil, false, ""
	}
	defer c.Close()
	var listed rpc.GroupsListResult
	if err := c.Call(ctx, "groups.list", rpc.Empty{}, &listed); err != nil {
		return nil, false, ""
	}
	return aggregateWorktreeGroups(listed.Groups), true, ""
}

func aggregateWorktreeGroups(list []state.Group) map[string]worktreeRuntimeFact {
	type accum struct {
		branch   string
		status   string
		groups   int
		running  int
		declared int
		ports    map[int]struct{}
	}
	byID := make(map[string]*accum, len(list))
	for _, g := range list {
		if g.Identity == "" {
			continue
		}
		acc := byID[g.Identity]
		if acc == nil {
			acc = &accum{ports: map[int]struct{}{}}
			byID[g.Identity] = acc
		}
		acc.groups++
		if acc.branch == "" && g.Branch != "" {
			acc.branch = g.Branch
		}
		if acc.groups == 1 {
			acc.status = g.Status
		}
		acc.running += g.RunningServices
		acc.declared += len(g.Services)
		for _, p := range g.Members {
			if p > 0 {
				acc.ports[p] = struct{}{}
			}
		}
		for _, svc := range g.Services {
			if svc.Running && svc.PortActual != nil && *svc.PortActual > 0 {
				acc.ports[*svc.PortActual] = struct{}{}
			}
		}
	}
	out := make(map[string]worktreeRuntimeFact, len(byID))
	for id, acc := range byID {
		status := acc.status
		if acc.groups > 1 || status == "" {
			switch {
			case acc.running == 0:
				status = "stopped"
			case acc.declared > 0 && acc.running >= acc.declared:
				status = "running"
			default:
				status = "partial"
			}
		}
		var ports []int
		if len(acc.ports) > 0 {
			ports = make([]int, 0, len(acc.ports))
			for p := range acc.ports {
				ports = append(ports, p)
			}
			sort.Ints(ports)
		}
		out[id] = worktreeRuntimeFact{
			Branch:           acc.branch,
			Status:           status,
			RunningServices:  acc.running,
			DeclaredServices: acc.declared,
			Ports:            ports,
		}
	}
	return out
}

// offlineWorktreeBranch reads a checkout's Git HEAD directly when the runtime
// service did not already report one. It verifies the located git root matches
// the recorded checkout root so a non-git directory inside another repository
// never claims the parent repository's branch.
func offlineWorktreeBranch(root string) string {
	co, ok := groups.Locate(root)
	if !ok {
		return ""
	}
	if co.Root != groups.Canonical(root) {
		return ""
	}
	return co.Branch()
}

// worktreeNotesSummary reads persisted Attention notes for one worktree root
// without writing or deriving a live Runtime World. Absent notes stay nil/"".
func worktreeNotesSummary(root string) (string, *int) {
	if root == "" {
		return "", nil
	}
	ns := attnengine.NoteStore{Home: paths.Dir()}
	doc, err := ns.Load(root)
	if err != nil || (len(doc.Notes) == 0 && doc.WorldRevision == "") {
		return "", nil
	}
	active := len(attnengine.ActiveNotes(doc))
	return string(doc.WorldHealth), &active
}

// checkoutExists is the only definition of "gone" this command uses: the
// recorded root is no longer a directory at that path.
func checkoutExists(root string) bool {
	if root == "" {
		return false
	}
	info, err := os.Stat(root)
	return err == nil && info.IsDir()
}

type worktreesDisplayOpts struct {
	GoneOnly         bool
	RuntimeReachable bool
	RuntimeNote      string
	CurrentRoot      string
}

func currentWorktreeRoot() string {
	cwd, err := os.Getwd()
	if err != nil {
		return ""
	}
	if co, ok := groups.Locate(cwd); ok {
		return co.Root
	}
	if _, r := projectAt(cwd); r != "" {
		return groups.Canonical(r)
	}
	return ""
}

func printWorktrees(out io.Writer, rows []worktreeIdentityRow, opts worktreesDisplayOpts) {
	if len(rows) == 0 {
		if opts.GoneOnly {
			fmt.Fprintln(out, display.Dim("No worktree identities have a missing checkout."))
			return
		}
		fmt.Fprintln(out, display.Dim("No worktree identities recorded yet; the runtime service records one when it sees a manifest."))
		return
	}

	presentCount, goneCount := 0, 0
	for _, row := range rows {
		if row.Exists {
			presentCount++
		} else {
			goneCount++
		}
	}

	if opts.GoneOnly {
		fmt.Fprintf(out, "%s %s\n\n", display.Bold("Gone worktrees"), display.Dim(fmt.Sprintf("(%d)", len(rows))))
	} else {
		var parts []string
		if presentCount > 0 {
			parts = append(parts, fmt.Sprintf("%d present", presentCount))
		}
		if goneCount > 0 {
			parts = append(parts, fmt.Sprintf("%d gone", goneCount))
		}
		fmt.Fprintf(out, "%s %s\n\n", display.Bold("Worktrees"), display.Dim("· "+strings.Join(parts, ", ")))
	}

	type renderedRow struct {
		glyph  string
		name   string
		branch string
		state  string
		ports  string
		alerts string
		meta   string
	}
	rendered := make([]renderedRow, 0, len(rows))
	nameW := display.DisplayWidth("WORKTREE")
	branchW := display.DisplayWidth("BRANCH")
	stateW := display.DisplayWidth("STATE")
	portsW := display.DisplayWidth("PORTS")

	for _, row := range rows {
		isHere := opts.CurrentRoot != "" && row.Root != "" && groups.Canonical(row.Root) == opts.CurrentRoot
		nameCell := display.Dim(row.Identity)
		if row.Group != "" {
			nameCell = display.Bold(row.Group)
		}
		if isHere {
			nameCell += display.Dim(" (here)")
		}

		branchCell := display.Dim("—")
		if row.Branch != "" {
			branchCell = clipWithEllipsis(row.Branch, 24)
		}

		glyph, stateCell := formatWorktreeState(row)
		portsCell := formatWorktreePorts(row.Ports)
		alertsCell := formatWorktreeAlerts(row)
		meta := row.Identity
		if row.Root != "" {
			meta += " · " + shortPath(row.Root)
		}

		if w := display.DisplayWidth(nameCell); w > nameW {
			nameW = w
		}
		if w := display.DisplayWidth(branchCell); w > branchW {
			branchW = w
		}
		if w := display.DisplayWidth(stateCell); w > stateW {
			stateW = w
		}
		if w := display.DisplayWidth(portsCell); w > portsW {
			portsW = w
		}
		rendered = append(rendered, renderedRow{
			glyph:  glyph,
			name:   nameCell,
			branch: branchCell,
			state:  stateCell,
			ports:  portsCell,
			alerts: alertsCell,
			meta:   meta,
		})
	}

	fmt.Fprintf(out, "  %s  %s  %s  %s  %s\n",
		display.Dim(display.PadDisplay("WORKTREE", nameW)),
		display.Dim(display.PadDisplay("BRANCH", branchW)),
		display.Dim(display.PadDisplay("STATE", stateW)),
		display.Dim(display.PadDisplay("PORTS", portsW)),
		display.Dim("ALERTS"),
	)
	for _, r := range rendered {
		fmt.Fprintf(out, "%s %s  %s  %s  %s  %s\n",
			r.glyph,
			display.PadDisplay(r.name, nameW),
			display.PadDisplay(r.branch, branchW),
			display.PadDisplay(r.state, stateW),
			display.PadDisplay(r.ports, portsW),
			r.alerts,
		)
		fmt.Fprintf(out, "  %s\n", display.Dim(r.meta))
	}

	var hints []string
	for _, row := range rows {
		if !row.Exists && row.RunningServices != nil && *row.RunningServices > 0 {
			hints = append(hints, fmt.Sprintf("  %s  oberth down --identity %s", display.Yellow("stop gone:"), row.Identity))
		}
	}
	alertHints := 0
	for _, row := range rows {
		if row.OpenAlerts == nil || *row.OpenAlerts <= 0 {
			continue
		}
		if alertHints >= 2 {
			hints = append(hints, fmt.Sprintf("  %s", display.Dim("more worktrees have open alerts; pass --project <path> to oberth attn notes")))
			break
		}
		isHere := opts.CurrentRoot != "" && row.Root != "" && groups.Canonical(row.Root) == opts.CurrentRoot
		cmdText := "oberth attn notes"
		if !isHere && row.Root != "" {
			cmdText += " --project " + shortPath(row.Root)
		}
		hints = append(hints, fmt.Sprintf("  %s  %s", display.Dim(display.PadDisplay("alerts:", 10)), cmdText))
		alertHints++
	}
	if !opts.RuntimeReachable && !opts.GoneOnly && presentCount > 0 {
		note := opts.RuntimeNote
		if note == "" {
			note = "runtime service not reached — live service counts and ports omitted"
		}
		hints = append(hints, fmt.Sprintf("  %s", display.Dim(note)))
	}
	if len(hints) > 0 {
		fmt.Fprintln(out)
		for _, h := range hints {
			fmt.Fprintln(out, h)
		}
	}
}

func formatWorktreeState(row worktreeIdentityRow) (glyph, text string) {
	if !row.Exists {
		if row.RunningServices != nil && *row.RunningServices > 0 {
			return display.Red("✗"), display.Red(fmt.Sprintf("gone · %d running", *row.RunningServices))
		}
		return display.Yellow("✗"), display.Yellow("checkout gone")
	}

	hasAlerts := row.OpenAlerts != nil && *row.OpenAlerts > 0
	if row.RunningServices != nil {
		countPrefix := ""
		switch {
		case row.DeclaredServices != nil && *row.DeclaredServices > 0:
			countPrefix = fmt.Sprintf("%d/%d", *row.RunningServices, *row.DeclaredServices)
		case *row.RunningServices > 0:
			countPrefix = fmt.Sprintf("%d", *row.RunningServices)
		}
		verdict := row.Health
		if verdict == "" {
			verdict = row.Status
		}
		if verdict == "" {
			verdict = "present"
		}
		label := verdict
		if countPrefix != "" {
			label = countPrefix + " " + verdict
		}
		return colorWorktreeVerdict(verdict, label, *row.RunningServices, hasAlerts)
	}

	if row.Health != "" {
		return colorWorktreeVerdict(row.Health, row.Health, 0, hasAlerts)
	}
	if hasAlerts {
		return display.Yellow("▲"), display.Yellow("present")
	}
	return display.Dim("○"), display.Dim("present")
}

func colorWorktreeVerdict(verdict, label string, running int, hasAlerts bool) (glyph, text string) {
	switch verdict {
	case "broken":
		return display.Red("▲"), display.Red(label)
	case "degraded", "drifted", "starting", "blind", "partial":
		return display.Yellow("▲"), display.Yellow(label)
	case "healthy":
		if hasAlerts {
			return display.Yellow("▲"), display.Yellow(label)
		}
		return display.Green("●"), display.Green(label)
	case "running":
		if hasAlerts {
			return display.Yellow("▲"), display.Yellow(label)
		}
		if running > 0 {
			return display.Green("●"), display.Green(label)
		}
		return display.Dim("○"), display.Dim(label)
	default:
		if hasAlerts {
			return display.Yellow("▲"), display.Yellow(label)
		}
		return display.Dim("○"), display.Dim(label)
	}
}

func formatWorktreePorts(ports []int) string {
	if len(ports) == 0 {
		return display.Dim("—")
	}
	const maxShown = 3
	shown := len(ports)
	if shown > maxShown {
		shown = maxShown
	}
	parts := make([]string, 0, shown)
	for _, p := range ports[:shown] {
		parts = append(parts, fmt.Sprintf(":%d", p))
	}
	out := strings.Join(parts, ", ")
	if extra := len(ports) - shown; extra > 0 {
		out += " " + display.Dim(fmt.Sprintf("+%d", extra))
	}
	return out
}

func formatWorktreeAlerts(row worktreeIdentityRow) string {
	if row.OpenAlerts == nil || *row.OpenAlerts <= 0 {
		return display.Dim("—")
	}
	label := fmt.Sprintf("%d open", *row.OpenAlerts)
	if row.Health == "broken" {
		return display.Red(label)
	}
	return display.Yellow(label)
}

func clipWithEllipsis(s string, width int) string {
	if display.DisplayWidth(s) <= width {
		return s
	}
	if width <= 1 {
		return display.ClipDisplay(s, width)
	}
	return display.ClipDisplay(s, width-1) + "…"
}

// resolveWorktree canonicalizes the checkout root a directory belongs to.
// Git decides first; a directory holding oberth.yaml outside git still resolves
// to its manifest directory.
func resolveWorktree(dir string) (string, error) {
	root := git.Root(dir)
	if root == "" {
		if _, r := projectAt(dir); r != "" {
			root = r
		}
	}
	if root == "" {
		return "", failHint("not_found",
			fmt.Sprintf("no git checkout at or above %s", shortPath(dir)),
			"run this from a worktree, or pass --project <path>")
	}
	clean, err := store.CleanRoot(root)
	if err != nil {
		return "", fail("invalid_params", "%v", err)
	}
	return clean, nil
}
