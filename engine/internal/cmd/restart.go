package cmd

import (
	"context"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/sheathedsharp/option-berth/engine/internal/display"
	"github.com/sheathedsharp/option-berth/engine/internal/groups"
	"github.com/sheathedsharp/option-berth/engine/internal/ports"
	"github.com/sheathedsharp/option-berth/engine/internal/restartout"
	"github.com/sheathedsharp/option-berth/engine/internal/runtimesvc/client"
	"github.com/sheathedsharp/option-berth/engine/internal/runtimesvc/rpc"
	"github.com/spf13/cobra"
)

var (
	restartOnly             []string
	restartAll              bool
	restartRunFlag          string
	restartForce            bool
	restartJSON             bool
	restartAllowOutsideHome bool
	restartWait             bool
	// restartWaitTimeout stays zero unless the caller sets --wait-timeout. Without
	// that flag each service is judged against its own ready_timeout.
	restartWaitTimeout time.Duration
)

var restartCmd = &cobra.Command{
	Use:     "restart [project]",
	Short:   "Restart a project's services (--only or --all on multi-service manifests)",
	GroupID: commandGroupOperations,
	Long: "Stop and start the project's services again. On a manifest with more than one\n" +
		"service, name what to restart: `--only <name,...>` for specific services, or\n" +
		"`--all` to stop and start every declared service (including stateful databases\n" +
		"and containers). A single-service manifest can be restarted without a selector.\n\n" +
		"With --only, only the named services are restarted; their port: auto claims stay attached to the\n" +
		"worktree so the service can reclaim the same addresses. With --run, one run\n" +
		"is restarted by id or unique live name, including a run `oberth start`\n" +
		"created that the manifest does not declare: its recorded argv, cwd, group,\n" +
		"name and port hint are replayed exactly. A run that predates recorded argv\n" +
		"is not guessed at; the refusal prints its recorded start line instead.\n\n" +
		"When a service declares `prepare:`, that prerequisite command runs in the\n" +
		"service cwd before the long-running command starts; its output goes into\n" +
		"the service log and failure prevents start. `prepare_inputs:` names input\n" +
		"files whose unchanged contents since the last successful prepare skip\n" +
		"prepare (cached under `$BERTH_HOME/prepare`); missing or unreadable inputs\n" +
		"force a rerun.\n\n" +
		"Use --wait (or --ready) when the caller needs listeners and configured health\n" +
		"checks to be ready before the command returns. Without it a started service is\n" +
		"reported as started, not as ready — the same contract as `oberth up`.",
	Args: cobra.MaximumNArgs(1),
	RunE: restartRun,
}

func init() {
	restartCmd.Flags().StringSliceVar(&restartOnly, "only", nil, "Restart only these services (comma separated)")
	restartCmd.Flags().BoolVar(&restartAll, "all", false,
		"Restart every declared service in the manifest, including stateful services and containers")
	restartCmd.Flags().StringVar(&restartRunFlag, "run", "",
		"Restart one run by id or unique live name, including a run the manifest does not declare")
	restartCmd.Flags().BoolVarP(&restartForce, "force", "f", false, "Send SIGKILL instead of SIGTERM")
	restartCmd.Flags().BoolVar(&restartJSON, "json", false, "Output as JSON")
	restartCmd.Flags().BoolVar(&restartAllowOutsideHome, "allow-outside-home", false,
		"Allow services whose worktree is outside the user's home directory")
	restartCmd.Flags().BoolVar(&restartWait, "wait", false,
		"Wait until selected services are ready after the restart")
	restartCmd.Flags().BoolVar(&restartWait, "ready", false,
		"Alias for --wait")
	restartCmd.Flags().DurationVar(&restartWaitTimeout, "wait-timeout", restartWaitTimeout,
		"Maximum total time to wait for services to become ready; shortens but never extends each service's ready_timeout")
	rootCmd.AddCommand(restartCmd)
}

func restartRun(cmd *cobra.Command, args []string) error {
	waitMode, err := upWaitModeFromFlags(cmd.Flags().Changed("wait-timeout"), restartWait, restartWaitTimeout)
	if err != nil {
		return err
	}
	if restartAll {
		if len(restartOnly) > 0 {
			return usageError{fmt.Errorf("--all and --only cannot be combined")}
		}
		if restartRunFlag != "" {
			return usageError{fmt.Errorf("--all and --run cannot be combined")}
		}
	}
	if restartRunFlag != "" {
		if waitMode.wait || cmd.Flags().Changed("wait-timeout") {
			return usageError{fmt.Errorf("--wait applies to declared manifest service restarts, not ad-hoc --run restarts")}
		}
		return restartAdHocRun(cmd, args)
	}
	project := ""
	if len(args) == 1 {
		project = strings.TrimSpace(args[0])
	}
	wd := ""
	if project == "" {
		var wdErr error
		wd, wdErr = os.Getwd()
		if wdErr != nil {
			return fmt.Errorf("resolving the working directory: %w", wdErr)
		}
	}
	only := restartOnly
	if restartAll {
		only = nil
	}
	opts := restartExecOpts{
		WorktreeDir:      wd,
		Project:          project,
		Only:             only,
		All:              restartAll,
		Force:            restartForce,
		AllowOutsideHome: restartAllowOutsideHome,
		Wait:             waitMode.wait,
		WaitTimeout:      waitMode.timeout,
		WaitTimeoutSet:   waitMode.timeoutSet,
		RequestProgress:  !restartJSON,
		CaptureSnapshot:  !restartJSON,
		OnResult: func(doc restartout.Document, complete bool, snapshot []ports.ListeningPort) error {
			return reportRestart(doc, complete, snapshot)
		},
	}
	if !restartJSON {
		opts.BeforeWait = func() {
			fmt.Println(display.Dim("waiting for services to be ready…"))
		}
		opts.OnWarnings = printRestartWarnings
		opts.OnProgress = func(c rpc.GroupsStartChunk) {
			printStartProgress(os.Stderr, c)
		}
	}
	_, err = execRestart(cmd.Context(), opts)
	return err
}

// finishRestartStart drains the start stream, optionally waits for readiness,
// and returns the start result for restartout.Execute.
func finishRestartStart(ctx context.Context, c killCaller, stream startChunkStream,
	params rpc.GroupsStartParams, cfg *groups.Config, waitMode upWaitMode) (restartout.Start, error) {
	beforeWait := func() {
		if !restartJSON {
			fmt.Println(display.Dim("waiting for services to be ready…"))
		}
	}
	return finishRestartStartIn(ctx, c, stream, params, cfg, waitMode, !restartJSON, beforeWait, func(chunk rpc.GroupsStartChunk) {
		printStartProgress(os.Stderr, chunk)
	})
}

// reportRestart uses the normal CLI encoders and preserves the operation error
// for Execute/reportError to print on stderr with its original exit status.
func reportRestart(doc restartout.Document, complete bool, snapshot []ports.ListeningPort) error {
	if restartJSON {
		if err := printJSON(doc); err != nil {
			return err
		}
		if complete && (!doc.Stopped.OK || len(doc.Errors) > 0) {
			return errSilent
		}
		return nil
	}
	if err := reportKill(os.Stdout, doc.Stopped.Results, snapshot, false, false); err != nil {
		return err
	}
	if !doc.Stopped.OK {
		if complete {
			return errSilent
		}
		return nil
	}
	fmt.Println()
	for _, chunk := range doc.Services {
		printStartChunk(chunk)
	}
	if complete {
		printStartSummary(doc.GroupsStartEnd)
	}
	if doc.Next != "" {
		fmt.Println(display.Dim("next: " + doc.Next))
	}
	if complete && len(doc.Errors) > 0 {
		return errSilent
	}
	return nil
}

// restartRefusal replaces the runtime service's generic "not declared" hint with the
// equivalent start command when the name belongs to a run started with
// `oberth start`. Those runs have no manifest entry, so restart cannot rebuild
// them; the run ledger still carries the command, cwd and port hint the caller
// needs to do it themselves.
func restartRefusal(ctx context.Context, c *client.Client, params rpc.GroupsStartParams, err error) error {
	wd, wdErr := os.Getwd()
	if wdErr != nil {
		wd = ""
	}
	return restartRefusalIn(ctx, c, wd, params, err)
}

// restartWithoutManifest answers a restart whose project could not be resolved.
// The worktree has no usable manifest, but the run ledger still knows which run
// a name refers to, so a name it recorded gets exactly the start line the
// manifest-present refusal prints. Only when no requested name is in the ledger
// does the manifest refusal stand: it is the answer that tells the caller how to
// make the project usable.
//
// A nil client is the point: explaining a refusal is no reason to start a host,
// and an unreadable store leaves the live runs standing rather than replacing the
// refusal with a storage error.
func restartWithoutManifest(ctx context.Context, params rpc.GroupsStartParams, err error) error {
	wd, _ := os.Getwd()
	return restartWithoutManifestIn(ctx, wd, params, err)
}

// adHocRestartRefusal keeps a refusal's code and message and replaces its hint
// with one recorded start line per name the ledger knows. It is the only place
// that decides whether a refusal is explained this way, so a restart refusing an
// undeclared name and a restart with no manifest answer in the same words.
func adHocRestartRefusal(coded *cliErr, records []rpc.RunRecord, params rpc.GroupsStartParams) error {
	wd, _ := os.Getwd()
	return adHocRestartRefusalIn(coded, records, params, restartGroupIn(wd, params))
}

// restartGroup is the project the request belongs to: the name the caller gave,
// or the project the working directory sits in. The ledger keeps runs from every
// worktree, so without it a name would match another project's run.
func restartGroup(params rpc.GroupsStartParams) string {
	wd, err := os.Getwd()
	if err != nil {
		return restartGroupIn("", params)
	}
	return restartGroupIn(wd, params)
}

// restartCodeWarnings reads the same code comparison status publishes, through
// the narrow groups.code call, for the services this restart is about to stop.
// It is best effort: an older runtime service without the method, or a failed
// read, leaves the restart exactly as it was — a warning is not worth blocking
// a stop the caller explicitly asked for.
func restartCodeWarnings(ctx context.Context, c *client.Client, params rpc.GroupsStartParams) []restartout.Warning {
	wd, _ := os.Getwd()
	return restartCodeWarningsIn(ctx, c, wd, params, restartOnly)
}

// restartWarnings projects code facts onto the warnings a restart publishes. A
// null verdict means unknown and produces no warning: the command must not
// claim a change it did not observe.
func restartWarnings(codes []rpc.ServiceCode, only []string) []restartout.Warning {
	selected := make(map[string]bool, len(only))
	for _, name := range only {
		if name = strings.TrimSpace(name); name != "" {
			selected[name] = true
		}
	}
	out := make([]restartout.Warning, 0, len(codes))
	for _, code := range codes {
		if len(selected) > 0 && !selected[code.Name] {
			continue
		}
		codeChanged := code.Changed != nil && *code.Changed
		executableChanged := code.ExecutableChangedSinceStart != nil && *code.ExecutableChangedSinceStart
		if !codeChanged && !executableChanged {
			continue
		}
		warning := restartout.Warning{
			Service: code.Name, CodeChanged: codeChanged, ExecutableChanged: executableChanged,
		}
		if codeChanged && code.ChangedFiles != nil {
			files := *code.ChangedFiles
			warning.CodeChangedFiles = &files
		}
		out = append(out, warning)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Service < out[j].Service })
	return out
}

// printRestartWarnings is the human half: what the stop is about to replace,
// printed before the stop so the caller can still cancel it.
func printRestartWarnings(warnings []restartout.Warning) {
	codeChanged := false
	for _, warning := range warnings {
		parts := make([]string, 0, 2)
		if warning.CodeChanged {
			codeChanged = true
			detail := "sources changed since it started"
			if warning.CodeChangedFiles != nil {
				detail += fmt.Sprintf(" (%d %s)", *warning.CodeChangedFiles,
					pluralWord(*warning.CodeChangedFiles, "file"))
			}
			parts = append(parts, detail)
		}
		if warning.ExecutableChanged {
			parts = append(parts, "executable was rebuilt after this run")
		}
		fmt.Printf("%s %s's %s\n", display.Yellow("warning:"), warning.Service, strings.Join(parts, " and "))
	}
	if codeChanged {
		fmt.Println(display.Dim("restart does not rebuild sources; build first if these changes need it"))
	}
}

// adHocRestartHint builds one start line per requested name that the ledger
// knows. A live run is named as such: starting it again would duplicate it.
func adHocRestartHint(records []rpc.RunRecord, only []string, group string) string {
	var hints []string
	for _, raw := range only {
		name := strings.TrimSpace(raw)
		if name == "" {
			continue
		}
		rec, ok := newestRunNamed(records, name, group)
		if !ok {
			continue
		}
		line := "to restart this ad-hoc run: " + adHocStartCommand(rec)
		if rec.Status != "exited" {
			line = "this ad-hoc run is still running; stop it first, then: " + adHocStartCommand(rec)
		}
		hints = append(hints, line)
	}
	return strings.Join(hints, "\n")
}

// newestRunNamed picks the newest record for a service, preferring the caller's
// group when it is known. The ledger keeps both live and exited runs, and the
// newest one is the command that was actually last used.
func newestRunNamed(records []rpc.RunRecord, name, group string) (rpc.RunRecord, bool) {
	var best rpc.RunRecord
	found := false
	for _, rec := range records {
		if rec.Name != name {
			continue
		}
		if group != "" && rec.Group != group {
			continue
		}
		if !found || runStartedAt(rec).After(runStartedAt(best)) {
			best = rec
			found = true
		}
	}
	return best, found
}

// adHocStartCommand is the recorded run as a start line. The command is the
// joined form the ledger keeps; the caller can edit it before running.
func adHocStartCommand(rec rpc.RunRecord) string {
	parts := []string{}
	if rec.Cwd != "" {
		parts = append(parts, "cd", rec.Cwd, "&&")
	}
	parts = append(parts, "oberth", "start", "-d", "--group", rec.Group, "--name", rec.Name)
	if rec.PortHint != nil && *rec.PortHint > 0 {
		parts = append(parts, "--port", strconv.Itoa(*rec.PortHint))
	}
	if rec.Cmd != "" {
		parts = append(parts, "--", rec.Cmd)
	}
	return strings.Join(parts, " ")
}

func manifestServiceNames(cfg *groups.Config) []string {
	names := make([]string, 0, len(cfg.Services))
	for _, svc := range cfg.Services {
		names = append(names, svc.Name)
	}
	return names
}