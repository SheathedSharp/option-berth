package cmd

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"

	"github.com/sheathedsharp/option-berth/engine/internal/display"
	"github.com/sheathedsharp/option-berth/engine/internal/docker"
	"github.com/sheathedsharp/option-berth/engine/internal/groups"
	"github.com/sheathedsharp/option-berth/engine/internal/impact"
	"github.com/sheathedsharp/option-berth/engine/internal/ports"
	"github.com/sheathedsharp/option-berth/engine/internal/runtimesvc/client"
	"github.com/sheathedsharp/option-berth/engine/internal/runtimesvc/rpc"
	"github.com/spf13/cobra"
)

var (
	logsFollow    bool
	logsLinesFlag int
	logsJSONFlag  bool
	logsOnceFlag  bool
	logsRunFlag   string
	logsFirstErr  bool
)

var logsCmd = &cobra.Command{
	Use:   "logs <service|port>",
	Short: "Attach to a process and view its log output",
	Long: "Read a service's output: the recent lines, and then follow them.\n\n" +
		"Following is the default, which is what a person at a terminal wants. A\n" +
		"caller that only needs the failure should not pay for the whole file:\n" +
		"--run current starts at the run happening now instead of the generations\n" +
		"before it, --first-error returns the first line matching the fixed error\n" +
		"vocabulary with its line number, and --once --json returns one document\n" +
		"and exits. Together they are the shortest path from a failed service to\n" +
		"the line that explains it.",
	GroupID:           commandGroupFacts,
	Args:              cobra.ExactArgs(1),
	ValidArgsFunction: completeLogTarget,
	RunE:              logsRun,
}

func logsRun(cmd *cobra.Command, args []string) error {
	bindIP, _ := cmd.Flags().GetString("ip")
	if err := applyLogsFlags(bindIP); err != nil {
		return err
	}
	var err error
	if logsRunFlag != "" {
		err = logsFromRunTarget(cmd.Context(), args[0], logsRunFlag)
	} else {
		err = logsFromResolvedTarget(cmd.Context(), args[0], bindIP)
	}
	if err == nil && logsJSONFlag {
		action := impact.ActionLogsTail
		if logsFirstErr {
			action = impact.ActionLogsFirstError
		}
		wd, _ := os.Getwd()
		recordImpact(impact.Event{
			Action:       action,
			Channel:      impact.ChannelCLIJSON,
			WorktreeRoot: wd,
		})
	}
	return err
}

// applyLogsFlags turns the read-once selectors into their effect on following,
// and refuses the combinations that cannot mean one thing: --first-error has no
// scope without a run, and --ip and --run name different subjects.
func applyLogsFlags(bindIP string) error {
	if logsFirstErr && logsRunFlag == "" {
		return usageError{fmt.Errorf("--first-error needs --run current; without a run the file mixes earlier runs")}
	}
	if logsRunFlag != "" && bindIP != "" {
		return usageError{fmt.Errorf("--ip selects a listener; --run selects a service run, so the two cannot be combined")}
	}
	if logsOnceFlag || logsFirstErr {
		logsFollow = false
	}
	return nil
}

// logsFromRunTarget reads one run's output. A service's part of its log file is
// recorded on disk (the mirror for a live run, the exit row for a finished
// one), so the runtime service is not required for that form. A listener's
// output still is: only the host owns its reader.
func logsFromRunTarget(ctx context.Context, target, runID string) error {
	if _, err := strconv.Atoi(target); err == nil {
		return usageError{fmt.Errorf("--run selects a service run, not a port; name the service instead")}
	}
	if c := runtimeServiceClient(ctx); c != nil {
		defer c.Close()
		err := logsFromRun(ctx, c, target, runID)
		if err != nil && !logsFollow && (runID == "" || runID == "current") {
			if code, _, _ := describe(err); code == "not_found" {
				if wd, wdErr := os.Getwd(); wdErr == nil {
					if extDoc, ok, extErr := readExternalContainerLogs(ctx, wd, target, logsExecOpts{
						WorktreeDir: wd, Service: target, Run: runID, FirstError: logsFirstErr, Lines: logsLinesFlag,
					}); ok {
						if extErr != nil {
							return extErr
						}
						return printLogDocument(extDoc)
					}
				}
			}
		}
		return err
	}
	wd, err := os.Getwd()
	if err != nil {
		return fmt.Errorf("resolving the working directory: %w", err)
	}
	group, _ := projectAt(wd)
	if group == "" {
		if !logsFollow && (runID == "" || runID == "current") {
			if extDoc, ok, extErr := readExternalContainerLogs(ctx, wd, target, logsExecOpts{
				WorktreeDir: wd, Service: target, Run: runID, FirstError: logsFirstErr, Lines: logsLinesFlag,
			}); ok {
				if extErr != nil {
					return extErr
				}
				return printLogDocument(extDoc)
			}
		}
		return failHint("not_found",
			fmt.Sprintf("no project contains service %q", target),
			"run this command inside a worktree with an oberth.yaml")
	}
	records, historyErr := offlineRunRecords(ctx, group)
	rec, err := selectRunForLogs(records, group, target, runID)
	if err == nil {
		// The run record is the authority for its own log path. A listener-only
		// run still gets the precise "no log file" hint, not a host excuse.
		return logsFromRunRecords(ctx, rec, records)
	}
	// No recorded generation. Resolve the target to tell "this is a listener
	// whose output needs the host" apart from "no such service".
	_, logPath, resolveErr := resolveLogTarget(ctx, nil, target, "")
	if resolveErr != nil {
		if !logsFollow && (runID == "" || runID == "current") {
			if code, _, _ := describe(resolveErr); code == "not_found" {
				if extDoc, ok, extErr := readExternalContainerLogs(ctx, wd, target, logsExecOpts{
					WorktreeDir: wd, Service: target, Run: runID, FirstError: logsFirstErr, Lines: logsLinesFlag,
				}); ok {
					if extErr != nil {
						return extErr
					}
					return printLogDocument(extDoc)
				}
			}
		}
		return resolveErr
	}
	if logPath == "" {
		return failHint("runtime_service_unavailable",
			"logs --run needs the runtime service for a listener",
			"start one with `oberth runtime service run --detach`")
	}
	if historyErr != nil {
		return failHint("runtime_service_unavailable",
			"the run history could not be read: "+historyErr.Error(),
			"start the runtime service with `oberth runtime service run --detach`")
	}
	return err
}

// logsFromResolvedTarget reads a listener's output or a service's log file: from
// the file when the service declares one, through the runtime service when it owns the
// reader, and with the local process tools when there is no runtime.service.
func logsFromResolvedTarget(ctx context.Context, target, bindIP string) error {
	c := runtimeServiceClient(ctx)
	defer func() {
		if c != nil {
			c.Close()
		}
	}()
	// Keep the direct port path's contract: structured output needs the
	// runtime service, while human output may fall back to the local process tools.
	if c == nil {
		if port, err := strconv.Atoi(target); err == nil {
			return logsDirect(ctx, port, bindIP)
		}
	}
	row, logPath, err := resolveLogTarget(ctx, c, target, bindIP)
	if err != nil {
		if !logsFollow && bindIP == "" {
			if code, _, _ := describe(err); code == "not_found" {
				if wd, wdErr := os.Getwd(); wdErr == nil {
					if extDoc, ok, extErr := readExternalContainerLogs(ctx, wd, target, logsExecOpts{
						WorktreeDir: wd, Service: target, Run: "current", FirstError: logsFirstErr, Lines: logsLinesFlag,
					}); ok {
						if extErr != nil {
							return extErr
						}
						return printLogDocument(extDoc)
					}
				}
			}
		}
		return err
	}
	meta := logMetadataForTarget(ctx, c, target, row)

	if logPath != "" {
		// A service log file is append-only across generations. Scope the
		// default read to the generation that is current now; when no run
		// records its start, read the file but say the scope is unknown.
		if rec, records, ok := currentRunForLogs(ctx, c, "", target); ok {
			if rec.LogPath == logPath || (rec.LogPath == "" && rec.Status == "exited" && rec.PID == 0 && isPreSpawnExitReason(rec.Reason)) {
				if handled, err := preSpawnFailureApplies(rec, records); handled {
					return err
				}
			}
			if rec.LogPath == logPath && rec.LogOffset != nil {
				meta = logMetadataFromRunRecord(rec)
				meta.Service = target
				rng := runLogRange(rec, records)
				return logsFromFile(ctx, logPath, meta, &rng)
			}
		}
		// Only claim an unknown scope when a run is actually known. A service
		// with no run record at all is a whole-file read, not a failed scope.
		if meta.RunID != "" {
			meta.RunStartUnknown = true
		}
		return logsFromFile(ctx, logPath, meta, nil)
	}
	if c != nil {
		return logsThroughRuntimeService(ctx, c, row.Port, bindIP, meta)
	}
	return logsDirect(ctx, row.Port, bindIP)
}

func logsDirect(_ context.Context, port int, bindIP string) error {
	// The direct path execs into tail/docker/log, handing the terminal to
	// another process: it has no output of its own left to structure, so --json
	// is served by the runtime service only.
	if logsJSONFlag {
		return failHint("runtime_service_unavailable",
			"logs --json needs the runtime service",
			"start one with `oberth runtime service run --detach`")
	}
	lp, err := ports.FindByPort(port, bindIP)
	if err != nil {
		return err
	}

	// Enrich to get Docker info and full command. Run ownership is stamped
	// here too: this path renders the listener without building the group
	// collection, and the run's name is what the header should show.
	enriched := []ports.ListeningPort{*lp}
	docker.EnrichPorts(enriched)
	ports.Enrich(enriched)
	groups.StampRuns(enriched)
	*lp = enriched[0]

	printAttachHeader(lp.DisplayName(), lp.PID)

	// Docker containers: use docker logs.
	if lp.Type == ports.PortTypeDocker && lp.DockerContainer != "" {
		return execDockerLogs(lp.DockerContainer)
	}

	// Windows: log discovery is not supported.
	if runtime.GOOS == "windows" {
		return fmt.Errorf("log viewing is not supported on Windows for non-Docker processes")
	}

	// Regular processes: find log sources via lsof.
	sources := ports.FindLogSources(lp.PID)
	if len(sources) > 0 {
		return tailLogSources(sources)
	}

	// Nothing else: a process that writes to a terminal or a pipe has no log
	// for anyone to read, and option-berth only collects the output of the
	// services it started.
	return tailProcFD(lp.PID)
}

// logTarget is either a listening process selected by port, or a service log
// file. Services without a port (workers) still have a log path because the
// runtime service records every declared run, not only listeners.
func resolveLogTarget(ctx context.Context, c *client.Client, target, bindIP string) (*ports.ListeningPort, string, error) {
	wd, err := os.Getwd()
	if err != nil {
		return nil, "", err
	}
	return resolveLogTargetIn(ctx, c, wd, target, bindIP, noRuntimeServiceFlag)
}

func resolveLogTargetIn(ctx context.Context, c *client.Client, dir, target, bindIP string, noRuntimeService bool) (*ports.ListeningPort, string, error) {
	if port, err := strconv.Atoi(target); err == nil {
		if c != nil {
			row, err := runtimeServiceFindPort(ctx, c, port, bindIP)
			return row, "", err
		}
		row, err := ports.FindByPort(port, bindIP)
		if err != nil {
			return nil, "", err
		}
		return row, "", nil
	}

	name, _ := projectAt(dir)
	if name == "" {
		return nil, "", failHint("not_found", fmt.Sprintf("no project contains service %q", target),
			"run this command inside a worktree with an oberth.yaml")
	}
	_, groups, obs, err := groupRowsObservedWith(ctx, noRuntimeService)
	if err != nil {
		return nil, "", cliError(err)
	}
	groupKnown := false
	for _, group := range groups {
		if group.Name != name {
			continue
		}
		groupKnown = true
		for _, service := range group.Services {
			if service.Name != target {
				continue
			}
			// An explicitly named managed service already has an authoritative
			// log path. Do not rediscover it through lsof or duplicate stdout and
			// stderr through /proc merely because the service also listens.
			if path := preferredServiceLog(service); path != "" {
				return nil, path, nil
			}
			if service.PortActual != nil {
				if c != nil {
					row, err := runtimeServiceFindPort(ctx, c, *service.PortActual, bindIP)
					return row, "", err
				}
				row, err := ports.FindByPort(*service.PortActual, bindIP)
				if err != nil {
					return nil, "", err
				}
				return row, "", nil
			}
			if obs != nil && obs.State != string(ports.ObservationObservable) {
				code := obs.Code
				if code == "" {
					code = ports.CodeObservationBlind
				}
				return nil, "", failHint(code,
					fmt.Sprintf("cannot resolve a listener for %q: %s", target, obs.Detail), obs.Hint)
			}
			return nil, "", failHint("not_found", fmt.Sprintf("service %q is not running", target),
				"run `oberth up`, or use `oberth status` to inspect its last exit")
		}
		break
	}
	// Not a declared service. `oberth start -d --name X` records a run and the
	// log file it writes; status publishes that name in ad_hoc_runs and its
	// exit hint is `oberth logs X --once`, so the name has to resolve here. The
	// run record is the authority for its own log path, the same rule
	// `logs --run` follows.
	if rec, _, ok := currentRunForLogsIn(ctx, c, dir, target); ok && rec.LogPath != "" {
		return nil, rec.LogPath, nil
	}
	if groupKnown {
		return nil, "", failHint("not_found", fmt.Sprintf("no service named %q in %s", target, name),
			"run `oberth status` to see the declared services and the runs started with `oberth start`")
	}
	return nil, "", failHint("not_found", fmt.Sprintf("no project named %q", name),
		"run `oberth status` to inspect the current worktree")
}

// logsFromFile reads a service log file. A non-nil range is the current run's
// part of it; nil is the whole file, used only when no generation's start was
// recorded, and the metadata then says the run scope is unknown.
func logsFromFile(ctx context.Context, path string, meta logMetadata, rng *logRange) error {
	if rng != nil {
		if logsFollow {
			return streamFileLogsFrom(ctx, path, *rng, logsJSONFlag, logsLinesFlag, meta)
		}
		doc, err := readFileLogsFrom(path, *rng, logsLinesFlag)
		if err != nil {
			return err
		}
		applyLogMetadata(&doc, meta)
		return printLogDocument(doc)
	}
	if logsFollow {
		return streamFileLogs(ctx, path, logsJSONFlag, logsLinesFlag, meta)
	}
	doc, err := readFileLogs(path, logsLinesFlag)
	if err != nil {
		return err
	}
	applyLogMetadata(&doc, meta)
	if meta.RunStartUnknown {
		doc.RunStartUnknown = true
	}
	return printLogDocument(doc)
}

// printLogDocument is the one place a read document becomes output: one JSON
// value, or the source header followed by the lines.
func printLogDocument(doc logsDocument) error {
	if logsJSONFlag {
		return printJSON(doc)
	}
	printLogHeader(doc.Source)
	if doc.RunStartUnknown {
		fmt.Println(display.Dim("run start unknown; these lines may include earlier runs"))
	}
	for _, line := range doc.Lines {
		fmt.Println(line)
	}
	return nil
}

// visibleLogLine is one service-log line as this process prints it. Colour is
// off whenever this process may not paint (--no-color, NO_COLOR, color: false)
// or cannot assume a renderer (stdout is not a terminal); in that case the
// service's own SGR sequences are removed. The log file keeps every byte the
// service wrote; only the rendering changes.
func visibleLogLine(line string) string {
	if !display.NoColor {
		return line
	}
	return display.StripANSI(line)
}

// visibleLogLines is visibleLogLine over a batch. It returns the same slice
// when colour is on, so the terminal path does not copy.
func visibleLogLines(lines []string) []string {
	if !display.NoColor || len(lines) == 0 {
		return lines
	}
	out := make([]string, len(lines))
	for i, line := range lines {
		out[i] = display.StripANSI(line)
	}
	return out
}

func readFileLogs(path string, lines int) (logsDocument, error) {
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return logsDocument{}, failHint("not_found", "log file does not exist: "+path,
			"start the service with `oberth up`")
	}
	if err != nil {
		return logsDocument{}, err
	}
	all := strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
	if len(all) == 1 && all[0] == "" {
		all = []string{}
	}
	all = visibleLogLines(all)
	if lines <= 0 {
		lines = 10
	}
	truncated := len(all) > lines
	if truncated {
		all = all[len(all)-lines:]
	}
	return logsDocument{Source: path, Lines: all, Truncated: truncated}, nil
}

// streamFileLogs follows the whole file: the last n lines and everything after
// them. It is the read that is not scoped to a run.
func streamFileLogs(ctx context.Context, path string, asJSON bool, lines int, meta logMetadata) error {
	if err := requireLogFile(path); err != nil {
		return err
	}
	if lines <= 0 {
		lines = 10
	}
	return followFileLogs(ctx, path, []string{"-n", strconv.Itoa(lines)}, asJSON, meta)
}

// requireLogFile answers a path that has no file yet with the next command that
// creates one, rather than with tail's own message.
func requireLogFile(path string) error {
	if _, err := os.Stat(path); os.IsNotExist(err) {
		return failHint("not_found", "log file does not exist: "+path,
			"start the service with `oberth up`")
	}
	return nil
}

// streamFileLogsFrom follows one run's range of the file. A range that cannot
// grow belongs to a run that has finished — either its end byte is recorded, or
// the run has ended and the file as it is now is its end — so it is printed and
// the read stops: nothing that arrives afterwards can belong to that run.
func streamFileLogsFrom(ctx context.Context, path string, rng logRange, asJSON bool, lines int, meta logMetadata) error {
	if err := requireLogFile(path); err != nil {
		return err
	}
	if lines <= 0 {
		lines = 10
	}
	if rng.bounded() {
		doc, err := readFileLogsFrom(path, rng, lines)
		if err != nil {
			return err
		}
		if !asJSON {
			printLogHeader(path)
		}
		return printLogLines(path, doc.Lines, asJSON, meta)
	}
	start, err := runTailStart(path, rng, lines)
	if err != nil {
		return err
	}
	return followFileLogs(ctx, path, []string{"-c", "+" + strconv.FormatInt(start+1, 10)}, asJSON, meta)
}

// logLineSink is the one place a followed line becomes output: one JSON value
// per line when the caller asked for JSON, plain text otherwise.
func logLineSink(path string, asJSON bool, meta logMetadata) func(string) error {
	if !asJSON {
		return func(line string) error {
			fmt.Println(visibleLogLine(line))
			return nil
		}
	}
	enc := json.NewEncoder(os.Stdout)
	return func(line string) error { return enc.Encode(logLineJSON(path, visibleLogLine(line), meta)) }
}

func printLogLines(path string, lines []string, asJSON bool, meta logMetadata) error {
	sink := logLineSink(path, asJSON, meta)
	for _, line := range lines {
		if err := sink(line); err != nil {
			return err
		}
	}
	return nil
}

// followFileLogs runs tail with the given position arguments and prints every
// line it produces until the command ends or the context is cancelled.
func followFileLogs(ctx context.Context, path string, args []string, asJSON bool, meta logMetadata) error {
	cmd := exec.CommandContext(ctx, "tail", append(args, "-f", path)...)
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	defer cmd.Wait()
	if !asJSON {
		printLogHeader(path)
	}
	sink := logLineSink(path, asJSON, meta)
	sc := bufio.NewScanner(out)
	sc.Buffer(make([]byte, 32<<10), 1024*1024)
	for sc.Scan() {
		if err := sink(sc.Text()); err != nil {
			return err
		}
	}
	return sc.Err()
}

// logsThroughRuntimeService tails a port's output over the socket. The runtime service owns the
// `tail` (or `docker logs`) process, so several clients watching the same port
// cost one reader, and the lines reach every one of them.
func logsThroughRuntimeService(ctx context.Context, c *client.Client, port int, bindIP string, meta logMetadata) error {
	row, err := runtimeServiceFindPort(ctx, c, port, bindIP)
	if err != nil {
		return err
	}
	if !logsFollow {
		return logsOnceThroughRuntimeService(ctx, c, *row, meta)
	}
	return logsFollowThroughRuntimeService(ctx, c, *row, meta)
}

// logsOnceThroughRuntimeService reads a listener's output once, through the runtime_service: no
// terminal to hand to tail, so the reader stays here.
func logsOnceThroughRuntimeService(ctx context.Context, c *client.Client, row ports.ListeningPort, meta logMetadata) error {
	doc, err := readLogsOnce(ctx, c, row, logsLinesFlag, meta)
	if err != nil {
		return err
	}
	return printLogDocument(doc)
}

// logsFollowThroughRuntimeService attaches to a listener's output over the runtime service's
// stream. The runtime service owns the `tail` (or `docker logs`), so several clients
// watching the same port cost one reader, and the lines reach every one of them.
func logsFollowThroughRuntimeService(ctx context.Context, c *client.Client, row ports.ListeningPort, meta logMetadata) error {
	if !logsJSONFlag {
		// In JSON mode this header would be plain text in front of a JSON
		// document.
		printAttachHeader(row.DisplayName(), row.PID)
	}

	params := rpc.PortsLogsParams{
		Selector: logSelector(row),
		Lines:    logsLinesFlag,
		Follow:   true,
	}

	var result rpc.PortsLogsResult
	stream, err := c.Stream(ctx, "ports.logs", params, &result)
	if err != nil {
		return cliError(err)
	}
	defer stream.Close()

	if logsJSONFlag {
		return streamLogsJSON(stream, meta)
	}
	return printLogStream(stream, result.Source)
}

// printAttachHeader is the line a follow session opens with: the listener it
// attached to, named and identified.
func printAttachHeader(name string, pid int) {
	fmt.Printf("%s %s (PID %s)\n\n",
		display.Dim("Attaching to"),
		display.Bold(name),
		display.Cyan(fmt.Sprintf("%d", pid)))
}

// printLogStream writes one log line per chunk as it arrives, under the header
// naming the source the runtime service reported.
func printLogStream(s *client.Stream, source string) error {
	printLogHeader(source)
	for payload := range s.Chunks() {
		var entry rpc.PortsLogsChunk
		if err := json.Unmarshal(payload, &entry); err != nil {
			continue
		}
		fmt.Println(visibleLogLine(entry.Line))
	}
	if end := <-s.End(); end.Err != nil {
		return cliError(end.Err)
	}
	return nil
}

// readLogsOnce reads a port's output and stops: no following, no terminal.
//
// It is the half behind `--once`: no terminal to hand to `tail`, so it reads
// through the runtime service once.
func readLogsOnce(ctx context.Context, c *client.Client, row ports.ListeningPort, lines int, meta logMetadata) (logsDocument, error) {
	params := rpc.PortsLogsParams{
		Selector: logSelector(row),
		Lines:    lines,
		Follow:   false,
	}
	var res rpc.PortsLogsResult
	if err := c.Call(ctx, "ports.logs", params, &res); err != nil {
		return logsDocument{}, cliError(err)
	}
	doc := logsDocument{
		Source:    res.Source,
		Lines:     visibleLogLines(nonNilStrings(res.Lines)),
		Truncated: res.Truncated,
	}
	applyLogMetadata(&doc, meta)
	return doc, nil
}

// logsDocument is what `logs <port> --once --json` prints: where the lines came
// from, and the lines themselves.
type logsDocument struct {
	Source string `json:"source"`
	// Lines is always an array, never null.
	Lines     []string `json:"lines"`
	Truncated bool     `json:"truncated"`
	Service   string   `json:"service,omitempty"`
	RunID     string   `json:"run_id,omitempty"`
	PID       int      `json:"pid,omitempty"`
	Status    string   `json:"status,omitempty"`
	ExitCode  *int     `json:"exit_code,omitempty"`
	Reason    string   `json:"reason,omitempty"`
	// LogOffset is where this document's run began in the file, when the read
	// was scoped to one run. It is a pointer so zero (the file was empty when
	// the run started) is not confused with "not a run-scoped read".
	LogOffset *int64 `json:"log_offset,omitempty"`
	// RunStartUnknown says the recorded offset was older than the file (a
	// rotation); the lines may include generations before this run.
	RunStartUnknown bool `json:"run_start_unknown,omitempty"`
	// FirstError is present only when --first-error found a match.
	FirstError *logMatch `json:"first_error,omitempty"`
	// NoFirstError says --first-error searched the run and found none.
	NoFirstError bool `json:"no_first_error,omitempty"`
}

// logMatch is the first line in a run that matched the fixed error vocabulary.
// It is a location, not a diagnosis.
type logMatch struct {
	Line int    `json:"line"`
	Text string `json:"text"`
}

type logMetadata struct {
	Service   string
	RunID     string
	PID       int
	Status    string
	ExitCode  *int
	Reason    string
	LogOffset *int64
	// RunStartUnknown says this read could not be scoped to one generation:
	// the whole file is being shown because no current run recorded its start.
	RunStartUnknown bool
}

func applyLogMetadata(doc *logsDocument, meta logMetadata) {
	doc.Service = meta.Service
	doc.RunID = meta.RunID
	doc.PID = meta.PID
	doc.Status = meta.Status
	doc.ExitCode = meta.ExitCode
	doc.Reason = meta.Reason
	doc.LogOffset = meta.LogOffset
	if meta.RunStartUnknown {
		doc.RunStartUnknown = true
	}
}

func logLineJSON(source, line string, meta logMetadata) map[string]any {
	out := map[string]any{"source": source, "line": line}
	if meta.Service != "" {
		out["service"] = meta.Service
	}
	if meta.RunID != "" {
		out["run_id"] = meta.RunID
	}
	if meta.PID > 0 {
		out["pid"] = meta.PID
	}
	if meta.Status != "" {
		out["status"] = meta.Status
	}
	if meta.ExitCode != nil {
		out["exit_code"] = *meta.ExitCode
	}
	if meta.Reason != "" {
		out["reason"] = meta.Reason
	}
	if meta.RunStartUnknown {
		out["run_start_unknown"] = true
	}
	return out
}

// logMetadataForTarget is best effort: the log itself remains useful when a
// runtime service is between scans or a legacy runs.json entry lacks the newer fields.
// The extra context lets an agent join output back to the service and run it
// came from without parsing a human header or guessing from a file path.
func logMetadataForTarget(ctx context.Context, c *client.Client, target string, row *ports.ListeningPort) logMetadata {
	meta := logMetadata{}
	if row != nil {
		meta.PID = row.PID
		meta.Status = "running"
		if row.RunID != "" || row.Tag != "" || row.RunGroup != "" {
			meta.Service = row.Tag
			meta.RunID = row.RunID
			if row.RunRootPID > 0 {
				meta.PID = row.RunRootPID
			}
		}
	}
	if _, err := strconv.Atoi(target); err == nil {
		return meta
	}
	meta.Service = target

	group := ""
	if wd, err := os.Getwd(); err == nil {
		group, _ = projectAt(wd)
	}
	// Best effort by construction, but from the same set every other reader
	// uses: a name this cannot resolve is a name the rest of the CLI cannot
	// resolve either.
	records, err := worktreeRuns(ctx, c, group)
	if err != nil {
		return meta
	}
	// Live generations come first, matching selectRunForLogs: a name the
	// service is running now is not answered by an older finished generation.
	for _, rec := range records {
		if rec.Name == target && rec.Status != "exited" {
			return logMetadataFromRun(rec)
		}
	}
	for _, rec := range records {
		if rec.Name == target {
			return logMetadataFromRun(rec)
		}
	}
	return meta
}

func logMetadataFromRun(rec rpc.RunRecord) logMetadata {
	return logMetadata{
		Service:  rec.Name,
		RunID:    rec.ID,
		PID:      rec.PID,
		Status:   rec.Status,
		ExitCode: rec.ExitCode,
		Reason:   rec.Reason,
	}
}

// streamLogsJSON prints one JSON object per line as the log arrives — the same
// NDJSON shape the subscription streams use (docs/cli.md). A follower has no
// end to wrap an array around, and buffering until one arrived would defeat
// the point of following.
func streamLogsJSON(s *client.Stream, meta logMetadata) error {
	enc := json.NewEncoder(os.Stdout)
	enc.SetEscapeHTML(false)
	for raw := range s.Chunks() {
		var chunk rpc.PortsLogsChunk
		if err := json.Unmarshal(raw, &chunk); err != nil {
			continue
		}
		if err := enc.Encode(logLineJSON(chunk.Source, visibleLogLine(chunk.Line), meta)); err != nil {
			return err
		}
	}
	if end := <-s.End(); end.Err != nil {
		return cliError(end.Err)
	}
	return nil
}

// printLogHeader reproduces what the direct path prints above the output: the
// files being tailed. A container's logs have never carried a header.
func printLogHeader(source string) {
	switch {
	case source == "" || strings.HasPrefix(source, "docker:"):
		return
	default:
		for _, part := range strings.Split(source, ", ") {
			fmt.Println(display.Dim("  " + part))
		}
		fmt.Println()
	}
}

// logSelector names one listener on the wire. It is the same selector for a
// one-shot read and for a follow, so the two cannot resolve different rows.
func logSelector(row ports.ListeningPort) rpc.Selector {
	return rpc.Selector{Port: &row.Port, BindAddress: strPtrOrNil(row.BindAddress)}
}

// runtimeServiceFindPort resolves one port through state.snapshot, so the header a command
// prints names the same process the runtime service is about to act on.
func runtimeServiceFindPort(ctx context.Context, c *client.Client, port int, bindIP string) (*ports.ListeningPort, error) {
	rows, err := runtimeServiceList(ctx, c)
	if err != nil {
		return nil, cliError(err)
	}
	return selectBoundPort(rows, port, bindIP)
}

// selectBoundPort is the pure half of the lookup: exactly one row, or the
// documented not_found/ambiguous answer with the --ip remedy.
func selectBoundPort(rows []ports.ListeningPort, port int, bindIP string) (*ports.ListeningPort, error) {
	matches := listenersOnPort(rows, port, bindIP)
	if len(matches) > 1 {
		return nil, ambiguousBoundPort(port, matches)
	}
	if len(matches) == 1 {
		return &matches[0], nil
	}
	if bindIP != "" {
		return nil, fail("not_found", "no process found listening on %s:%d", bindIP, port)
	}
	return nil, fail("not_found", "no process found listening on port %d", port)
}

// listenersOnPort is the filter half: every row the selector could mean, in
// table order.
func listenersOnPort(rows []ports.ListeningPort, port int, bindIP string) []ports.ListeningPort {
	var hits []ports.ListeningPort
	for _, listener := range rows {
		if listener.Port != port {
			continue
		}
		if bindIP != "" && listener.BindAddress != bindIP {
			continue
		}
		hits = append(hits, listener)
	}
	return hits
}

// ambiguousBoundPort names the addresses a port answers on and the flag that
// picks one. Picking silently would act on a process the caller did not mean.
func ambiguousBoundPort(port int, matches []ports.ListeningPort) error {
	addrs := make([]string, 0, len(matches))
	for _, match := range matches {
		addrs = append(addrs, match.BindAddress)
	}
	return failHint("ambiguous",
		fmt.Sprintf("port %d is bound to multiple addresses: %s", port, strings.Join(addrs, ", ")),
		fmt.Sprintf("use --ip to specify which one (e.g. --ip %s)", addrs[0]))
}

func init() {
	logsCmd.Flags().BoolVarP(&logsFollow, "follow", "f", true, "Follow log output (stream continuously)")
	logsCmd.Flags().BoolVar(&logsOnceFlag, "once", false, "Print what is there and exit (same as --follow=false)")
	logsCmd.Flags().IntVarP(&logsLinesFlag, "lines", "n", 10, "Number of trailing lines to show before following")
	logsCmd.Flags().BoolVar(&logsJSONFlag, "json", false,
		"Output as JSON: one document when reading once, one object per line while following")
	logsCmd.Flags().String("ip", "", "Specify bind address when a port is bound to multiple IPs")
	logsCmd.Flags().StringVar(&logsRunFlag, "run", "",
		"Read one run's output instead of the whole log file: `current` or a run ID")
	logsCmd.Flags().BoolVar(&logsFirstErr, "first-error", false,
		"Print the first line matching error, exception, fatal, panic or traceback (needs --run)")
	rootCmd.AddCommand(logsCmd)
}

func completeLogTarget(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
	if len(args) > 0 {
		return nil, cobra.ShellCompDirectiveNoFileComp
	}
	return completePort(cmd, args, toComplete)
}
