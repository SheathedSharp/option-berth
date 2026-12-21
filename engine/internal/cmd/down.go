package cmd

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/sheathedsharp/option-berth/engine/internal/display"
	"github.com/sheathedsharp/option-berth/engine/internal/groups"
	"github.com/sheathedsharp/option-berth/engine/internal/impact"
	"github.com/sheathedsharp/option-berth/engine/internal/ports"
	"github.com/sheathedsharp/option-berth/engine/internal/runtimesvc/rpc"
	"github.com/sheathedsharp/option-berth/engine/internal/statebranch"
	"github.com/spf13/cobra"
)

var (
	downForceFlag        bool
	downJSONFlag         bool
	downWorktreeFlag     string
	downIdentityFlag     string
	downDestroyStateFlag bool
)

// downCmd is the project lifecycle stop action: it stops a project and gives
// back the ports option-berth picked for it.
var downCmd = &cobra.Command{
	Use:     "down [project]",
	Short:   "Stop a project's services and release its claimed ports",
	GroupID: commandGroupOperations,
	Long: "Stop every service of the project in the nearest oberth.yaml, or of the\n" +
		"named project: every port it listens on, and every service option-berth started\n" +
		"for it that holds no port. The ports option-berth claimed for its `port: auto`\n" +
		"services are released.\n\n" +
		"`--worktree` names a checkout by its root path and `--identity` by the\n" +
		"`wt_...` token from `oberth status --json` or `oberth worktrees`. Either one\n" +
		"still reaches the checkout's services after its directory was deleted or\n" +
		"moved, and releases the reservations recorded for that identity. Neither can\n" +
		"be combined with a project name or config path.",
	Args: cobra.MaximumNArgs(1),
	RunE: downRun,
}

func init() {
	flags := downCmd.Flags()
	flags.BoolVarP(&downForceFlag, "force", "f", false, "Send SIGKILL instead of SIGTERM")
	flags.BoolVar(&downJSONFlag, "json", false, "Output as JSON")
	flags.StringVar(&downWorktreeFlag, "worktree", "",
		"Stop the checkout at this root path, even if its directory is gone")
	flags.StringVar(&downIdentityFlag, "identity", "",
		"Stop the checkout with this wt_ identity, even if its directory is gone")
	flags.BoolVar(&downDestroyStateFlag, "destroy-state", false,
		"Also destroy this worktree's owned state branch clones (default suspends dedicated child engines and preserves CoW data)")
	rootCmd.AddCommand(downCmd)
}

func downRun(cmd *cobra.Command, args []string) error {
	cmd.SilenceUsage = true
	manifestDir := ""
	if strings.TrimSpace(downWorktreeFlag) == "" && strings.TrimSpace(downIdentityFlag) == "" && len(args) == 0 {
		wd, err := os.Getwd()
		if err != nil {
			return err
		}
		manifestDir = wd
	}
	project := ""
	if len(args) == 1 {
		project = strings.TrimSpace(args[0])
	}
	res, err := execDown(cmd.Context(), downExecOpts{
		WorktreeDir:     downWorktreeFlag,
		Identity:        downIdentityFlag,
		Project:         project,
		ManifestDir:     manifestDir,
		Force:           downForceFlag,
		CaptureSnapshot: !downJSONFlag,
	})
	if err != nil {
		return err
	}
	// Coordinate worktree state branch lifecycle on down: destroy when
	// --destroy-state is requested, otherwise suspend any dedicated child
	// engines so CoW data stays intact without burning RAM.
	stateTarget := strings.TrimSpace(downIdentityFlag)
	if stateTarget == "" {
		stateTarget = strings.TrimSpace(downWorktreeFlag)
	}
	if stateTarget == "" {
		stateTarget = manifestDir
	}
	var stateDestroyedBytes int64
	if stateTarget != "" {
		mgr := statebranch.DefaultManager()
		if downDestroyStateFlag {
			stateDestroyedBytes, _ = mgr.DestroyUnit(cmd.Context(), stateTarget, nil)
		} else {
			_, _ = mgr.SuspendUnit(cmd.Context(), stateTarget, nil)
		}
	}
	ch := impact.ChannelCLIHuman
	if downJSONFlag {
		ch = impact.ChannelCLIJSON
	}
	downRoot := strings.TrimSpace(downWorktreeFlag)
	if downRoot == "" {
		downRoot = manifestDir
	}
	recordImpact(impact.Event{
		Action:       impact.ActionDown,
		Channel:      ch,
		WorktreeRoot: downRoot,
		Evidence: map[string]int64{
			impact.MetricServices:      int64(len(res.Envelope.Affected)),
			impact.MetricPortsReleased: int64(res.Envelope.Released),
		},
	})
	envelope := res.Envelope
	if downJSONFlag {
		if err := printJSON(envelope); err != nil {
			return err
		}
		if !envelope.OK {
			return errSilent
		}
		return nil
	}
	if err := reportDown(envelope, res.Snapshot); err != nil {
		return err
	}
	if downDestroyStateFlag && stateDestroyedBytes > 0 {
		fmt.Println(display.Dim(fmt.Sprintf("destroyed worktree state branches (%s reclaimed; master untouched)", formatByteSize(stateDestroyedBytes))))
	}
	return nil
}

// reportDown renders what groups.kill did: the per-process lines for whatever
// was listening, and then the sentence about the reservations it gave back.
// The released count is the runtime service's, so it is printed whether or not anything
// was listening.
func reportDown(envelope rpc.KillEnvelope, rows []ports.ListeningPort) error {
	var renderErr error
	if len(envelope.Results) == 0 {
		fmt.Println("Nothing was running.")
	} else {
		renderErr = reportKill(os.Stdout, envelope.Results, rows, false, false)
	}
	if envelope.Released > 0 {
		fmt.Println(display.Dim(fmt.Sprintf("released %d claimed %s", envelope.Released, pluralWord(envelope.Released, "port"))))
	}
	return renderErr
}

// downParams chooses what to stop before any runtime service call: one explicit
// checkout (path or identity), one named project, or the manifest at or above
// the working directory. The selectors are mutually exclusive, and a
// filesystem path is made absolute here because the runtime service resolves it
// against its own working directory, not the shell's.
func downParams(args []string) (rpc.GroupsKillParams, *groups.Config, error) {
	params := rpc.GroupsKillParams{Force: downForceFlag, Release: true}
	worktree := strings.TrimSpace(downWorktreeFlag)
	identity := strings.TrimSpace(downIdentityFlag)
	if err := exclusiveDownSelector(worktree, identity, args); err != nil {
		return params, nil, err
	}

	switch {
	case worktree != "":
		abs, err := filepath.Abs(worktree)
		if err != nil {
			return params, nil, usageError{fmt.Errorf("resolving --worktree %q: %w", worktree, err)}
		}
		params.WorktreePath = &abs
	case identity != "":
		params.Identity = &identity
	case len(args) == 1:
		params.Name = strings.TrimSpace(args[0])
	default:
		return downParamsFromManifest(params)
	}
	return params, nil, nil
}

// exclusiveDownSelector refuses the combinations that name more than one
// subject: stopping two checkouts at once would be two stops, not one, and
// neither form can be combined with a project argument.
func exclusiveDownSelector(worktree, identity string, args []string) error {
	if worktree != "" && identity != "" {
		return usageError{fmt.Errorf("--worktree and --identity cannot be combined")}
	}
	if (worktree != "" || identity != "") && len(args) == 1 {
		return usageError{fmt.Errorf("a project argument cannot be combined with --worktree or --identity")}
	}
	return nil
}

// downParamsFromManifest is the form with no selector at all: the manifest at
// or above the working directory is the project, and its parsed config is
// returned so the stop can be checked against the runtime service's capabilities.
func downParamsFromManifest(params rpc.GroupsKillParams) (rpc.GroupsKillParams, *groups.Config, error) {
	wd, err := os.Getwd()
	if err != nil {
		return params, nil, err
	}
	cfg, err := nearestConfig(wd)
	if err != nil {
		return params, nil, err
	}
	path := cfg.Path
	params.ConfigPath = &path
	return params, cfg, nil
}
