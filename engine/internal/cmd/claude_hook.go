package cmd

import (
	"context"
	"crypto/pbkdf2"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/sheathedsharp/option-berth/engine/internal/attn"
	attnengine "github.com/sheathedsharp/option-berth/engine/internal/attn/engine"
	"github.com/sheathedsharp/option-berth/engine/internal/attn/model"
	"github.com/sheathedsharp/option-berth/engine/internal/attn/runner"
	"github.com/sheathedsharp/option-berth/engine/internal/claudehook"
	"github.com/sheathedsharp/option-berth/engine/internal/groups"
	"github.com/sheathedsharp/option-berth/engine/internal/paths"
	"github.com/sheathedsharp/option-berth/engine/internal/runtimesvc/rpc"
	"github.com/sheathedsharp/option-berth/engine/internal/state"
	"github.com/spf13/cobra"
)

// nativeHookSpec names the small set of differences between the hosts whose
// native hook envelope is wire compatible. Lease handling, consent, worktree
// resolution and injected context have exactly one implementation below.
type nativeHookSpec struct {
	// Verb is the command a project's hook file invokes; Observer is the hidden
	// worker it spawns.
	Verb, Observer string
	// Provider selects the lease directory and the configuration domain.
	Provider string
	// Label names the host in help text.
	Label string
	// EditEnv is the variable that puts the hook in pure-edit mode.
	EditEnv string
	// Events is the host's own lifecycle vocabulary. FailClosed marks the task
	// boundary: the one event whose failure must block the turn.
	Events []nativeHookEvent
}

type nativeHookEvent struct {
	Name       string
	FailClosed bool
}

// claudeNativeHook is Claude Code's lifecycle. Claude reports an interrupted
// turn as StopFailure.
var claudeNativeHook = nativeHookSpec{
	Verb: "claude-hook", Observer: "claude-observe", Provider: "claude", Label: "Claude",
	EditEnv: "OBERTH_CLAUDE_TASK_MODE",
	Events: []nativeHookEvent{
		{Name: "UserPromptSubmit", FailClosed: true},
		{Name: "Stop"},
		{Name: "StopFailure"},
		{Name: "SessionEnd"},
		{Name: "PostToolUse"},
	},
}

func addClaudeHooks(parent *cobra.Command) { addNativeHooks(parent, claudeNativeHook) }

func addNativeHooks(parent *cobra.Command, spec nativeHookSpec) {
	var project string
	var services, ids, authorized []string
	var lease time.Duration
	var allowLinkedWorktrees bool
	hook := &cobra.Command{Use: spec.Verb, Short: "Handle explicitly enabled project " + spec.Label + " lifecycle hooks; never installs hooks", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		// No hook event can cause Runtime autostart, updates or diagnostics on JSON stdout.
		in, err := claudehook.Decode(cmd.InOrStdin())
		if err != nil {
			return err
		}
		root, err := resolveWorktree(project)
		if project == "" || err != nil {
			return errors.New(spec.Verb + " requires an explicit project worktree")
		}
		actual, err := resolveWorktree(in.Cwd)
		if err != nil {
			if in.Event == "UserPromptSubmit" {
				return errors.New("hook_worktree_mismatch")
			}
			return json.NewEncoder(cmd.OutOrStdout()).Encode(claudehook.Response{Message: "Oberth Runtime: not_attached (worktree_mismatch)."})
		}
		if actual != root {
			if !allowLinkedWorktrees || !sameGitRepository(root, actual) {
				if in.Event == "UserPromptSubmit" {
					return errors.New("hook_worktree_mismatch")
				}
				return json.NewEncoder(cmd.OutOrStdout()).Encode(claudehook.Response{Message: "Oberth Runtime: not_attached (worktree_mismatch)."})
			}
			root = actual
		}
		in.Cwd = actual
		// A project that declares its services has already said what a task in
		// this worktree may look at; asking the person to repeat every name on
		// the command line is how a hook ends up permanently `scope_required`.
		// An explicit --service/--run always wins, and a worktree with no
		// manifest keeps the old refusal.
		editOnly := os.Getenv(spec.EditEnv) == "edit"
		taskServices := services
		if len(taskServices) == 0 && len(ids) == 0 && !editOnly {
			taskServices = autoScopeServices(root)
		}
		// PostToolUse, SessionEnd, StopFailure and Interrupt never need consent,
		// identity, or the PBKDF2 configuration cursor; keep those paths lightweight.
		var a claudehook.Adapter
		if in.Event == "PostToolUse" || in.Event == "SessionEnd" || in.Event == "StopFailure" || in.Event == "Interrupt" {
			a = claudehook.Adapter{
				Provider: spec.Provider,
				Home:     paths.Dir(),
				Root:     root,
				EditOnly: editOnly,
				MidTurn:  claudeMidTurn(root, taskServices),
			}
		} else {
			a = nativeHookAdapter(root, spec)
			a.Task = model.TaskContext{Task: claudehook.Summary, Services: taskServices, RunIDs: ids, AuthorizedOptions: authorized}
			a.Duration = lease
			a.EditOnly = editOnly
			a.MidTurn = claudeMidTurn(root, taskServices)
		}
		ctx, cancel := context.WithTimeout(cmd.Context(), claudehook.HookCommandTimeout)
		defer cancel()
		out, err := a.Handle(ctx, in)
		if err != nil {
			return err
		}
		return json.NewEncoder(cmd.OutOrStdout()).Encode(out)
	}}
	hook.Flags().StringVar(&project, "project", "", "Explicit selected worktree; must match native hook cwd")
	hook.Flags().StringSliceVar(&services, "service", nil, "Declared services explicitly allowed for this project's tasks")
	hook.Flags().StringSliceVar(&ids, "run", nil, "Exact registered ad-hoc run IDs; no adoption by name")
	hook.Flags().StringSliceVar(&authorized, "authorize", nil, "Explicit fixed read-only Attention option IDs")
	hook.Flags().DurationVar(&lease, "lease", claudehook.MaxLease, "Non-renewable observer lease, at most 10m")
	hook.Flags().BoolVar(&allowLinkedWorktrees, "allow-linked-worktrees", false,
		"Allow sibling linked Git worktrees of the same repository when --project names the primary checkout")
	var printConfig bool
	hook.Flags().BoolVar(&printConfig, "print-config", false, "Print project hook configuration for review, without changing files")
	run := hook.RunE
	hook.RunE = func(cmd *cobra.Command, args []string) error {
		if lease <= 0 || lease > claudehook.MaxLease {
			return usageError{errors.New("lease must be positive and no longer than 10m")}
		}
		if !printConfig {
			return run(cmd, args)
		}
		root, err := resolveWorktree(project)
		if project == "" || err != nil {
			return errors.New("print-config requires --project <worktree>; hook configuration is per project and is not inferred from this directory")
		}
		binary, err := os.Executable()
		if err != nil {
			return err
		}
		argv := []string{binary, "agent", spec.Verb, "--project", root, "--lease", lease.String()}
		if allowLinkedWorktrees {
			argv = append(argv, "--allow-linked-worktrees")
		}
		if len(services) > 0 {
			argv = append(argv, "--service", strings.Join(services, ","))
		}
		if len(ids) > 0 {
			argv = append(argv, "--run", strings.Join(ids, ","))
		}
		if len(authorized) > 0 {
			argv = append(argv, "--authorize", strings.Join(authorized, ","))
		}
		for i, arg := range argv {
			argv[i] = "'" + strings.ReplaceAll(arg, "'", "'\"'\"'") + "'"
		}
		return writeHookConfig(cmd.OutOrStdout(), spec, strings.Join(argv, " "))
	}
	parent.AddCommand(hook)
	var root, key, generation string
	worker := &cobra.Command{Use: spec.Observer, Hidden: true, Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		return nativeHookAdapter(root, spec).Run(ctx, key, generation)
	}}
	worker.Flags().StringVar(&root, "project", "", "Lease worktree")
	worker.Flags().StringVar(&key, "key", "", "Opaque local delivery key")
	worker.Flags().StringVar(&generation, "generation", "", "One task generation")
	parent.AddCommand(worker)
}

// writeHookConfig renders the one project hook file a host expects. An event
// never carries onFailure unless the host and the event need to fail closed;
// PostToolUse in particular must leave a tool call exactly as it was.
func writeHookConfig(w io.Writer, spec nativeHookSpec, command string) error {
	type entry struct {
		Type      string `json:"type"`
		Command   string `json:"command"`
		Timeout   int    `json:"timeout"`
		OnFailure string `json:"onFailure,omitempty"`
	}
	type group struct {
		Hooks []entry `json:"hooks"`
	}
	hooks := map[string][]group{}
	for _, event := range spec.Events {
		failure := ""
		if event.FailClosed {
			failure = "block"
		}
		timeout := int(claudehook.HookEventTimeout(spec.Provider, event.Name) / time.Second)
		hooks[event.Name] = []group{{Hooks: []entry{{Type: "command", Command: command, Timeout: timeout, OnFailure: failure}}}}
	}
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(map[string]any{"hooks": hooks})
}

// autoScopeServices names the services a worktree's own manifest declares. An
// unreadable or invalid manifest names none: scope the person did not write is
// not scope this build invents.
func autoScopeServices(root string) []string {
	for _, name := range []string{groups.ConfigName, groups.LegacyConfigName} {
		path := filepath.Join(root, name)
		if info, err := os.Stat(path); err != nil || !info.Mode().IsRegular() {
			continue
		}
		cfg, err := groups.Load(path)
		if err != nil || cfg == nil {
			return nil
		}
		names := make([]string, 0, len(cfg.Services))
		for _, service := range cfg.Services {
			if strings.TrimSpace(service.Name) != "" {
				names = append(names, service.Name)
			}
		}
		return names
	}
	return nil
}

// claudeMidTurn is the PostToolUse fast path: read this worktree's native
// attention notes and return at most one bounded finding the current agent turn
// has not seen. It runs no subprocess, reads one owner-only file and contacts
// no provider.
func claudeMidTurn(root string, services []string) func(context.Context) (claudehook.MidTurnBrief, bool) {
	store := attnengine.NoteStore{Home: paths.Dir()}
	return func(ctx context.Context) (claudehook.MidTurnBrief, bool) {
		if err := ctx.Err(); err != nil {
			return claudehook.MidTurnBrief{}, false
		}
		brief, ok := store.TakeMidTurnBriefFor(root, services)
		if !ok {
			return claudehook.MidTurnBrief{}, false
		}
		return claudehook.MidTurnBrief{Revision: brief.Revision, Text: brief.Text}, true
	}
}

func claudeAdapter(root string) claudehook.Adapter { return nativeHookAdapter(root, claudeNativeHook) }

func nativeHookAdapter(root string, spec nativeHookSpec) claudehook.Adapter {
	resolved := attnResolvedConsent()
	client, clientErr := resolved.Client()
	runtimeManaged := !noRuntimeServiceFlag && runtimeWorktreeRegistered(root)
	// Keep only a slow, worktree/domain-separated configuration identity, never
	// a fast credential hash. The fixed scope salt is public; this cursor is not
	// a password verifier. Cost is bounded once per hook/observer startup.
	var hash []byte
	var identityErr error
	if clientErr == nil && !runtimeManaged {
		hash, identityErr = pbkdf2.Key(sha256.New, client.Endpoint+"\x00"+client.Model+"\x00"+client.APIKey, []byte("oberth/"+spec.Provider+"-config/v1\x00"+root), 600000, 32)
	}
	identity := hex.EncodeToString(hash)
	if runtimeManaged {
		sum := sha256.Sum256([]byte("oberth/" + spec.Provider + "-notes-backed\x00" + root))
		identity = hex.EncodeToString(sum[:])
	}
	a := claudehook.Adapter{Provider: spec.Provider, Home: paths.Dir(), Root: root, Identity: identity}
	a.Delivered = func(f claudehook.Feedback) {
		runner.AppendDeliveryTelemetry(runner.TelemetryHome(), root, f.EventID, f.Revision)
	}
	a.Consent = func() error {
		if identityErr != nil {
			return errors.New("configuration_identity_unavailable")
		}
		consent := attnResolvedConsent()
		_, err := consent.Client()
		if err != nil {
			return errors.New(consent.ReasonOr(err))
		}
		return nil
	}
	a.Prepare = func(ctx context.Context, task model.TaskContext) (string, error) {
		doc, err := claudeRuntimeStatus(ctx, root)
		if err != nil {
			return "", err
		}
		return claudeRuntimeContext(doc, root, task)
	}
	read := func(ctx context.Context, _, project string) (runner.Status, error) {
		if groups.Canonical(project) != root {
			return runner.Status{}, model.ErrStale
		}
		if err := runner.CheckConfiguration(attnResolvedConsent, client)(); err != nil {
			return runner.Status{}, err
		}
		doc, err := claudeRuntimeStatus(ctx, root)
		if err != nil {
			return runner.Status{}, err
		}
		s := runner.Status{AttnPath: doc.AttnPath, AttnRevision: doc.AttnRevision}
		s.Scope.Root = root
		return s, nil
	}
	a.Observe = func(ctx context.Context, task model.TaskContext, emit func(runner.Output) error) error {
		if clientErr != nil {
			return clientErr
		}
		trigger, closeChanges := attentionChanges(ctx, root)
		defer closeChanges()
		trigger.Check = runner.CheckConfiguration(attnResolvedConsent, client)
		id := runner.NewSessionID(root)
		home := runner.TelemetryHome()
		runner.AppendLifecycleTelemetry(home, root, "subscribed", id, nil)
		stats, err := runner.SubscribeWithStats(ctx, "", root, 2*time.Second, client, task, read, id, func(out runner.Output, latency time.Duration) {
			runner.AppendSubscriptionTelemetry(home, root, task, out, latency, 2*time.Second)
		}, func(value any) error {
			if out, ok := value.(runner.Output); ok {
				return emit(out)
			}
			return nil
		}, trigger)
		runner.AppendLifecycleTelemetry(home, root, "stopped", id, &stats)
		return err
	}
	a.Fresh = func(ctx context.Context, task model.TaskContext, f claudehook.Feedback) bool {
		s, err := read(ctx, "", root)
		if err != nil {
			return false
		}
		artifact, err := runner.ArtifactFor(s)
		if err != nil || artifact.EventID != f.EventID || artifact.StateRevision != f.Revision {
			return false
		}
		_, ok := attn.Select(artifact, task.Services, task.RunIDs)
		return ok
	}
	a.Spawn = func(key, generation string) error {
		binary, err := os.Executable()
		if err != nil {
			return err
		}
		child := exec.Command(binary, "agent", spec.Observer, "--project", root, "--key", key, "--generation", generation)
		child.Dir = root
		null, err := os.OpenFile(os.DevNull, os.O_RDWR, 0)
		if err != nil {
			return err
		}
		defer null.Close()
		child.Stdin = null
		child.Stdout = null
		child.Stderr = null
		if err = detachClaudeObserver(child); err != nil {
			return err
		}
		if err = child.Start(); err != nil {
			return err
		}
		go func() { _ = child.Wait() }()
		return nil
	}
	a.NotesBacked = func() bool { return runtimeManaged }
	a.StopFromNotes = func(_ context.Context, task model.TaskContext) (*claudehook.Feedback, bool) {
		brief, ok := attnengine.NoteStore{Home: paths.Dir()}.TakeStopFeedbackFor(root, task.Services)
		if !ok {
			return nil, false
		}
		return &claudehook.Feedback{
			EventID: brief.EventID, Revision: brief.Revision, Until: brief.Until, Body: brief.Body,
		}, true
	}
	a.AlreadyDelivered = func(_ context.Context, f claudehook.Feedback) bool {
		var payload struct {
			Events []struct {
				Service string `json:"service"`
			} `json:"events"`
		}
		if json.Unmarshal([]byte(f.Body), &payload) != nil {
			return false
		}
		services := make([]string, 0, len(payload.Events))
		for _, event := range payload.Events {
			if event.Service != "" {
				services = append(services, event.Service)
			}
		}
		if len(services) == 0 {
			return false
		}
		return attnengine.NoteStore{Home: paths.Dir()}.CoversDelivered(root, services)
	}
	return a
}

func runtimeWorktreeRegistered(root string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_, err := claudeRuntimeStatus(ctx, root)
	return err == nil
}

// Read only an already-running Runtime. No local scanner, code hashing, git
// diff, log read, configuration creation or service autostart is hidden in hooks.
func claudeRuntimeStatus(ctx context.Context, root string) (statusDocument, error) {
	if noRuntimeServiceFlag {
		return statusDocument{}, errors.New("runtime_service_required")
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	c, err := dialRuntimeService(ctx)
	if err != nil {
		return statusDocument{}, errors.New("runtime_service_required")
	}
	defer c.Close()
	var snap state.Snapshot
	if err = c.Call(ctx, "state.snapshot", rpc.StateSnapshotParams{}, &snap); err != nil {
		return statusDocument{}, err
	}
	doc := statusDocument{}
	doc.Scope.Root = root
	doc.Observation = publicObservation(snap.Observation)
	if doc.Observation == nil {
		doc.Observation = publicObservation(c.Hello().Observation)
	}
	found := false
	for _, g := range snap.Groups {
		if g.RootDir != nil && groups.Canonical(*g.RootDir) == root {
			doc.Worktree = g
			doc.Scope.Name = g.Name
			found = true
			break
		}
	}
	if !found {
		return doc, errors.New("project_not_registered_in_runtime")
	}
	rows, err := worktreeRuns(ctx, c, doc.Scope.Name)
	if err != nil {
		return doc, err
	}
	// The same owning store supplies all durable exits, not the UI's latest five.
	exits, err := statusExitsAll(ctx, doc.Scope.Name)
	if err != nil {
		return doc, err
	}
	doc.attentionExits = exits
	doc.Exits = statusExitDisplay(exits)
	for _, r := range rows {
		if r.Status != "exited" {
			doc.Runs = append(doc.Runs, r)
		} else {
			doc.attentionExits = mergeExitRecords(doc.attentionExits, []rpc.RunRecord{r})
		}
	}
	for _, p := range snap.Ports {
		if p.Group != nil && *p.Group == doc.Scope.Name {
			doc.Ports = append(doc.Ports, p)
		}
	}
	publishAttention(&doc)
	return doc, nil
}
