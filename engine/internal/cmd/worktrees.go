package cmd

import (
	"context"
	"fmt"
	"os"
	"sort"

	attnengine "github.com/sheathedsharp/option-berth/engine/internal/attn/engine"
	"github.com/sheathedsharp/option-berth/engine/internal/display"
	"github.com/sheathedsharp/option-berth/engine/internal/git"
	"github.com/sheathedsharp/option-berth/engine/internal/groups"
	"github.com/sheathedsharp/option-berth/engine/internal/paths"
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
	Short:   "Checkout identities this machine has seen, including gone checkouts",
	GroupID: commandGroupFacts,
	Long: "List every `${worktree}` identity the runtime service has recorded, with the checkout\n" +
		"root the token was derived from. A row outlives its directory: after a worktree\n" +
		"is deleted or moved, the identity still names the database or data directory\n" +
		"that was built from it (`app_${worktree}`, `.data/${worktree}`).\n\n" +
		"`--gone` keeps only identities whose checkout no longer exists at the recorded\n" +
		"path. The command is read-only: it does not remove the ledger row, the data, or\n" +
		"a running service. `oberth down --identity <wt_...>` stops what is still\n" +
		"running for one of them.",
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
}

type worktreesDocument struct {
	Worktrees        []worktreeIdentityRow `json:"worktrees"`
	runtimeReachable bool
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
		return printJSON(doc)
	}
	printWorktrees(doc.Worktrees)
	return nil
}

// worktreeRuntimeFactsByIdentityWith asks the runtime service for live group
// facts per `${worktree}` identity. The ledger is the authority on identity;
// this is a read-time join against group facts. No runtime service means no
// entries and reachable=false, so JSON omits runtime fields rather than
// claiming a zero the command did not observe.
func worktreeRuntimeFactsByIdentityWith(ctx context.Context, noRuntimeService bool) (map[string]worktreeRuntimeFact, bool) {
	if noRuntimeService {
		return nil, false
	}
	c, err := dialRuntimeService(ctx)
	if err != nil {
		return nil, false
	}
	defer c.Close()
	var listed rpc.GroupsListResult
	if err := c.Call(ctx, "groups.list", rpc.Empty{}, &listed); err != nil {
		return nil, false
	}
	return aggregateWorktreeGroups(listed.Groups), true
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

func printWorktrees(rows []worktreeIdentityRow) {
	if len(rows) == 0 {
		if worktreesGoneFlag {
			fmt.Println(display.Dim("No worktree identities have a missing checkout."))
			return
		}
		fmt.Println(display.Dim("No worktree identities recorded yet; the runtime service records one when it sees a manifest."))
		return
	}
	for _, row := range rows {
		group := row.Group
		if group == "" {
			group = display.Dim("no group")
		}
		state := display.Dim("present")
		if !row.Exists {
			state = display.Yellow("checkout gone")
		}
		running := ""
		if row.RunningServices != nil {
			running = fmt.Sprintf("  %d running", *row.RunningServices)
		}
		fmt.Printf("  %s  %s  %s  %s%s\n", row.Identity, group, row.Root, state, running)
	}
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
