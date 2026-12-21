package cmd

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/sheathedsharp/option-berth/engine/internal/attn"
	"github.com/sheathedsharp/option-berth/engine/internal/codefacts"
	"github.com/sheathedsharp/option-berth/engine/internal/display"
	"github.com/sheathedsharp/option-berth/engine/internal/draft"
	"github.com/sheathedsharp/option-berth/engine/internal/git"
	"github.com/sheathedsharp/option-berth/engine/internal/groups"
	"github.com/sheathedsharp/option-berth/engine/internal/impact"
	"github.com/sheathedsharp/option-berth/engine/internal/paths"
	"github.com/sheathedsharp/option-berth/engine/internal/ports"
	"github.com/sheathedsharp/option-berth/engine/internal/runs"
	"github.com/sheathedsharp/option-berth/engine/internal/runtimecore"
	"github.com/sheathedsharp/option-berth/engine/internal/runtimesvc/rpc"
	"github.com/sheathedsharp/option-berth/engine/internal/servicefacts"
	"github.com/sheathedsharp/option-berth/engine/internal/state"
	"github.com/spf13/cobra"
)

// statusExitsShown caps how many finished runs the aggregate carries. The
// question it answers is "why did this last fail", which is about the last one
// or two — the whole registry is a different command's business.
const statusExitsShown = 5

// statusFilesShown caps the changed-file rows a full status carries. The list
// is unbounded in git, and a dirty monorepo can make one status read larger
// than the rest of the document combined. `oberth git files` still returns all
// of them, and the document says how many were left out.
const statusFilesShown = 100

var (
	statusJSONFlag     bool
	statusNoMarkFlag   bool
	statusBriefFlag    bool
	statusOnlyFlag     []string
	statusWatchFlag    bool
	statusIntervalFlag time.Duration
)

var statusCmd = &cobra.Command{
	Use:     "status [path]",
	Short:   "This project right now, and what changed since you last looked",
	GroupID: commandGroupFacts,
	Long: "`oberth status --json --brief` is the compact runtime read: pair `--json` with\n" +
		"`--brief` when you only need services, ports, health and exit facts — the same\n" +
		"fields agents branch on, without manifest copies, git or change ledger.\n\n" +
		"One read for the start of a work session: what the manifest declares, what is\n" +
		"actually running, which listeners belong to it, what the repository looks\n" +
		"like, whether a drafted manifest is waiting to be adopted — and, from the second\n" +
		"run on, what changed since the last one.\n\n" +
		"The document joins the manifest, its runtime evidence, and the repository summary\n" +
		"in one worktree-scoped answer. `ports[]` are the listeners attributed to this\n" +
		"worktree; detail stays where it was: `git diff` for lines, `logs` for output.\n" +
		"It reports and does not judge: the change list is facts, with no verdict about\n" +
		"whether any of it is good.\n\n" +
		"This command writes its own mark, in " + shortPath(paths.SeenCLI()) + " —\n" +
		"that is what the next run compares against. `oberth status --no-mark` looks\n" +
		"without moving it. The mark is this command's own file: the app keeps one of its\n" +
		"own, because a window that re-reads every few seconds must not move an anchor an\n" +
		"agent set before starting work. When a deterministic service or dependency anomaly exists, status\n" +
		"also publishes a derived agent attention artifact under BERTH_HOME; it never calls a model\n" +
		"or executes an action for that artifact.\n\n" +
		"With --json --brief the answer is the runtime facts only — services, ports, health,\n" +
		"the current exit reason and the next step — without the manifest copies, drafts,\n" +
		"git summary or change ledger. It is the cheapest read for an agent that already\n" +
		"knows which service it is working on: narrow it further with --only <service>.\n\n" +
		"With --watch (-w) the same read refreshes on a live dashboard: the services, the\n" +
		"runtime service and the agent link, with a carrier pigeon that flies while facts\n" +
		"are moving, perches while they are not, and raises an alert when something is\n" +
		"broken. Watching never moves the mark `--no-mark` protects; q, Esc and Ctrl-C\n" +
		"leave the screen, r refreshes immediately.",
	Args: cobra.MaximumNArgs(1),
	RunE: statusRun,
}

func init() {
	statusCmd.Flags().BoolVar(&statusJSONFlag, "json", false, "Output as JSON (pair with --brief for compact runtime facts)")
	statusCmd.Flags().BoolVar(&statusNoMarkFlag, "no-mark", false,
		"Show the change without moving the mark this command compares against")
	statusCmd.Flags().StringSliceVar(&statusOnlyFlag, "only", nil,
		"Only these services and their dependencies (comma separated)")
	statusCmd.Flags().BoolVar(&statusBriefFlag, "brief", false,
		"Keep only runtime facts: status, ports, health, exit reason and next step")
	statusCmd.Flags().BoolVarP(&statusWatchFlag, "watch", "w", false,
		"Live-refreshing dashboard of services, the runtime service and the agent link")
	statusCmd.Flags().DurationVar(&statusIntervalFlag, "interval", time.Second,
		"Refresh interval for --watch (minimum "+statusWatchMinInterval.String()+")")
	rootCmd.AddCommand(statusCmd)
}

// statusDocument is what `status --json` prints. Every object in it belongs to
// another command too, so a reader learns one shape per kind of thing.
type statusDocument struct {
	// manifestMissing says the group is known only from its runtime facts: no
	// oberth.yaml declares its services. An empty service list then means
	// "nothing to read", not "nothing declared", and the two must not be
	// printed as the same answer. It stays off the wire: the full document
	// already publishes a null `worktree.config_path` for this state.
	manifestMissing bool
	Scope           display.Scope `json:"scope"`
	Worktree        state.Group   `json:"worktree"`
	Ports           []state.Port  `json:"ports"`
	// allPorts is the whole scan, including listeners attributed to another
	// worktree or to none at all. A declared service's port can be held by a
	// process this worktree does not own, and the holder is exactly the fact a
	// reader needs. It stays off the wire: `ports[]` is this worktree's own.
	allPorts []state.Port
	Git      *git.Tree       `json:"git,omitempty"`
	Drafts   []draft.Pending `json:"drafts"`
	// Runs are the live runs this worktree owns, from the same resolver every
	// command reads. It is the symmetric half of Exits: without it a run that
	// holds no listener appears in no section at all, which is how an
	// `oberth start -d` worker became visible only to `ps`.
	Runs  []rpc.RunRecord `json:"runs"`
	Exits []rpc.RunRecord `json:"exits"`
	// AttnPath points to a derived, fact-only handoff for an optional
	// agent adapter. It is absent when there is no current anomaly.
	AttnPath string `json:"attn_path,omitempty"`
	// AttnRevision lets an agent compare an artifact it read with the
	// exact deterministic facts represented by this status response.
	AttnRevision string `json:"attn_revision,omitempty"`
	// Attn says whether this handoff can be assessed right now. It is present
	// exactly when AttnPath is, so path presence means "there is an anomaly",
	// not "the person opted in".
	Attn *statusAttn `json:"attn,omitempty"`
	// attnEvent is whether the deterministic classifier derived a definite
	// anomaly. It never reaches the wire: it drives the one-line offer of the
	// enhancement, which must stay reachable while the assessment is off.
	attentionExits []rpc.RunRecord
	attnEvent      bool
	// notesSummary is how many Attention notes are still open for this
	// worktree. It never reaches the wire either: it is the one line that
	// tells a reader at the entry point that `attn notes` has open work.
	notesSummary attn.NotesSummary
	// Changed is absent on the first run: there is nothing to compare against,
	// which is not the same as nothing having changed (`empty` inside says
	// that).
	Changed *statusChange `json:"changed,omitempty"`
	// Observation is present when the listener table could not be trusted.
	// Ports and port_actual are then unknown, not empty; the manifest and run
	// records still describe what was declared and started.
	Observation *rpc.ObservationStatus `json:"observation,omitempty"`
	// Diagnosis is the causal half of the same facts: which failure started a
	// dependency cascade, which services it explains, and the first action
	// worth taking. It is omitted when the world is clean or idle, so a healthy
	// status document keeps its existing shape.
	Diagnosis *runtimecore.CausalDiagnosis `json:"diagnosis,omitempty"`
	// bridge is this worktree's link to the runtime service and the coding
	// agent, read from facts that already exist. It is the human screen's
	// explanation of "is this wired, and what is oberth doing"; it stays off the
	// wire like manifestMissing, so `--json` keeps its documented shape.
	bridge *statusBridge
}

func statusRun(cmd *cobra.Command, args []string) error {
	if err := validateStatusWatchFlags(cmd); err != nil {
		return err
	}
	dir, err := statusDir(args)
	if err != nil {
		return err
	}
	if statusWatchFlag {
		return statusWatch(cmd, dir)
	}
	inspected, err := execInspect(cmd.Context(), inspectExecOpts{
		WorktreeDir:      dir,
		Only:             statusOnlyFlag,
		Mark:             !statusNoMarkFlag,
		NoRuntimeService: noRuntimeServiceFlag,
		SkipWorld:        true,
	})
	if err != nil {
		return err
	}
	doc := inspected.Status
	statusEvidence := func() map[string]int64 {
		ev := map[string]int64{}
		if n := len(doc.Worktree.Services); n > 0 {
			ev[impact.MetricServices] = int64(n)
		}
		if doc.Diagnosis != nil {
			if rc := len(doc.Diagnosis.RootCauses); rc > 0 {
				ev[impact.MetricRootCauses] = int64(rc)
			}
			imp := 0
			for _, cause := range doc.Diagnosis.RootCauses {
				imp += len(cause.Impacted)
			}
			if imp > 0 {
				ev[impact.MetricImpacted] = int64(imp)
			}
		}
		return ev
	}
	if statusBriefFlag {
		if statusJSONFlag {
			recordImpact(impact.Event{
				Action:       impact.ActionInspect,
				Channel:      impact.ChannelCLIJSON,
				WorktreeRoot: doc.Scope.Root,
				Evidence:     statusEvidence(),
			})
			return printJSON(inspected.Brief)
		}
		printStatusBrief(doc)
		return nil
	}
	if statusJSONFlag {
		recordImpact(impact.Event{
			Action:       impact.ActionInspect,
			Channel:      impact.ChannelCLIJSON,
			WorktreeRoot: doc.Scope.Root,
			Evidence:     statusEvidence(),
		})
		return printJSON(doc)
	}
	// The bridge is collected only for the full human view: --json, --brief and
	// `runtime inspect` never print it and pay nothing for a dial or telemetry read.
	doc.bridge = collectStatusBridge(cmd.Context(), doc)
	printStatus(doc)
	return nil
}

// statusDir is the directory a status read is about: the argument, or the
// working directory when there is none.
func statusDir(args []string) (string, error) {
	if len(args) == 1 {
		dir := strings.TrimSpace(args[0])
		if dir == "" {
			return "", usageError{fmt.Errorf("the path is empty")}
		}
		return dir, nil
	}
	wd, err := os.Getwd()
	if err != nil {
		return "", fmt.Errorf("resolving the working directory: %w", err)
	}
	return wd, nil
}

// statusProject names the project a directory sits in. Saying which directory
// was looked at is the difference between "you are in the wrong place" and
// "this project has no manifest yet".
func statusProject(dir string) (name, root string, err error) {
	if n, r := projectAt(dir); n != "" {
		return n, r, nil
	}
	return "", "", failHint("not_found",
		fmt.Sprintf("no project at or above %s: no %s there, and it is not a git checkout",
			shortPath(dir), groups.ConfigName),
		"`oberth init` writes one; run status inside a directory that contains it")
}

// refreshConfigIndexWith asks the runtime service to read dir's manifest into
// its index when the runtime service has lost a project's path, which is what a
// renamed or moved directory leaves behind. It reports whether a manifest
// existed to read; a registration that fails is not worth failing the whole read over.
func refreshConfigIndexWith(ctx context.Context, dir string, noRuntimeService bool) bool {
	c := runtimeServiceClientWith(ctx, noRuntimeService)
	if c == nil {
		return false // no runtime_service: the direct-scan path is its own authority
	}
	defer c.Close()
	path := manifestAt(dir)
	if path == "" {
		return false
	}
	var res rpc.GroupsConfigGetResult
	if err := c.Call(ctx, "groups.config.get", rpc.GroupsConfigGetParams{Path: &path}, &res); err != nil {
		return false
	}
	return true
}

// manifestAt is the path of a project's manifest in dir, if one exists. It
// prefers the current spelling and falls back to the supported aliases.
func manifestAt(dir string) string {
	for _, name := range groups.ConfigNames() {
		p := filepath.Join(dir, name)
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return ""
}

// buildStatusDocument is the read behind `status`, without the printing.
//
// mark is what `--no-mark` turns off: looking at the change without moving the
// anchor the next run compares against.
func buildStatusDocument(ctx context.Context, dir string, mark bool, only []string) (statusDocument, error) {
	return buildStatusDocumentWith(ctx, dir, mark, only, noRuntimeServiceFlag)
}

func buildStatusDocumentWith(ctx context.Context, dir string, mark bool, only []string, noRuntimeService bool) (statusDocument, error) {
	name, root, err := statusProject(dir)
	if err != nil {
		return statusDocument{}, err
	}

	// One snapshot for everything the runtime service knows: the group row already
	// carries the join between the manifest and reality (running, port_actual,
	// last_exit), and its ports are the "actually listening" half.
	pp, gg, obs, err := groupRowsObservedWith(ctx, noRuntimeService)
	if err != nil {
		return statusDocument{}, err
	}
	var (
		liveRuns  []rpc.RunRecord
		haveRuns  bool
		exits     []rpc.RunRecord
		haveExits bool
	)
	var group *state.Group
	for i := range gg {
		if gg[i].Name == name {
			group = &gg[i]
			break
		}
	}
	if group == nil {
		// The runtime service may have lost this project: it only knows roots it has read
		// once (UPSTREAM), so a directory that was renamed or moved keeps its
		// manifest here while the runtime service's index still points at the gone path.
		// Reading the manifest once brings it into the index; then re-read.
		if refreshConfigIndexWith(ctx, root, noRuntimeService) {
			pp, gg, obs, err = groupRowsObservedWith(ctx, noRuntimeService)
			if err != nil {
				return statusDocument{}, err
			}
			for i := range gg {
				if gg[i].Name == name {
					group = &gg[i]
					break
				}
			}
		}
		if group == nil {
			// A stopped project with no listener may not have reached the runtime service's
			// long-lived index yet. Read the manifest directly so the primary
			// command works on a fresh worktree without a separate discovery step.
			local, ok, readErr := localStatusGroupWith(ctx, root, name, pp, obs.Narrow(), noRuntimeService)
			if readErr != nil {
				return statusDocument{}, storageReadError(readErr)
			}
			if ok {
				group = local
			}
		}
		if group == nil {
			// A checkout without oberth.yaml can still own live or recently
			// exited ad-hoc runs (for example, `oberth start -d` while a server
			// is still compiling or a portless background worker). Surface
			// those runtime facts instead of failing with `not_found`.
			var exitErr error
			exits, exitErr = statusExitsAllWith(ctx, name, noRuntimeService)
			if exitErr != nil {
				return statusDocument{}, storageReadError(exitErr)
			}
			haveExits = true
			liveRuns = statusRunsWith(ctx, name, noRuntimeService)
			haveRuns = true
			if len(liveRuns) > 0 || len(exits) > 0 {
				rootCopy := root
				st := "stopped"
				if len(liveRuns) > 0 {
					st = "running"
				}
				group = &state.Group{
					Name:     name,
					Source:   state.SourceStart,
					RootDir:  &rootCopy,
					Status:   st,
					Members:  []int{},
					Services: []state.Service{},
					Machine:  []state.MachineRef{},
				}
				groups.DescribeGroup(group)
			}
		}
		if group == nil {
			return statusDocument{}, failHint("not_found",
				fmt.Sprintf("no project named %q", name),
				"a project needs an oberth.yaml; `oberth init` writes one")
		}
	}
	if group.RootDir != nil && *group.RootDir != "" {
		root = *group.RootDir
	}
	// An older runtime service does not publish the checkout identity yet; the value is
	// a pure function of the root, so status can still answer where to read it.
	if group.Identity == "" {
		group.Identity = groups.WorktreeTokenFor(root)
	}
	// This is the one expensive read status performs, and it is bounded and
	// limited to running services. The runtime service's scan path never does it. A
	// scoped read resolves its selection first so services outside `--only`
	// are never hashed.
	var codeSelection map[string]bool
	if len(only) > 0 {
		// An invalid selection is reported later, after the mark, exactly as
		// `--only` did before code facts existed. Here it only means there is
		// no selection to narrow the expensive read.
		if selected, selErr := statusOnlySelection(group.Services, only); selErr == nil {
			codeSelection = selected
		}
	}
	codefacts.Annotate(ctx, group, codeSelection)

	// The full scan is read beside the worktree's own listeners: a declared
	// service's port can be held by a process the scan attributed to another
	// worktree or to none at all, and that holder is the fact that keeps a
	// stopped-looking service from being started a second time.
	allPorts := state.FromListeningAll(pp)
	groups.StampServicePortRuns(allPorts, []state.Group{*group})
	ports := make([]state.Port, 0, len(allPorts))
	for _, p := range allPorts {
		if p.Group != nil && *p.Group == name {
			ports = append(ports, p)
		}
	}
	sort.Slice(ports, func(i, j int) bool { return ports[i].Port < ports[j].Port })

	// Git shells out and is the only part that can be slow; a project outside a
	// repository simply has none of it. The mark keeps the full file list, while
	// the printed document gets a bounded prefix: truncating before the ledger
	// would turn later files into "gone" on the next comparison.
	var tree *git.Tree
	var fullTree git.Tree
	if t, err := git.ReadTree(ctx, root); err == nil {
		fullTree = t
		capped := t
		capped.CapFiles(statusFilesShown)
		tree = &capped
		if group.Branch == "" && t.Branch != "" {
			group.Branch = t.Branch
		}
	}

	if !haveExits {
		var exitErr error
		exits, exitErr = statusExitsAllWith(ctx, name, noRuntimeService)
		if exitErr != nil {
			return statusDocument{}, storageReadError(exitErr)
		}
	}
	if !haveRuns {
		liveRuns = statusRunsWith(ctx, name, noRuntimeService)
	}
	// One resolver answers "which runs does this worktree have", and both
	// documents project from the answer. A read that could not produce it
	// leaves Runs null — unknown, not "started nothing".
	doc := statusDocument{
		manifestMissing: missingManifest(*group),
		Scope:           display.Scope{Kind: "worktree", Name: name, Root: root},
		Worktree:        *group,
		Runs:            liveRuns,
		Ports:           ports,
		allPorts:        allPorts,
		Git:             tree,
		Drafts:          []draft.Pending{},
		Exits:           statusExitDisplay(exits),
		attentionExits:  exits,
		Observation:     publicObservation(obs),
	}
	// Open notes are a read of one small document, not another scan. It is
	// what lets `status` itself say that Attention has open work, instead of
	// requiring a second `attn notes` round trip to find out.
	doc.notesSummary = attn.SummarizeNotes(paths.Dir(), root)
	// An older runtime service does not publish a service row's holder yet.
	// Fill only what is missing, from the full scan rather than doc.Ports: the
	// occupier may belong to another worktree.
	doc.Worktree.Services = applyServicePortHolders(doc.Worktree.Services, name, allPorts)
	// The direct read (no runtime service) has no snapshot of its own, and the runtime service's
	// runs.list may be older than the service row. Fill only what is still
	// missing, from the full scan rather than doc.Ports: the occupier may
	// belong to another worktree.
	applyExitPortHolders(doc.Exits, pp)
	doc.Diagnosis = statusDiagnosis(doc)
	if pending, ok := draft.PendingFor(name); ok {
		doc.Drafts = append(doc.Drafts, pending)
	}
	publishAttention(&doc)

	// The mark and the comparison. Looking without marking still compares — it
	// just does not move the anchor, which is what an agent wants when it is
	// looking at the shape rather than at the project.
	seen := loadStatusSeen()
	entry := statusSeenFrom(root, *group, ports, fullTree, time.Now())
	if mark {
		before, had := seen.mark(root, entry)
		if had {
			change := compareStatusSeen(before, entry)
			doc.Changed = &change
		}
	} else if before, had := seen.Roots[root]; had {
		change := compareStatusSeen(before, entry)
		doc.Changed = &change
	}

	return doc, nil
}

// worldPorts is the listener batch a reduction reads. It is the whole scan
// when this read saw one, so a holder outside this worktree can still be
// named; a document assembled without a scan falls back to its own listeners.
func (d statusDocument) worldPorts() []state.Port {
	if len(d.allPorts) > 0 {
		return d.allPorts
	}
	return d.Ports
}

// statusDiagnosis reduces the facts status already collected into the causal
// view. It performs no scan and no extra runtime service call: the manifest
// row, the listeners and the observation are all the world needs. A clean or
// idle worktree yields nil, which is why the healthy wire shape does not grow
// a diagnosis object.
func statusDiagnosis(doc statusDocument) *runtimecore.CausalDiagnosis {
	world := runtimecore.ReduceWorld(runtimecore.WorldInput{
		ObservedAt:  time.Now().UTC().Format(time.RFC3339),
		Group:       doc.Worktree,
		Ports:       doc.worldPorts(),
		Observation: doc.Observation,
		Exits:       statusExitEvidence(doc),
		FirstErrors: runtimeInspectFirstErrors(doc),
	})
	diagnosis := world.Diagnosis
	if diagnosis.Healthy && len(diagnosis.RootCauses) == 0 &&
		len(diagnosis.Drifts) == 0 && len(diagnosis.Loops) == 0 {
		return nil
	}
	return &diagnosis
}

// statusExitEvidence is the exit half of the world input, read from the same
// bounded rows the document publishes.
func statusExitEvidence(doc statusDocument) []runtimecore.ExitEvidence {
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

// statusAttn is the consent and assessment state of the published handoff.
// Assessment is "assessed" when the artifact already carries a validated
// result, "pending" when the configuration could assess it now, and
// "unavailable" otherwise; Reason carries the fixed code when nothing can run.
type statusAttn struct {
	Enabled    bool   `json:"enabled"`
	Reason     string `json:"reason,omitempty"`
	Assessment string `json:"assessment"`
}

// publishAttention makes the deterministic anomaly visible to an optional
// agent adapter without putting a model or network call in status' read path.
// Failure to publish the optional artifact never makes the facts unavailable.
//
// The artifact is a local fact derived by code: publishing it sends nothing
// anywhere, so consent is not what decides whether it exists. An `attn_path`
// means "there is an anomaly"; the adjacent `attn` block says whether an
// assessment is possible and why not. Keeping the two decisions separate means
// an agent can use the fact-only handoff, and offer the enhancement, without
// the person having configured a model first.
func publishAttention(doc *statusDocument) string {
	if doc == nil {
		return ""
	}
	doc.AttnPath = ""
	doc.AttnRevision = ""
	doc.Attn = nil
	doc.attnEvent = false
	facts := attn.Facts{
		WorktreeRoot: doc.Scope.Root,
		Branch:       doc.Worktree.Branch,
		Services:     make([]attn.Service, 0, len(doc.Worktree.Services)),
		Machine:      make([]attn.Machine, 0, len(doc.Worktree.Machine)),
	}
	for _, service := range doc.Worktree.Services {
		// Listener absence is not evidence of a stopped service under degraded observation.
		// An owner-recorded exit is positive evidence: preserve its declared
		// service identity even when listeners cannot currently be observed.
		if runtimeObservationUnknown(*doc) && !service.Running && service.RunID == nil && service.LastExit == nil {
			continue
		}
		item := attn.Service{
			Name:    service.Name,
			Running: service.Running,
		}
		if service.HealthStatus != nil {
			item.HealthStatus = service.HealthStatus.Status
			item.HealthCode = service.HealthStatus.Code
			item.HealthReason = service.HealthStatus.Reason
		}
		if service.Port != nil {
			port := *service.Port
			item.DeclaredPort = &port
		}
		if service.PortActual != nil {
			port := *service.PortActual
			item.ActualPort = &port
		}
		if service.LogPath != nil {
			item.LogPath = *service.LogPath
		}
		if service.RunID != nil {
			item.RunID = *service.RunID
		}
		if service.StartedAt != nil {
			item.StartedAt = *service.StartedAt
		}
		if service.LastExit != nil {
			item.LastExit = &attn.Exit{
				Code:   service.LastExit.Code,
				Reason: service.LastExit.Reason,
				RunID:  service.LastExit.RunID,
			}
			if at, err := time.Parse(time.RFC3339Nano, service.LastExit.At); err == nil {
				item.LastExit.At = at
			}
		}
		facts.Services = append(facts.Services, item)
	}
	for _, machine := range doc.Worktree.Machine {
		facts.Machine = append(facts.Machine, attn.Machine{
			Name: machine.Name, Port: machine.Port, Listening: machine.Listening,
		})
	}
	for _, port := range doc.Ports {
		item := attn.Listener{Port: port.Port, Cwd: port.Cwd}
		if port.ProjectRoot != nil {
			item.ProjectRoot = *port.ProjectRoot
		}
		facts.Listeners = append(facts.Listeners, item)
	}
	for _, run := range doc.Exits {
		at, err := time.Parse(time.RFC3339Nano, run.ExitedAt)
		if err != nil {
			continue
		}
		facts.History = append(facts.History, attn.ExitHistory{
			Service: run.Name, Reason: run.Reason, RunID: run.ID, At: at,
		})
	}
	for _, run := range runtimeRunFacts(*doc) {
		item := attn.Service{Name: run.Name, RunID: run.ID, RunOnly: true, StartedAt: run.StartedAt, Running: run.Status == "running" || run.Status == "starting"}
		if run.Status == "exited" && run.ExitCode != nil {
			at, _ := time.Parse(time.RFC3339Nano, run.ExitedAt)
			item.LastExit = &attn.Exit{RunID: run.ID, Code: *run.ExitCode, Reason: run.Reason, At: at}
		}
		facts.Runs = append(facts.Runs, item)
	}
	facts.StateRevision = attn.Revision(facts)
	facts.ObservedAt = time.Now().UTC()
	artifact, ok := attn.Derive(facts, facts.ObservedAt, attn.DefaultTTL)
	if !ok {
		// No anomaly: there is nothing to offer and nothing to publish.
		_ = attn.Clear(paths.Dir(), doc.Scope.Root)
		return ""
	}
	doc.attnEvent = true
	path, err := attn.Write(paths.Dir(), artifact)
	if err != nil {
		return ""
	}
	doc.AttnPath = path
	doc.AttnRevision = artifact.StateRevision
	doc.Attn = attnState(path)
	return path
}

// attnState reports whether the published artifact can be assessed now. It
// reads consent for this process, never the artifact, and never contacts an
// endpoint.
func attnState(path string) *statusAttn {
	consent := attnResolvedConsent()
	state := &statusAttn{Enabled: consent.Enabled, Reason: consent.Reason, Assessment: "unavailable"}
	if stored, err := attn.Read(path); err == nil && stored.Assessment != nil {
		state.Assessment = "assessed"
		return state
	}
	if consent.Enabled && consent.Reason == "" {
		state.Assessment = "pending"
	}
	return state
}

// localStatusGroupWith is the cold-start fallback for a manifest the runtime service has
// not indexed yet. It uses the same resolver and state conversion as the
// normal scan path, joined to authoritative durable history through the owner
// online or the same read-only database offline.
func localStatusGroupWith(ctx context.Context, root, name string, pp []ports.ListeningPort, narrow, noRuntimeService bool) (*state.Group, bool, error) {
	index := groups.NewIndex()
	index.Observe(root)
	rows := make([]state.Port, 0, len(pp))
	for _, p := range pp {
		rows = append(rows, state.FromListening(p))
	}
	// Include local run history: when the listener table is unavailable this
	// is the only evidence that a declared service was started and is alive.
	history, err := directRunHistoryWith(ctx, noRuntimeService)
	if err != nil {
		return nil, false, err
	}
	for _, candidate := range groups.GroupsWith(rows, index, history, narrow) {
		if candidate.Name == name {
			copy := candidate
			return &copy, true, nil
		}
	}
	return nil, false, nil
}

// publicObservation keeps the healthy wire shape unchanged: an observable
// process reading a complete table has no observation object. Any other
// verdict is a fact the reader needs before treating an empty port list as
// idle — including an observable verdict whose table is narrow, because
// absence from that table is unknown rather than free.
//
// It also keeps a verdict that reports a recovery, even though nothing limits
// the table any more: "healthy since when" is a fact only that object carries,
// and dropping it would leave an agent unable to tell a machine that has always
// been fine from one that just came back.
func publicObservation(obs *rpc.ObservationStatus) *rpc.ObservationStatus {
	if obs == nil ||
		(obs.State == string(ports.ObservationObservable) && !obs.Narrow() && obs.RecoveredAt == "") {
		return nil
	}
	return obs
}

// statusRuns is this worktree's live runs from the one run-set resolver. It is
// best effort for the same reason log metadata is: a status read must still
// publish the facts it did read. A failure yields nil — unknown — which is not
// the empty slice that says the worktree started nothing.
//
// A nameless worktree gets nothing: the resolver's "" means "every run in the
// ledger", which is the right answer for a refusal about an unknown project and
// the wrong one for a document that speaks for one checkout.
func statusRuns(ctx context.Context, group string) []rpc.RunRecord {
	return statusRunsWith(ctx, group, noRuntimeServiceFlag)
}

func statusRunsWith(ctx context.Context, group string, noRuntimeService bool) []rpc.RunRecord {
	if group == "" {
		return nil
	}
	c := runtimeServiceClientWith(ctx, noRuntimeService)
	if c != nil {
		defer c.Close()
	}
	records, err := worktreeRunsWith(ctx, c, group, noRuntimeService)
	if err != nil {
		return nil
	}
	live := make([]rpc.RunRecord, 0, len(records))
	for _, record := range records {
		if record.Status == "exited" {
			continue
		}
		live = append(live, record)
	}
	return live
}

// Display caps never limit task truth: exact run selections use these existing durable rows.
func statusExitDisplay(rows []rpc.RunRecord) []rpc.RunRecord {
	if len(rows) > statusExitsShown {
		return rows[:statusExitsShown]
	}
	return rows
}

// statusExitsAllWith reads durable ended-run evidence through the owning Store
// online, or the same database read-only offline. Failure is never an empty success.
func statusExitsAllWith(ctx context.Context, group string, noRuntimeService bool) ([]rpc.RunRecord, error) {
	rows, err := storedRunExitsWith(ctx, noRuntimeService)
	if err != nil {
		return nil, err
	}
	records := make([]rpc.RunRecord, 0, len(rows))
	for _, row := range rows {
		if row.Group != group {
			continue
		}
		records = append(records, exitRunRecord(row))
	}
	// A host that was stopped while a recorded run died never got to record
	// the ending. The mirror still has that run; publishing the older durable
	// exit under the same name would present a superseded generation as the
	// newest fact. Merge the derived ending, newest first, and let a durable
	// record win when both describe the same run.
	records = mergeExitRecords(records, unobservedEndings(group))
	sortStatusExits(records)
	applyExitHints(records)
	return records, nil
}

// unobservedEndings is the read-only half of recovery: a recorded run whose
// process is gone and which has no durable exit yet. The runtime service will
// turn it into a durable fact on its next start; until then status must not
// pretend the run never existed.
func unobservedEndings(group string) []rpc.RunRecord {
	snapshot := runs.Snapshot()
	if snapshot == nil {
		return nil
	}
	out := make([]rpc.RunRecord, 0)
	for _, entry := range snapshot.Active() {
		if entry.GroupOf() != group || runs.PIDAlive(entry.PID) {
			continue
		}
		code := state.ExitCodeUnknown
		// The ending changes only how the run is classified: every fact about
		// what was run comes from the one live conversion, so a field added
		// there reaches this record too.
		record := liveRunRecord(entry)
		record.Status = "exited"
		record.ExitCode = &code
		record.Reason = state.ExitEndedUnobserved
		out = append(out, record)
	}
	return out
}

// normalizeStartedAt keeps the wire spelling of the mirror's start time. An
// unreadable timestamp stays empty: the ending is still a fact, only its
// ordering anchor is unknown.
func normalizeStartedAt(value string) string {
	at, err := time.Parse(time.RFC3339Nano, value)
	if err != nil {
		return ""
	}
	return at.UTC().Format(time.RFC3339)
}

// mergeExitRecords keeps one row per run. A durable exit is the more precise
// fact for the same generation, so it wins over the derived ending.
func mergeExitRecords(durable, derived []rpc.RunRecord) []rpc.RunRecord {
	seen := make(map[string]bool, len(durable)+len(derived))
	out := make([]rpc.RunRecord, 0, len(durable)+len(derived))
	for _, batch := range [][]rpc.RunRecord{durable, derived} {
		for _, record := range batch {
			key := exitRecordKey(record)
			if seen[key] {
				continue
			}
			seen[key] = true
			out = append(out, record)
		}
	}
	return out
}

func exitRecordKey(record rpc.RunRecord) string {
	if record.ID != "" {
		return "id:" + record.ID
	}
	return "pid:" + strconv.Itoa(record.PID) + "/" + record.StartedAt
}

// sortStatusExits is the one ordering the document publishes: newest first,
// with an unobserved ending ordered by its start when it has no exit time.
func sortStatusExits(records []rpc.RunRecord) {
	sort.SliceStable(records, func(i, j int) bool {
		return exitTime(records[i]).After(exitTime(records[j]))
	})
}

// exitHint is the next command for one finished run, or empty when the run
// left no log to read. It is a file-existence check, not a claim that the
// process ever started: a spawn failure after the log was opened has a file,
// and a deleted or rotated-away log has none.
func exitHint(run rpc.RunRecord) string {
	if run.Name == "" || !isFailureReason(run.Reason) || run.LogPath == "" {
		return ""
	}
	info, err := os.Stat(run.LogPath)
	if err != nil || !info.Mode().IsRegular() {
		return ""
	}
	return logsHint(run.Name)
}

// applyExitHints fills a next step the runtime service did not supply. Only empty fields
// are written, so a newer runtime service's richer hint wins.
func applyExitHints(records []rpc.RunRecord) {
	for i := range records {
		if records[i].Hint == "" {
			records[i].Hint = exitHint(records[i])
		}
	}
}

// applyServicePortHolders fills the holder a runtime service did not publish
// for a declared service that is not running. The read has the whole scan in
// hand, so an older service — one that only reports the failed run's holder —
// still answers "what is on that port" instead of leaving a stopped-looking
// service whose port answers. A running row is left alone: its holder comes
// from the runtime service's own join, and a listener the scan cannot attribute
// is already reported by the brief projection.
//
// The slice is copied before the first write: it belongs to the snapshot the
// runtime service published.
func applyServicePortHolders(services []state.Service, group string, all []state.Port) []state.Service {
	if len(all) == 0 || len(services) == 0 {
		return services
	}
	out := services
	cloned := false
	for i := range services {
		svc := services[i]
		if svc.PortHolder != nil || svc.Running || svc.Port == nil || *svc.Port <= 0 {
			continue
		}
		runID := ""
		if svc.LastExit != nil {
			runID = svc.LastExit.RunID
		}
		holder := servicefacts.FindPortHolder(all, servicefacts.PortHolderQuery{
			Port: *svc.Port, Group: group, Service: svc.Name, RunID: runID,
		})
		if holder == nil {
			continue
		}
		if !cloned {
			out = append([]state.Service(nil), services...)
			cloned = true
		}
		out[i].PortHolder = holder
	}
	return out
}

// applyExitPortHolders fills port_holder evidence that the read path could not
// attach. records is modified in place; a holder a runtime service already joined from
// its own snapshot is never overwritten. listening is the full scan, not the
// worktree's own ports: the occupier may belong to another worktree.
func applyExitPortHolders(records []rpc.RunRecord, listening []ports.ListeningPort) {
	var rows []state.Port
	for _, p := range listening {
		rows = append(rows, state.FromListening(p))
	}
	for i := range records {
		run := &records[i]
		if run.PortHolder != nil || run.Reason != "port_occupied" || run.PortHint == nil {
			continue
		}
		run.PortHolder = servicefacts.FindPortHolder(rows, servicefacts.PortHolderQuery{
			Port: *run.PortHint, Group: run.Group, Service: run.Name, RunID: run.ID,
		})
	}
}

// observationSourceLabel names the collector a limited listener table came
// from, so a row's cue says which tool could not see the port. A merge of
// several collectors is named as the chain that produced it.
func observationSourceLabel(obs *rpc.ObservationStatus) string {
	if obs == nil {
		return "lsof"
	}
	if obs.Source != "" {
		return obs.Source
	}
	if len(obs.Sources) > 0 {
		return strings.Join(obs.Sources, "+")
	}
	return "lsof"
}

// portHolderNote renders who holds the failed port in the fewest words that
// still answer "may I stop it?".
func portHolderNote(holder *state.PortHolder, group string) string {
	if holder == nil {
		return ""
	}
	who := holder.Command
	if who == "" {
		who = "a process"
	}
	if holder.PID > 0 {
		who += fmt.Sprintf(" (pid %d)", holder.PID)
	}
	switch holder.Kind {
	case state.PortHolderRun:
		where := "another worktree's option-berth service"
		if holder.Group == group {
			where = "this worktree's option-berth service"
		}
		who += " · " + where
		if holder.Name != "" {
			who += " " + holder.Name
		}
	case state.PortHolderPrevious:
		who += " · previous run of this service"
	case state.PortHolderListener:
		where := "a listener attributed to another worktree"
		if holder.Group == group {
			where = "a listener in this worktree"
		}
		who += " · " + where
		if holder.Group != "" {
			who += " (" + holder.Group + ")"
		}
	default:
		who += " · ownership unknown"
	}
	return who
}
func exitTime(run rpc.RunRecord) time.Time {
	if at, err := time.Parse(time.RFC3339, run.ExitedAt); err == nil {
		return at
	}
	// An ending observed by a stopped host has no exit time, but its run still
	// started after every generation before it. Ordering by the start keeps the
	// unobserved ending above the older exits it superseded instead of letting
	// the zero time sort it last.
	if at, err := time.Parse(time.RFC3339, run.StartedAt); err == nil {
		return at
	}
	return time.Time{}
}

// printStatus renders the aggregate for a person.
//
// The labels are a fixed-width column, one line each — the same reading posture
// as a reading table, so a glance down the left edge answers "what kinds of
// things are in here" before any of it is read. Nothing is phrased as a
// verdict: the change line lists what moved, not whether it should have.
func printStatus(doc statusDocument) {
	printStatusHead(doc)
	printStatusLink(doc)
	printStatusServices(doc)
	printStatusMachine(doc)
	printStatusResources(doc)
	printStatusListeners(doc)
	printStatusCode(doc)
	printStatusFailure(doc)
	printStatusDiagnosis(doc)
	printStatusDraft(doc)
	printStatusChange(doc)
}

// printStatusLink is the two-line answer to "is this checkout wired, and what
// is oberth doing for it". It is the full view's block only: --brief keeps the
// runtime facts and pays nothing for a dial or a telemetry read, and a document
// built by hand (a fixture, a projection) has no bridge to print.
func printStatusLink(doc statusDocument) {
	if doc.bridge == nil {
		return
	}
	statusLine("link", doc.bridge.linkLine())
	statusLine("help", projectHelpSummary(doc).String())
}

// printStatusBrief is the human half of --brief: the same service, dependency
// and failure rows, without the repository summary, drafts or change line. It
// excludes no fact that explains whether a service is running.
func printStatusBrief(doc statusDocument) {
	printStatusHead(doc)
	printStatusServices(doc)
	printStatusMachine(doc)
	printStatusResources(doc)
	printStatusListeners(doc)
	printStatusFailure(doc)
	printStatusDiagnosis(doc)
}

func printStatusHead(doc statusDocument) {
	head := display.Bold(doc.Worktree.Name)
	if doc.Worktree.Branch != "" {
		// The branch is the accent, not a status colour: it identifies the
		// checkout the way the terracotta capsule marks the brand.
		head += " " + display.Accent("["+doc.Worktree.Branch+"]")
	}
	if doc.Scope.Root != "" {
		head += "  " + display.Dim(shortPath(doc.Scope.Root))
	}
	head += "  " + statusHealthBadge(doc)
	fmt.Println(head)

	// Open Attention notes are a fact the tables below do not carry: they come
	// from the notes document the Runtime Service keeps, not from this read's
	// manifest and listener rows. One line, and only while something is open.
	if doc.notesSummary.Active > 0 {
		statusLine("notes", notesSummaryText(doc.notesSummary))
	}

	// The line speaks only when the table is limited or unreadable. A verdict
	// that only reports a recovery limits nothing, so it stays a --json fact
	// instead of a warning above a complete list of listeners.
	if obs := doc.Observation; obs != nil &&
		(obs.Narrow() || obs.State != string(ports.ObservationObservable)) {
		// An observable narrow table still lists this user's ports; saying
		// "unknown" above them would erase what the reader can see. Only a
		// verdict that could not read a table takes the stronger word.
		label := display.Yellow("unknown")
		detail := obs.Detail
		if obs.State == string(ports.ObservationObservable) {
			label = display.Yellow("limited")
			if src := narrowObservationSource(obs); src != "" {
				detail = fmt.Sprintf("current-user listeners only (%s)", src)
			}
		}
		statusLine("listeners", label+" · "+detail)
		if obs.Hint != "" {
			statusLine("next", obs.Hint)
		}
	}
}

func narrowObservationSource(obs *rpc.ObservationStatus) string {
	if obs == nil {
		return ""
	}
	if len(obs.Sources) > 0 {
		return strings.Join(obs.Sources, "+")
	}
	return strings.TrimSpace(obs.Source)
}

// The four worktree verdicts. They are states, not scores: a reader only has
// to tell "nothing to do" from "running as declared" from "running, but not as
// declared" from "broken".
const (
	statusHealthy = "healthy"
	statusDrifted = "drifted"
	statusBroken  = "broken"
	statusIdle    = "idle"
)

// statusHealth is the one verdict for the whole worktree, reduced from the
// facts the document already carries. Order is the rule: a failure explains
// everything else, an incomplete observation is not a clean bill of health, and
// "idle" is only claimed when nothing declares itself running.
func statusHealth(doc statusDocument) string {
	if doc.Diagnosis != nil && len(doc.Diagnosis.RootCauses) > 0 {
		return statusBroken
	}
	if len(currentFailures(doc)) > 0 {
		return statusBroken
	}
	active := len(doc.Runs) > 0
	for _, svc := range doc.Worktree.Services {
		if svc.Running || svc.Starting != nil {
			active = true
		}
	}
	// A limited listener table is not a clean bill of health — but an empty
	// checkout has nothing the table could have hidden, so it is still idle.
	if obs := doc.Observation; obs != nil &&
		(obs.Narrow() || obs.State != string(ports.ObservationObservable)) &&
		(len(doc.Worktree.Services) > 0 || len(doc.Ports) > 0) {
		return statusDrifted
	}
	if doc.Diagnosis != nil && (len(doc.Diagnosis.Drifts) > 0 || len(doc.Diagnosis.Loops) > 0) {
		return statusDrifted
	}
	for _, svc := range doc.Worktree.Services {
		if (svc.CodeChangedSinceStart != nil && *svc.CodeChangedSinceStart) ||
			(svc.ExecutableChangedSinceStart != nil && *svc.ExecutableChangedSinceStart) {
			return statusDrifted
		}
	}
	if !active {
		return statusIdle
	}
	return statusHealthy
}

// statusHealthBadge is the verdict as a reader sees it: a shape, a colour and
// the word. The shape is what carries the meaning without colour.
func statusHealthBadge(doc statusDocument) string {
	switch statusHealth(doc) {
	case statusBroken:
		return display.GlyphErr() + " " + display.Red(statusBroken)
	case statusDrifted:
		return display.GlyphWarn() + " " + display.Yellow(statusDrifted)
	case statusIdle:
		return display.GlyphIdle() + " " + display.Dim(statusIdle)
	default:
		return display.GlyphOK() + " " + display.Green(statusHealthy)
	}
}

// statusLabels are every label the reading table can carry. The column width
// is measured once from the widest, in terminal cells rather than runes, so
// every row's value starts at the same cell.
var statusLabels = []string{
	"services", "depends on", "listeners", "resources", "code", "failed",
	"diagnosis", "impacted", "error", "next", "drafts", "notes", "last look",
	"link", "help",
}

// notesSummaryText is the one line that turns an open-note count into a next
// step. The severity paints the count, so a critical note is visible before
// the reader compares numbers; the command is the exact read behind it.
func notesSummaryText(summary attn.NotesSummary) string {
	breakdown := notesSeverityBreakdown(summary)
	var phrase string
	switch {
	case summary.Active == 1 && summary.HighestSeverity != "":
		phrase = "1 " + summary.HighestSeverity + " note open"
	case summary.Active == 1:
		phrase = "1 note open"
	case breakdown != "":
		phrase = fmt.Sprintf("%d notes open (%s)", summary.Active, breakdown)
	default:
		phrase = fmt.Sprintf("%d notes open", summary.Active)
	}
	painted := display.Dim(phrase)
	switch summary.HighestSeverity {
	case "critical":
		painted = display.Red(phrase)
	case "high":
		painted = display.Yellow(phrase)
	}
	return painted + " · `oberth attn notes`"
}

// notesSeverityBreakdown names the non-zero severities in the order a reader
// should care about them. An empty result means every live note carried a
// severity this build does not name, and the count is all it can say.
func notesSeverityBreakdown(summary attn.NotesSummary) string {
	parts := make([]string, 0, 4)
	for _, item := range []struct {
		count int
		label string
	}{
		{summary.Critical, "critical"},
		{summary.High, "high"},
		{summary.Warning, "warning"},
		{summary.Info, "info"},
	} {
		if item.count > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", item.count, item.label))
		}
	}
	return strings.Join(parts, ", ")
}

func statusLabelWidth() int {
	w := 0
	for _, l := range statusLabels {
		if n := display.DisplayWidth(l); n > w {
			w = n
		}
	}
	return w
}

func statusLine(label, value string) {
	fmt.Printf("  %s  %s\n", display.PadDisplay(display.Dim(label), statusLabelWidth()), value)
}

// missingManifest reports whether nothing on disk declares this group's
// services. The runtime service's row keeps the path it last read, so a deleted or moved
// manifest leaves a config path that no longer exists; an empty service list
// then means nothing was read, not that nothing was declared.
func missingManifest(group state.Group) bool {
	if group.ConfigPath == nil || *group.ConfigPath == "" {
		return true
	}
	_, err := os.Stat(*group.ConfigPath)
	return err != nil
}

// serviceStateColumn is the width the state column is padded to. The longest
// single-word state ("not running") sets it; a longer in-flight description
// extends past it rather than being cut, because its budget and waiting list
// are the facts a reader is watching.
const serviceStateColumn = 11

// printStatusServices answers "what is supposed to run, and is it".
//
// Each service is one aligned row: a state glyph, the name, the state word, and
// then the facts that qualify it. The glyph column is what lets a person sweep
// the list; the state word carries the same meaning for a reader without
// colour. The facts after the state keep the ` · ` separation they always had,
// so a row still reads as one sentence.
func printStatusServices(doc statusDocument) {
	if len(doc.Worktree.Services) == 0 {
		if doc.manifestMissing {
			// The group is known from its runs and listeners, but nothing
			// declares its services: "none declared" would state a fact this
			// checkout never made.
			statusLine("services", display.Dim("no manifest — `oberth init` writes one from what is listening right now"))
			return
		}
		statusLine("services", display.Dim("none declared — `oberth init` writes the starter, `oberth init draft` asks an agent"))
		return
	}
	nameWidth := 0
	for _, s := range doc.Worktree.Services {
		if width := display.DisplayWidth(s.Name); width > nameWidth {
			nameWidth = width
		}
	}
	for i, s := range doc.Worktree.Services {
		row, next := serviceRowText(doc, s, nameWidth)
		label := "services"
		if i > 0 {
			label = ""
		}
		statusLine(label, row)
		if next != "" {
			statusLine("next", next)
		}
	}
}

// serviceRowText is one service's aligned row and the next step its own facts
// imply. It is the single definition of a service row: the full status view and
// the live watch dashboard both read it, so the two cannot drift.
func serviceRowText(doc statusDocument, s state.Service, nameWidth int) (row, next string) {
	parts := make([]string, 0, 8)
	if s.PortActual != nil {
		parts = append(parts, "listening on "+fmt.Sprint(*s.PortActual))
	} else if s.Port != nil {
		parts = append(parts, "declared "+fmt.Sprint(*s.Port))
	} else if s.PortAuto {
		parts = append(parts, "auto port unassigned")
	} else if s.Running {
		parts = append(parts, "no port")
	}
	if s.PID != nil {
		parts = append(parts, "pid "+fmt.Sprint(*s.PID))
	}
	if s.Stats != nil {
		parts = append(parts,
			fmt.Sprintf("cpu %.1f%%", s.Stats.CPUPercent),
			"mem "+ports.FormatBytes(s.Stats.MemoryRSS))
	}
	// The port holder is the fact a reader needs before restarting: a
	// service shown as stopped or ended whose port still answers is exactly
	// how a duplicate process gets started. last_exit keeps its narrower
	// scope, so it answers only when the row itself has no holder.
	holder := s.PortHolder
	if holder == nil && s.LastExit != nil {
		holder = s.LastExit.PortHolder
	}
	if holder != nil {
		parts = append(parts, display.Yellow(fmt.Sprintf("port %d held by %s",
			holder.Port, portHolderNote(holder, doc.Worktree.Name))))
	} else if doc.Observation != nil && doc.Observation.Narrow() &&
		doc.Observation.State == string(ports.ObservationObservable) &&
		!s.Running && s.Port != nil {
		// The table this read used cannot see every socket owner, so "no
		// holder" on this row is not "the port is free". The cue says so on
		// the row it applies to, instead of only above the list.
		parts = append(parts, display.Yellow("port check limited ("+observationSourceLabel(doc.Observation)+")"))
	}
	codeChanged := s.CodeChangedSinceStart != nil && *s.CodeChangedSinceStart
	if codeChanged {
		detail := "code changed since start"
		if s.CodeChangedFiles != nil {
			detail += fmt.Sprintf(" (%d %s)", *s.CodeChangedFiles, pluralWord(*s.CodeChangedFiles, "file"))
		}
		parts = append(parts, display.Yellow(detail))
	}
	executableChanged := s.ExecutableChangedSinceStart != nil && *s.ExecutableChangedSinceStart
	if executableChanged {
		parts = append(parts, display.Yellow("executable newer than this run"))
	}

	row = serviceGlyph(s, holder) + " " +
		display.PadDisplay(s.Name, nameWidth) + "  " +
		display.PadDisplay(serviceStateText(s), serviceStateColumn)
	if len(parts) > 0 {
		row += "  " + strings.Join(parts, " · ")
	}
	row = strings.TrimRight(row, " ")
	switch {
	case codeChanged && s.CodeHint != nil:
		next = display.Dim(*s.CodeHint)
	case executableChanged:
		next = display.Dim("oberth restart --only " + s.Name)
	}
	return row, next
}

// serviceGlyph is the row's verdict: running, on its way up, needing attention,
// failed, or simply not running. It mirrors serviceStateText's classification
// so the shape and the word never disagree; a held port and a stale build are
// the two cases where a not-running or running row still needs the warning
// shape.
func serviceGlyph(s state.Service, holder *state.PortHolder) string {
	if s.Running {
		stale := (s.CodeChangedSinceStart != nil && *s.CodeChangedSinceStart) ||
			(s.ExecutableChangedSinceStart != nil && *s.ExecutableChangedSinceStart)
		if stale || holder != nil {
			return display.GlyphWarn()
		}
		return display.GlyphOK()
	}
	if s.Starting != nil {
		return display.GlyphWarn()
	}
	// A failure explains the row on its own: the holder badge under it is a
	// consequence, not a second verdict.
	if s.LastExit != nil && isFailureReason(s.LastExit.Reason) {
		return display.GlyphErr()
	}
	if holder != nil {
		return display.GlyphWarn()
	}
	return display.GlyphIdle()
}

// serviceStateText is the state word for one service, colored so a column of
// them can be swept: running is green, failure red, routine stops dim. The
// word carries the meaning on its own — color is the second channel, not the
// only one, so NO_COLOR loses nothing.
func serviceStateText(s state.Service) string {
	if s.Running {
		return display.Green("running")
	}
	if s.Starting != nil {
		// A start is in flight. This is a transient fact from the start call,
		// not a run: name the phase instead of claiming the service is idle.
		return display.Dim(startingStateText(*s.Starting))
	}
	if s.LastExit == nil {
		return display.Dim("not running")
	}
	switch s.LastExit.Reason {
	case "stopped":
		return display.Dim("stopped")
	case "exited":
		return display.Dim("exited")
	case state.ExitEndedUnobserved:
		// The end is known; the status is not. It is neither a clean exit nor
		// a crash, so it must not borrow either word or color.
		return display.Dim("ended · exit not observed")
	case "port_occupied":
		return display.Red(fmt.Sprintf("failed · port occupied · exit %d", s.LastExit.Code))
	case "start_failed":
		return display.Red(fmt.Sprintf("failed · start failed · exit %d", s.LastExit.Code))
	case "crashed":
		return display.Red(fmt.Sprintf("failed · crashed · exit %d", s.LastExit.Code))
	default:
		return display.Red(fmt.Sprintf("failed · %s · exit %d", s.LastExit.Reason, s.LastExit.Code))
	}
}

// startingStateText is the words for an in-flight start attempt:
// `starting · prepare · for 2m10s · budget 3m0s · waiting on db, cache`.
//
// The extra parts answer the question a reader actually has — "is this stuck?"
// — which needs how long the attempt has been going and the budget it is being
// measured against. elapsed_ms is read-time arithmetic, so it is rounded to
// whole seconds here rather than printed to the millisecond; ready_timeout is
// the runtime service's published value and is not reformatted.
func startingStateText(starting state.ServiceStarting) string {
	parts := []string{"starting"}
	if starting.Phase != "" {
		parts = append(parts, starting.Phase)
	}
	if starting.ElapsedMS > 0 {
		elapsed := (time.Duration(starting.ElapsedMS) * time.Millisecond).Round(time.Second)
		if elapsed < time.Second {
			// Rounding must not turn a fresh attempt into "for 0s".
			parts = append(parts, "for <1s")
		} else {
			parts = append(parts, "for "+elapsed.String())
		}
	}
	if starting.ReadyTimeout != "" {
		parts = append(parts, "budget "+starting.ReadyTimeout)
	}
	if len(starting.WaitingOn) > 0 {
		parts = append(parts, "waiting on "+strings.Join(starting.WaitingOn, ", "))
	}
	return strings.Join(parts, " · ")
}

// printStatusMachine is the same declaration-versus-reality pair as the ports
// line, for the services the project needs but does not own (decision 0010):
// the manifest says it depends on them, and this says whether they are there.
func printStatusMachine(doc statusDocument) {
	line, ok := machineLine(doc)
	if !ok {
		return
	}
	statusLine("depends on", line)
}

// machineLine is the dependency half of declaration-versus-reality, shared by
// the static status view and the live watch dashboard.
func machineLine(doc statusDocument) (string, bool) {
	if len(doc.Worktree.Machine) == 0 {
		return "", false
	}
	parts := make([]string, 0, len(doc.Worktree.Machine))
	for _, m := range doc.Worktree.Machine {
		who := fmt.Sprintf("%s %d", m.Name, m.Port)
		switch {
		case m.Listening:
			parts = append(parts, who+" listening")
		case !m.ListeningKnown:
			// The table that answered cannot see every owner; saying "not
			// listening" here would turn "cannot look" into a negative fact.
			parts = append(parts, who+" listening unknown")
		default:
			parts = append(parts, who+" not listening")
		}
	}
	return strings.Join(parts, " · "), true
}

// printStatusResources is the worktree-level sum. "Not measured" stays a
// different word from a measured zero: a running service with no sample is
// counted, but it is not silently added as 0%. The count is declared services
// only, and the word says so: the listeners of runs outside the manifest are
// the listener line's business, not this count's.
func printStatusResources(doc statusDocument) {
	adHoc, _ := listenerAttribution(doc)
	running := doc.Worktree.RunningServices
	if running == 0 && doc.Worktree.Resources == nil && len(adHoc) == 0 {
		return
	}
	parts := []string{fmt.Sprintf("%d declared running", running)}
	if res := doc.Worktree.Resources; res != nil {
		parts = append(parts,
			fmt.Sprintf("cpu %.1f%%", res.CPUPercent),
			"mem "+ports.FormatBytes(res.MemoryRSS))
		if res.Services != running {
			parts = append(parts, fmt.Sprintf("%d sampled", res.Services))
		}
	}
	statusLine("resources", strings.Join(parts, " · "))
}

// printStatusListeners gives every listener a home on the reading screen: the
// run that owns it, or unowned with the process behind it. A bare port number
// made the reader go to lsof to learn whether option-berth owned the process.
func printStatusListeners(doc statusDocument) {
	adHoc, unowned := listenerAttribution(doc)
	if len(adHoc) == 0 && len(unowned) == 0 {
		return
	}
	parts := make([]string, 0, len(adHoc)+len(unowned))
	for _, run := range adHoc {
		name := run.Name
		if name == "" {
			name = run.RunID
		}
		if name == "" {
			name = "unknown"
		}
		// A run holding no listener has no port to put in front of its name;
		// writing the empty list would leave a line that starts with a space.
		// It carries the pid for the same reason the unowned line does: `kill`
		// takes a port or a pid, so a name alone would be a fact the reader
		// cannot act on.
		if len(run.Ports) == 0 {
			detail := name + " (run, no port"
			if run.PID > 0 {
				detail += ", pid " + strconv.Itoa(run.PID)
			}
			parts = append(parts, detail+")")
			continue
		}
		parts = append(parts, portsText(run.Ports)+" (run "+name+")")
	}
	for _, listener := range unowned {
		detail := "unowned"
		if listener.Command != "" {
			detail += ": " + listener.Command
		}
		if listener.PID > 0 {
			if listener.Command != "" {
				detail += ", pid "
			} else {
				detail += ": pid "
			}
			detail += strconv.Itoa(listener.PID)
		}
		parts = append(parts, strconv.Itoa(listener.Port)+" ("+detail+")")
	}
	statusLine("listeners", strings.Join(parts, " · "))
}

// printStatusCode is the repository half: how much moved, not which lines.
func printStatusCode(doc statusDocument) {
	if doc.Git == nil {
		statusLine("code", display.Dim("not a git checkout"))
		return
	}
	snap := doc.Git.Snapshot
	parts := make([]string, 0, 6)
	for _, c := range []struct {
		count int
		label string
	}{
		{snap.Staged, "staged"}, {snap.Unstaged, "unstaged"},
		{snap.Untracked, "untracked"}, {snap.Conflicts, "conflicted"},
	} {
		if c.count > 0 {
			parts = append(parts, fmt.Sprintf("%s %d", c.label, c.count))
		}
	}
	if snap.Ahead > 0 {
		parts = append(parts, fmt.Sprintf("ahead %d", snap.Ahead))
	}
	if snap.Behind > 0 {
		parts = append(parts, fmt.Sprintf("behind %d", snap.Behind))
	}
	if snap.Detached {
		parts = append(parts, "detached HEAD")
	}
	if len(parts) == 0 {
		parts = append(parts, "clean")
	}
	if snap.Last != nil {
		parts = append(parts, display.Dim(snap.Last.Hash+" "+snap.Last.Subject))
	}
	statusLine("code", strings.Join(parts, " · "))
}

// printStatusFailure is C3's "上次为何失败". It shows one row per service: the
// newest exit, and only while that exit is still the service's published
// last_exit. A service that is running again, or whose newest exit is a
// routine stop, is not currently failed; its retained history stays in exits[].
func printStatusFailure(doc statusDocument) {
	for _, run := range currentFailures(doc) {
		code := "—"
		if run.ExitCode != nil {
			code = fmt.Sprint(*run.ExitCode)
		}
		line := lastNonEmpty(run.LastLines)
		if run.Reason == "port_occupied" && run.PortHolder != nil {
			// The holder answers the question the last log line only raises.
			line = fmt.Sprintf("port %d held by %s", run.PortHolder.Port,
				portHolderNote(run.PortHolder, doc.Worktree.Name))
		}
		if line == "" {
			statusLine("failed", fmt.Sprintf("%s exit %s · no log lines kept", run.Name, code))
		} else {
			statusLine("failed", fmt.Sprintf("%s exit %s · %s", run.Name, code, display.Dim(line)))
		}
		if run.Hint != "" {
			statusLine("next", display.Dim(run.Hint))
		}
	}
}

// currentFailures is the failed section's set: the newest exit of each
// service, kept only while that exit is still the service's published
// last_exit. Deduplicating before the failure test also drops a service whose
// newest exit is a routine stop, even if an older crash is still retained.
// A service the manifest does not declare has no last_exit to compare; its
// newest retained exit is the best fact available.
func currentFailures(doc statusDocument) []rpc.RunRecord {
	services := make(map[string]*state.Service, len(doc.Worktree.Services))
	for i := range doc.Worktree.Services {
		services[doc.Worktree.Services[i].Name] = &doc.Worktree.Services[i]
	}
	exits := append([]rpc.RunRecord(nil), doc.Exits...)
	sort.SliceStable(exits, func(i, j int) bool {
		return exitTime(exits[i]).After(exitTime(exits[j]))
	})
	seen := make(map[string]bool, len(exits))
	out := make([]rpc.RunRecord, 0, len(exits))
	for _, run := range exits {
		if seen[run.Name] {
			continue
		}
		seen[run.Name] = true
		if !isFailureReason(run.Reason) {
			continue
		}
		if svc, declared := services[run.Name]; declared {
			if svc.LastExit == nil || svc.LastExit.RunID != run.ID {
				continue
			}
		}
		out = append(out, run)
	}
	return out
}

// isFailureReason keeps routine and unobserved endings out of the failure
// section. A stopped process can have a non-zero signal code (for example 137
// after --force), but that code records how it stopped, not a service failure;
// an unobserved ending says nothing about whether it failed.
func isFailureReason(reason string) bool {
	switch reason {
	case "stopped", "exited", state.ExitEndedUnobserved:
		return false
	default:
		return true
	}
}

func lastNonEmpty(lines []string) string {
	for i := len(lines) - 1; i >= 0; i-- {
		if trimmed := strings.TrimSpace(lines[i]); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

// printStatusDiagnosis names the one failure that explains the rest, so a
// reader of a dependency cascade does not go looking for three independent
// bugs. It prints only when a root cause exists: non-fatal drifts already have
// their own service row and next step.
func printStatusDiagnosis(doc statusDocument) {
	if doc.Diagnosis == nil {
		return
	}
	for _, root := range doc.Diagnosis.RootCauses {
		value := fmt.Sprintf("%s · %s · %s", root.Service, root.Kind, root.Summary)
		statusLine("diagnosis", display.Red(value))
		if len(root.Impacted) > 0 {
			statusLine("impacted", strings.Join(root.Impacted, ", "))
		}
		if root.FirstError != "" {
			statusLine("error", root.FirstError)
		}
		if root.Command != "" {
			statusLine("next", display.Dim(root.Command))
		}
	}
}

func printStatusDraft(doc statusDocument) {
	if len(doc.Drafts) == 0 {
		return
	}
	for _, p := range doc.Drafts {
		who := p.Agent
		if who == "" {
			who = "an unknown agent"
		}
		when := p.At
		if when != "" && len(when) >= 16 {
			when = when[5:] // "09-23 16:58": the year is not what a glance needs
		}
		statusLine("drafts", fmt.Sprintf("%s %s · waiting — `oberth init adopt`", who, when))
	}
}

// printStatusChange is the second run's half. 「没有基线」和「一条都没动」不能
// 长得一样（GUI 那条教训），所以第一次跑也要说话。
// printStatusChange is the second run's half. "No baseline" and "nothing
// moved" must not look the same (the GUI lesson), so the first run speaks too.
func printStatusChange(doc statusDocument) {
	if doc.Changed == nil {
		statusLine("last look", display.Dim("first look recorded — the next run compares against it"))
		return
	}
	at, err := time.Parse(time.RFC3339, doc.Changed.At)
	if err != nil {
		at = time.Now()
	}
	statusLine("last look", seenSummary(*doc.Changed, at))
}
