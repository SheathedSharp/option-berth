package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	attnengine "github.com/sheathedsharp/option-berth/engine/internal/attn/engine"
	"github.com/sheathedsharp/option-berth/engine/internal/display"
	"github.com/sheathedsharp/option-berth/engine/internal/git"
	"github.com/sheathedsharp/option-berth/engine/internal/groups"
	"github.com/sheathedsharp/option-berth/engine/internal/impact"
	"github.com/sheathedsharp/option-berth/engine/internal/mcp"
	"github.com/sheathedsharp/option-berth/engine/internal/paths"
	"github.com/sheathedsharp/option-berth/engine/internal/runtimesvc/client"
	"github.com/sheathedsharp/option-berth/engine/internal/runtimesvc/rpc"
	"github.com/sheathedsharp/option-berth/engine/internal/state"
	"github.com/sheathedsharp/option-berth/engine/internal/store"
	"github.com/sheathedsharp/option-berth/engine/internal/terminal"
	"github.com/spf13/cobra"
)

var (
	worktreesJSONFlag  bool
	worktreesGoneFlag  bool
	worktreesAllFlag   bool
	worktreesNoTUIFlag bool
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
		"joined at read time with live service counts, active ports, branches, state\n" +
		"branches, and persisted Attention alerts when available. A row outlives its\n" +
		"directory: after a worktree is deleted or moved, the identity still names the\n" +
		"database or data directory built from it (`app_${worktree}`, `.data/${worktree}`).\n\n" +
		"On an interactive terminal, `oberth worktrees` opens a live read-only TUI\n" +
		"explorer with Active/All/Gone tabs, incremental `/` filtering, and `Enter`\n" +
		"service inspection. Pass `--no-tui` (or pipe stdout) for the aligned static\n" +
		"table, `--all` (`-a`) to include idle gone checkouts in static output, or\n" +
		"`--gone` to view only identities whose checkout no longer exists.\n\n" +
		"The command is strictly read-only: it never starts the runtime service, never\n" +
		"removes ledger rows or data, and never stops a process. Use\n" +
		"`oberth down --identity <wt_...>` to stop services left running by a gone checkout.",
	Args: cobra.NoArgs,
	RunE: worktreesRun,
}

func init() {
	worktreesCmd.Flags().BoolVar(&worktreesJSONFlag, "json", false, "Output as JSON")
	worktreesCmd.Flags().BoolVar(&worktreesGoneFlag, "gone", false,
		"Only identities whose checkout no longer exists")
	worktreesCmd.Flags().BoolVarP(&worktreesAllFlag, "all", "a", false,
		"Include idle gone checkouts in static output (or start TUI on All tab)")
	worktreesCmd.Flags().BoolVar(&worktreesNoTUIFlag, "no-tui", false,
		"Print the static aligned table even on an interactive terminal")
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
	RunningServices    *int                    `json:"running_services,omitempty"`
	DeclaredServices   *int                    `json:"declared_services,omitempty"`
	ManifestPresent    *bool                   `json:"manifest_present,omitempty"`
	Ports              []int                   `json:"ports,omitempty"`
	ExternalContainers []mcp.ExternalContainer `json:"external_containers,omitempty"`
	Health             string                  `json:"health,omitempty"`
	OpenAlerts         *int                    `json:"open_alerts,omitempty"`
	StateBranches      *int                    `json:"state_branches,omitempty"`
	StateDeltaBytes    *int64                  `json:"state_delta_bytes,omitempty"`
}

type worktreesDocument struct {
	StateInventoryError string                `json:"state_inventory_error,omitempty"`
	Worktrees           []worktreeIdentityRow `json:"worktrees"`
	runtimeReachable    bool
	runtimeNote         string
}

type worktreeRuntimeFact struct {
	Branch           string
	Status           string
	RunningServices  int
	DeclaredServices int
	Ports            []int
}

func validateWorktreesFlags() error {
	if worktreesGoneFlag && worktreesAllFlag {
		return usageError{errors.New("--gone and --all cannot be combined")}
	}
	return nil
}

func worktreesRun(cmd *cobra.Command, _ []string) error {
	if err := validateWorktreesFlags(); err != nil {
		return err
	}
	if worktreesJSONFlag {
		doc, err := execWorktrees(cmd.Context(), worktreesExecOpts{
			Gone:             worktreesGoneFlag,
			NoRuntimeService: noRuntimeServiceFlag,
		})
		if err != nil {
			return err
		}
		recordImpact(impact.Event{
			Action:   impact.ActionWorktrees,
			Channel:  impact.ChannelCLIJSON,
			Evidence: map[string]int64{impact.MetricServices: int64(len(doc.Worktrees))},
		})
		return printJSON(doc)
	}
	if worktreesTUIApplies(worktreesJSONFlag, worktreesNoTUIFlag) {
		return runWorktreesInteractive(cmd.Context(), noRuntimeServiceFlag, worktreesGoneFlag, worktreesAllFlag)
	}
	doc, err := execWorktrees(cmd.Context(), worktreesExecOpts{
		Gone:             worktreesGoneFlag,
		NoRuntimeService: noRuntimeServiceFlag,
	})
	if err != nil {
		return err
	}
	printWorktrees(os.Stdout, doc.Worktrees, worktreesDisplayOpts{
		GoneOnly:            worktreesGoneFlag,
		IncludeAll:          worktreesAllFlag,
		RuntimeReachable:    doc.runtimeReachable,
		RuntimeNote:         doc.runtimeNote,
		StateInventoryError: doc.StateInventoryError,
		CurrentRoot:         currentWorktreeRoot(),
		Width:               terminal.Width(),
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
	StateInventoryError string
	GoneOnly            bool
	IncludeAll          bool
	RuntimeReachable    bool
	RuntimeNote         string
	CurrentRoot         string
	Width               int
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

// ---------------------------------------------------------------------------
// Shared human classification, sorting, formatting, and responsive columns
// ---------------------------------------------------------------------------

func worktreeHasRunning(row worktreeIdentityRow) bool {
	return row.RunningServices != nil && *row.RunningServices > 0
}

func worktreeHasState(row worktreeIdentityRow) bool {
	return row.StateBranches != nil && *row.StateBranches > 0
}

func worktreeHasAlerts(row worktreeIdentityRow) bool {
	return row.OpenAlerts != nil && *row.OpenAlerts > 0
}

func worktreeIsActive(row worktreeIdentityRow, inventoryError string) bool {
	// Only hide gone checkouts after the inventory rules out retained state.
	return row.Exists || worktreeHasRunning(row) || worktreeHasState(row) || inventoryError != ""
}

func worktreeIsHere(row worktreeIdentityRow, currentRoot string) bool {
	return currentRoot != "" && row.Root != "" && groups.Canonical(row.Root) == currentRoot
}

// worktreeDisplayName picks the human label for a row without repeating the
// wt_ identity on both the title and metadata lines when Group is absent.
func worktreeDisplayName(row worktreeIdentityRow) string {
	if g := strings.TrimSpace(row.Group); g != "" {
		return g
	}
	if r := strings.TrimSpace(row.Root); r != "" {
		base := filepath.Base(filepath.Clean(r))
		if base != "" && base != "." && base != string(filepath.Separator) {
			return base
		}
	}
	return row.Identity
}

func worktreePriorityTier(row worktreeIdentityRow, currentRoot string) int {
	if row.Exists {
		if worktreeIsHere(row, currentRoot) {
			return 0
		}
		if row.Health == "broken" || worktreeHasAlerts(row) ||
			row.Health == "degraded" || row.Health == "drifted" || row.Status == "partial" {
			return 1
		}
		if worktreeHasRunning(row) {
			return 2
		}
		return 3
	}
	if worktreeHasRunning(row) {
		return 4
	}
	if worktreeHasState(row) {
		return 5
	}
	return 6
}

// sortWorktreesForHuman returns a copy of rows ordered by human urgency:
// current worktree first, then unhealthy/alerted present, running present,
// idle present, actionable gone (running or owning state branches), and
// finally idle gone checkouts newest-first.
func sortWorktreesForHuman(rows []worktreeIdentityRow, currentRoot string) []worktreeIdentityRow {
	out := append([]worktreeIdentityRow(nil), rows...)
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		ta, tb := worktreePriorityTier(a, currentRoot), worktreePriorityTier(b, currentRoot)
		if ta != tb {
			return ta < tb
		}
		if ta <= 4 {
			ra, rb := 0, 0
			if a.RunningServices != nil {
				ra = *a.RunningServices
			}
			if b.RunningServices != nil {
				rb = *b.RunningServices
			}
			if ra != rb {
				return ra > rb
			}
		}
		if ta == 5 {
			da, db := int64(0), int64(0)
			if a.StateDeltaBytes != nil {
				da = *a.StateDeltaBytes
			}
			if b.StateDeltaBytes != nil {
				db = *b.StateDeltaBytes
			}
			if da != db {
				return da > db
			}
		}
		if ta == 6 && a.LastSeen != b.LastSeen {
			return a.LastSeen > b.LastSeen
		}
		na, nb := strings.ToLower(worktreeDisplayName(a)), strings.ToLower(worktreeDisplayName(b))
		if na != nb {
			return na < nb
		}
		return a.Identity < b.Identity
	})
	return out
}

type worktreeColumns struct {
	nameW      int
	branchW    int
	stateW     int
	portsW     int
	alertsW    int
	dataW      int
	pathW      int
	showPorts  bool
	showAlerts bool
	showData   bool
	showPath   bool
}

func (c worktreeColumns) totalWidth() int {
	w := c.nameW + 2 + c.branchW + 2 + c.stateW
	if c.showPorts {
		w += 2 + c.portsW
	}
	if c.showAlerts {
		w += 2 + c.alertsW
	}
	if c.showData {
		w += 2 + c.dataW
	}
	if c.showPath {
		w += 2 + c.pathW
	}
	return w
}

// computeWorktreesColumns derives bounded, balanced column widths strictly
// from the visible rows and available display width so no single long entry
// creates dead voids or wraps onto the next terminal line. When includePath is
// true and spare horizontal room remains, a trailing PATH column absorbs the
// leftover width so same-named worktrees stay distinguishable on one line.
func computeWorktreesColumns(rows []worktreeIdentityRow, currentRoot string, availWidth int, includePath bool) worktreeColumns {
	if availWidth <= 0 {
		availWidth = 96
	}
	anyData := false
	nameW := display.DisplayWidth("WORKTREE")
	branchW := display.DisplayWidth("BRANCH")
	stateW := display.DisplayWidth("STATE")
	portsW := display.DisplayWidth("PORTS")
	alertsW := display.DisplayWidth("ALERTS")
	dataW := display.DisplayWidth("DATA")

	for _, row := range rows {
		label := worktreeDisplayName(row)
		if worktreeIsHere(row, currentRoot) {
			label += " (here)"
		}
		if w := display.DisplayWidth(label); w > nameW {
			nameW = w
		}
		if row.Branch != "" {
			if w := display.DisplayWidth(row.Branch); w > branchW {
				branchW = w
			}
		}
		_, stPlain := plainWorktreeState(row)
		if w := display.DisplayWidth(stPlain); w > stateW {
			stateW = w
		}
		if w := display.DisplayWidth(plainWorktreePorts(row.Ports)); w > portsW {
			portsW = w
		}
		if w := display.DisplayWidth(plainWorktreeAlerts(row)); w > alertsW {
			alertsW = w
		}
		if worktreeHasState(row) {
			anyData = true
			if w := display.DisplayWidth(plainWorktreeData(row)); w > dataW {
				dataW = w
			}
		}
	}

	// Cap columns proportionally so one outlier never creates 25-column gaps.
	maxName := clampInt(availWidth*32/100, 14, 28)
	maxBranch := clampInt(availWidth*20/100, 10, 18)
	if nameW > maxName {
		nameW = maxName
	}
	if nameW < 12 {
		nameW = 12
	}
	if branchW > maxBranch {
		branchW = maxBranch
	}
	if branchW < 8 {
		branchW = 8
	}
	if stateW > 18 {
		stateW = 18
	}
	if stateW < 9 {
		stateW = 9
	}
	if portsW > 22 {
		portsW = 22
	}
	if portsW < 5 {
		portsW = 5
	}
	if alertsW > 10 {
		alertsW = 10
	}
	if dataW > 16 {
		dataW = 16
	}

	cols := worktreeColumns{
		nameW:      nameW,
		branchW:    branchW,
		stateW:     stateW,
		portsW:     portsW,
		alertsW:    alertsW,
		dataW:      dataW,
		showPorts:  availWidth >= 54,
		showAlerts: availWidth >= 64,
		showData:   anyData && availWidth >= 82,
	}

	// Shrink gently until totalWidth fits within availWidth.
	for cols.totalWidth() > availWidth {
		excess := cols.totalWidth() - availWidth
		switch {
		case cols.showData && cols.dataW > 10:
			d := min(excess, cols.dataW-10)
			cols.dataW -= d
		case cols.showData:
			cols.showData = false
		case cols.showPorts && cols.portsW > 10:
			d := min(excess, cols.portsW-10)
			cols.portsW -= d
		case cols.branchW > 8:
			d := min(excess, cols.branchW-8)
			cols.branchW -= d
		case cols.nameW > 12:
			d := min(excess, cols.nameW-12)
			cols.nameW -= d
		case cols.showAlerts:
			cols.showAlerts = false
		case cols.showPorts:
			cols.showPorts = false
		case cols.stateW > 8:
			d := min(excess, cols.stateW-8)
			cols.stateW -= d
		case cols.branchW > 6:
			cols.branchW--
		case cols.nameW > 8:
			cols.nameW--
		default:
			return cols
		}
	}

	// In single-line TUI tables, allocate remaining horizontal space to PATH
	// whenever at least 14 cells remain so the table fills the frame cleanly.
	if includePath {
		if spare := availWidth - cols.totalWidth() - 2; spare >= 14 {
			cols.showPath = true
			cols.pathW = spare
		}
	}
	return cols
}

func clampInt(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func renderWorktreesHeaderRow(prefix string, cols worktreeColumns, pal display.Palette) string {
	var b strings.Builder
	b.WriteString(prefix)
	b.WriteString(pal.Dim(display.PadDisplay("WORKTREE", cols.nameW)))
	b.WriteString("  ")
	b.WriteString(pal.Dim(display.PadDisplay("BRANCH", cols.branchW)))
	b.WriteString("  ")
	b.WriteString(pal.Dim(display.PadDisplay("STATE", cols.stateW)))
	if cols.showPorts {
		b.WriteString("  ")
		b.WriteString(pal.Dim(display.PadDisplay("PORTS", cols.portsW)))
	}
	if cols.showAlerts {
		b.WriteString("  ")
		b.WriteString(pal.Dim(display.PadDisplay("ALERTS", cols.alertsW)))
	}
	if cols.showData {
		b.WriteString("  ")
		b.WriteString(pal.Dim(display.PadDisplay("DATA", cols.dataW)))
	}
	if cols.showPath {
		b.WriteString("  ")
		b.WriteString(pal.Dim("PATH"))
	}
	return strings.TrimRight(b.String(), " ")
}

func renderWorktreeTableRow(
	prefix string,
	row worktreeIdentityRow,
	isHere bool,
	selected bool,
	cols worktreeColumns,
	pal display.Palette,
) string {
	glyph, stateCell := formatWorktreeStatePal(row, cols.stateW, pal)
	nameCell := formatWorktreeNamePal(row, isHere, selected, cols.nameW, pal)
	branchCell := formatWorktreeBranchPal(row.Branch, cols.branchW, pal)
	portsCell := formatWorktreePortsPal(row.Ports, cols.portsW, pal)
	alertsCell := formatWorktreeAlertsPal(row, cols.alertsW, pal)
	dataCell := formatWorktreeDataPal(row, cols.dataW, pal)

	var b strings.Builder
	b.WriteString(prefix)
	b.WriteString(glyph)
	b.WriteString(" ")
	b.WriteString(display.PadDisplay(nameCell, cols.nameW))
	b.WriteString("  ")
	b.WriteString(display.PadDisplay(branchCell, cols.branchW))
	b.WriteString("  ")
	b.WriteString(display.PadDisplay(stateCell, cols.stateW))
	if cols.showPorts {
		b.WriteString("  ")
		b.WriteString(display.PadDisplay(portsCell, cols.portsW))
	}
	if cols.showAlerts {
		b.WriteString("  ")
		b.WriteString(display.PadDisplay(alertsCell, cols.alertsW))
	}
	if cols.showData {
		b.WriteString("  ")
		b.WriteString(display.PadDisplay(dataCell, cols.dataW))
	}
	if cols.showPath {
		b.WriteString("  ")
		if row.Root != "" {
			b.WriteString(pal.Dim(clipPathMiddle(shortPath(row.Root), cols.pathW)))
		} else {
			b.WriteString(pal.Dim("-"))
		}
	}
	return strings.TrimRight(b.String(), " ")
}

func formatWorktreeNamePal(row worktreeIdentityRow, isHere, selected bool, width int, pal display.Palette) string {
	base := worktreeDisplayName(row)
	suffix := ""
	if isHere {
		suffix = " (here)"
	}
	suffixW := display.DisplayWidth(suffix)
	nameBudget := width - suffixW
	if nameBudget < 4 {
		suffix = ""
		nameBudget = width
	}
	clipped := clipWithEllipsis(base, nameBudget)

	var styled string
	switch {
	case selected:
		styled = pal.Bold(clipped)
	case !row.Exists && worktreeHasRunning(row):
		styled = pal.Red(clipped)
	case !row.Exists && worktreeHasState(row):
		styled = pal.Yellow(clipped)
	case !row.Exists:
		styled = pal.Dim(clipped)
	default:
		styled = pal.Bold(clipped)
	}
	if suffix != "" {
		styled += pal.Accent(suffix)
	}
	return styled
}

func formatWorktreeBranchPal(branch string, width int, pal display.Palette) string {
	if strings.TrimSpace(branch) == "" {
		return pal.Dim("-")
	}
	return clipWithEllipsis(branch, width)
}

func plainWorktreeState(row worktreeIdentityRow) (kind, label string) {
	if !row.Exists {
		if worktreeHasRunning(row) {
			return "gone_running", fmt.Sprintf("gone · %d running", *row.RunningServices)
		}
		if worktreeHasState(row) {
			return "gone_state", "gone · state"
		}
		return "gone", "gone"
	}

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
		label = verdict
		if countPrefix != "" {
			label = countPrefix + " " + verdict
		}
		return verdict, label
	}

	if row.Health != "" {
		return row.Health, row.Health
	}
	return "present", "present"
}

func formatWorktreeStatePal(row worktreeIdentityRow, width int, pal display.Palette) (glyph, text string) {
	kind, label := plainWorktreeState(row)
	label = clipWithEllipsis(label, width)
	hasAlerts := worktreeHasAlerts(row)
	running := 0
	if row.RunningServices != nil {
		running = *row.RunningServices
	}

	switch kind {
	case "gone_running":
		return pal.Red("✗"), pal.Red(label)
	case "gone_state":
		return pal.Yellow("✗"), pal.Yellow(label)
	case "gone":
		return pal.Dim("✗"), pal.Dim(label)
	case "broken":
		return pal.Red("▲"), pal.Red(label)
	case "degraded", "drifted", "starting", "blind", "partial":
		return pal.Yellow("▲"), pal.Yellow(label)
	case "healthy":
		if hasAlerts {
			return pal.Yellow("▲"), pal.Yellow(label)
		}
		return pal.Green("●"), pal.Green(label)
	case "running":
		if hasAlerts {
			return pal.Yellow("▲"), pal.Yellow(label)
		}
		if running > 0 {
			return pal.Green("●"), pal.Green(label)
		}
		return pal.Dim("○"), pal.Dim(label)
	default:
		if hasAlerts {
			return pal.Yellow("▲"), pal.Yellow(label)
		}
		return pal.Dim("○"), pal.Dim(label)
	}
}

func plainWorktreePorts(ports []int) string {
	if len(ports) == 0 {
		return "-"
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
		out += fmt.Sprintf(" +%d", extra)
	}
	return out
}

func formatWorktreePortsPal(ports []int, width int, pal display.Palette) string {
	if len(ports) == 0 {
		return pal.Dim("-")
	}
	// Fit as many ports as fit cleanly inside width, ending with +N when clipped.
	for shown := min(len(ports), 3); shown >= 1; shown-- {
		parts := make([]string, 0, shown)
		for _, p := range ports[:shown] {
			parts = append(parts, fmt.Sprintf(":%d", p))
		}
		plain := strings.Join(parts, ", ")
		extra := len(ports) - shown
		if extra > 0 {
			suffix := fmt.Sprintf(" +%d", extra)
			if display.DisplayWidth(plain)+display.DisplayWidth(suffix) <= width {
				return plain + pal.Dim(suffix)
			}
			continue
		}
		if display.DisplayWidth(plain) <= width {
			return plain
		}
	}
	return clipWithEllipsis(plainWorktreePorts(ports), width)
}

func plainWorktreeAlerts(row worktreeIdentityRow) string {
	if !worktreeHasAlerts(row) {
		return "-"
	}
	return fmt.Sprintf("%d open", *row.OpenAlerts)
}

func formatWorktreeAlertsPal(row worktreeIdentityRow, width int, pal display.Palette) string {
	if !worktreeHasAlerts(row) {
		return pal.Dim("-")
	}
	label := clipWithEllipsis(plainWorktreeAlerts(row), width)
	if row.Health == "broken" {
		return pal.Red(label)
	}
	return pal.Yellow(label)
}

func plainWorktreeData(row worktreeIdentityRow) string {
	if !worktreeHasState(row) {
		return "-"
	}
	label := fmt.Sprintf("%d br", *row.StateBranches)
	if row.StateDeltaBytes != nil && *row.StateDeltaBytes > 0 {
		label += " · " + formatByteSize(*row.StateDeltaBytes)
	}
	return label
}

func formatWorktreeDataPal(row worktreeIdentityRow, width int, pal display.Palette) string {
	if !worktreeHasState(row) {
		return pal.Dim("-")
	}
	label := clipWithEllipsis(plainWorktreeData(row), width)
	if !row.Exists {
		return pal.Yellow(label)
	}
	return pal.Dim(label)
}

// ---------------------------------------------------------------------------
// Static table rendering (non-TTY, piped stdout, or --no-tui)
// ---------------------------------------------------------------------------

func printWorktrees(out io.Writer, rows []worktreeIdentityRow, opts worktreesDisplayOpts) {
	pal := display.Palette{Enabled: !display.NoColor}
	if opts.StateInventoryError != "" {
		fmt.Fprintln(out, pal.Yellow(opts.StateInventoryError))
	}
	if len(rows) == 0 {
		if opts.GoneOnly {
			fmt.Fprintln(out, pal.Dim("No worktree identities have a missing checkout."))
			return
		}
		fmt.Fprintln(out, pal.Dim("No worktree identities recorded yet; the runtime service records one when it sees a manifest."))
		return
	}

	sorted := sortWorktreesForHuman(rows, opts.CurrentRoot)

	presentCount, goneCount := 0, 0
	for _, row := range sorted {
		if row.Exists {
			presentCount++
		} else {
			goneCount++
		}
	}

	visible := sorted
	hiddenGone := 0
	if !opts.GoneOnly && !opts.IncludeAll {
		visible = make([]worktreeIdentityRow, 0, len(sorted))
		for _, row := range sorted {
			if worktreeIsActive(row, opts.StateInventoryError) {
				visible = append(visible, row)
			} else {
				hiddenGone++
			}
		}
	}

	if opts.GoneOnly {
		fmt.Fprintf(out, "%s %s\n", pal.Bold("Gone worktrees"), pal.Dim(fmt.Sprintf("· %d", len(sorted))))
	} else {
		var parts []string
		if presentCount > 0 {
			parts = append(parts, fmt.Sprintf("%d present", presentCount))
		}
		if goneCount > 0 {
			parts = append(parts, fmt.Sprintf("%d gone", goneCount))
		}
		fmt.Fprintf(out, "%s %s\n", pal.Bold("Worktrees"), pal.Dim("· "+strings.Join(parts, ", ")))
	}

	if len(visible) == 0 {
		fmt.Fprintln(out)
		fmt.Fprintf(out, "  %s\n",
			pal.Dim(fmt.Sprintf("No active worktrees right now (%d gone %s hidden — run `oberth worktrees --gone` to inspect).",
				hiddenGone, pluralWord(hiddenGone, "checkout"))))
		return
	}

	width := opts.Width
	if width <= 0 {
		width = 100
	}
	avail := width - 2
	if avail < 40 {
		avail = 40
	}
	cols := computeWorktreesColumns(visible, opts.CurrentRoot, avail, false)

	fmt.Fprintln(out)
	fmt.Fprintln(out, renderWorktreesHeaderRow("  ", cols, pal))
	fmt.Fprintf(out, "  %s\n", pal.Dim(strings.Repeat("─", cols.totalWidth())))

	metaBudget := width - 2
	if metaBudget < 32 {
		metaBudget = 32
	}
	for _, row := range visible {
		isHere := worktreeIsHere(row, opts.CurrentRoot)
		fmt.Fprintln(out, renderWorktreeTableRow("", row, isHere, false, cols, pal))
		fmt.Fprintf(out, "  %s\n", pal.Dim(formatWorktreeMetaLine(row, metaBudget)))
	}

	if hiddenGone > 0 {
		fmt.Fprintln(out)
		fmt.Fprintf(out, "  %s\n", pal.Dim(fmt.Sprintf("+ %d idle gone %s hidden · run `oberth worktrees --gone` (or `--all`) to inspect",
			hiddenGone, pluralWord(hiddenGone, "checkout"))))
	}

	var hints []string
	for _, row := range sorted {
		if !row.Exists && worktreeHasRunning(row) {
			hints = append(hints, fmt.Sprintf("  %s  oberth down --identity %s", pal.Yellow("stop gone:"), row.Identity))
		}
	}
	hasGoneState := false
	for _, row := range sorted {
		if !row.Exists && worktreeHasState(row) {
			hasGoneState = true
			break
		}
	}
	if hasGoneState && opts.StateInventoryError == "" {
		hints = append(hints, fmt.Sprintf("  %s  oberth state prune", pal.Yellow("prune data:")))
	}
	alertHints := 0
	for _, row := range sorted {
		if !worktreeHasAlerts(row) {
			continue
		}
		if alertHints >= 2 {
			hints = append(hints, fmt.Sprintf("  %s", pal.Dim("more worktrees have open alerts; run oberth status <path>")))
			break
		}
		isHere := worktreeIsHere(row, opts.CurrentRoot)
		cmdText := "oberth status"
		if !isHere && row.Root != "" {
			cmdText += " " + shortPath(row.Root)
		}
		hints = append(hints, fmt.Sprintf("  %s  %s", pal.Dim(display.PadDisplay("alerts:", 10)), cmdText))
		alertHints++
	}
	if !opts.RuntimeReachable && !opts.GoneOnly && presentCount > 0 {
		note := opts.RuntimeNote
		if note == "" {
			note = "runtime service not reached — live service counts and ports omitted"
		}
		hints = append(hints, fmt.Sprintf("  %s", pal.Dim(note)))
	}
	if len(hints) > 0 {
		fmt.Fprintln(out)
		for _, h := range hints {
			fmt.Fprintln(out, h)
		}
	}
}

func formatWorktreeMetaLine(row worktreeIdentityRow, budget int) string {
	id := row.Identity
	if row.Root == "" {
		return clipWithEllipsis(id, budget)
	}
	prefix := id + " · "
	pathBudget := budget - display.DisplayWidth(prefix)
	if pathBudget < 12 {
		return clipPathMiddle(shortPath(row.Root), budget)
	}
	return prefix + clipPathMiddle(shortPath(row.Root), pathBudget)
}

// clipPathMiddle shortens a path to at most width display cells while keeping
// the leading root/tilde and trailing directory components readable.
func clipPathMiddle(p string, width int) string {
	if width <= 0 || display.DisplayWidth(p) <= width {
		return p
	}
	if width <= 4 {
		return clipWithEllipsis(p, width)
	}
	prefix := ""
	rest := p
	switch {
	case strings.HasPrefix(p, "~/"):
		prefix = "~/"
		rest = p[2:]
	case strings.HasPrefix(p, "/"):
		prefix = "/"
		rest = p[1:]
	}
	sep := "…/"
	head := prefix + sep
	tailBudget := width - display.DisplayWidth(head)
	if tailBudget < 4 {
		return clipWithEllipsis(p, width)
	}
	parts := strings.Split(rest, "/")
	chosen := ""
	for i := len(parts) - 1; i >= 0; i-- {
		seg := parts[i]
		if seg == "" {
			continue
		}
		candidate := seg
		if chosen != "" {
			candidate = seg + "/" + chosen
		}
		if display.DisplayWidth(candidate) > tailBudget {
			if chosen == "" {
				// Single trailing segment is wider than tailBudget: keep its
				// recognizable leading prefix under head without doubling "…".
				chosen = clipWithEllipsis(seg, tailBudget)
			}
			break
		}
		chosen = candidate
	}
	if chosen == "" {
		return clipWithEllipsis(p, width)
	}
	return head + chosen
}

func clipLeftWithEllipsis(s string, width int) string {
	if width <= 0 || display.DisplayWidth(s) <= width {
		return s
	}
	if width <= 1 {
		return "…"
	}
	runes := []rune(s)
	used := 1 // leading "…"
	start := len(runes)
	for start > 0 {
		cw := display.DisplayWidth(string(runes[start-1]))
		if used+cw > width {
			break
		}
		used += cw
		start--
	}
	return "…" + string(runes[start:])
}

func formatRelativeTime(rfc3339 string, now time.Time) string {
	if strings.TrimSpace(rfc3339) == "" {
		return ""
	}
	ts, err := time.Parse(time.RFC3339, rfc3339)
	if err != nil {
		return rfc3339
	}
	if now.IsZero() {
		now = time.Now()
	}
	d := now.Sub(ts)
	if d < 0 {
		d = 0
	}
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	case d < 30*24*time.Hour:
		return fmt.Sprintf("%dd ago", int(d.Hours()/24))
	case d < 180*24*time.Hour:
		return ts.Local().Format("Jan 02")
	default:
		return ts.Local().Format("2006-01-02")
	}
}

func clipWithEllipsis(s string, width int) string {
	if width <= 0 {
		return ""
	}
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
