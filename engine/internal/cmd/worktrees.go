package cmd

import (
	"context"
	"fmt"
	"os"

	"github.com/sheathedsharp/option-berth/engine/internal/display"
	"github.com/sheathedsharp/option-berth/engine/internal/git"
	"github.com/sheathedsharp/option-berth/engine/internal/runtimesvc/rpc"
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
// the same path has the same identity again.
type worktreeIdentityRow struct {
	Identity string `json:"identity"`
	Root     string `json:"root"`
	Group    string `json:"group,omitempty"`
	Exists   bool   `json:"exists"`
	LastSeen string `json:"last_seen,omitempty"`
	// RunningServices is how many declared services are running for this
	// identity now. It is absent when no runtime service answered: the ledger does not
	// store runtime facts, and zero would claim a measurement the command did
	// not make.
	RunningServices *int `json:"running_services,omitempty"`
}

type worktreesDocument struct {
	Worktrees []worktreeIdentityRow `json:"worktrees"`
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

// runningServicesByIdentity asks the runtime service for the running count per
// `${worktree}` identity. The ledger is the authority on identity; this is a
// read-time join against group facts. No runtime service means no entry, which the JSON
// omits, rather than a zero the command did not observe.
func runningServicesByIdentity(ctx context.Context) map[string]int {
	return runningServicesByIdentityWith(ctx, noRuntimeServiceFlag)
}

func runningServicesByIdentityWith(ctx context.Context, noRuntimeService bool) map[string]int {
	if noRuntimeService {
		return nil
	}
	c, err := dialRuntimeService(ctx)
	if err != nil {
		return nil
	}
	defer c.Close()
	var listed rpc.GroupsListResult
	if err := c.Call(ctx, "groups.list", rpc.Empty{}, &listed); err != nil {
		return nil
	}
	out := make(map[string]int, len(listed.Groups))
	for _, group := range listed.Groups {
		if group.Identity == "" {
			continue
		}
		out[group.Identity] += group.RunningServices
	}
	return out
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
