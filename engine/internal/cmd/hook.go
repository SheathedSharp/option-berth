package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/sheathedsharp/option-berth/engine/internal/agenthooks"
	"github.com/sheathedsharp/option-berth/engine/internal/attn"
	attnengine "github.com/sheathedsharp/option-berth/engine/internal/attn/engine"
	"github.com/sheathedsharp/option-berth/engine/internal/groups"
	"github.com/sheathedsharp/option-berth/engine/internal/impact"
	"github.com/sheathedsharp/option-berth/engine/internal/paths"
	"github.com/sheathedsharp/option-berth/engine/internal/runtimesvc/rpc"
	"github.com/spf13/cobra"
)

var hookCmd = &cobra.Command{
	Use:    "hook",
	Hidden: true,
	Short:  "Internal agent hook runner",
}

func init() {
	rootCmd.AddCommand(hookCmd)
	hookCmd.AddCommand(
		newHookSessionStartCmd(),
		newHookPreToolCmd(),
		newHookPostToolCmd(),
		newHookStopCmd(),
	)
}

func newHookPostToolCmd() *cobra.Command {
	var host string
	var project string
	cmd := &cobra.Command{
		Use:   "post-tool",
		Short: "Post-tool attention hook",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runHookPostTool(cmd, host, project)
		},
	}
	cmd.Flags().StringVar(&host, "host", "", "Agent host (claude, codex, cursor, grok, pi, omp, agy)")
	cmd.Flags().StringVar(&project, "project", "", "Worktree root (defaults to hook cwd)")
	return cmd
}

func newHookStopCmd() *cobra.Command {
	var host string
	var project string
	cmd := &cobra.Command{
		Use:   "stop",
		Short: "Stop attention hook",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runHookStop(cmd, host, project)
		},
	}
	cmd.Flags().StringVar(&host, "host", "", "Agent host (claude, codex, cursor, grok, pi, omp, agy)")
	cmd.Flags().StringVar(&project, "project", "", "Worktree root (defaults to hook cwd)")
	return cmd
}

func hookEditMode() bool {
	for _, key := range []string{"OBERTH_HOOK_MODE", "OBERTH_CLAUDE_TASK_MODE", "OBERTH_CODEX_TASK_MODE"} {
		if strings.EqualFold(os.Getenv(key), "edit") {
			return true
		}
	}
	return false
}

func activeAttentionPolicy() attn.DeliveryPolicy {
	if loadedConfig == nil {
		return attn.DefaultDeliveryPolicy()
	}
	return attn.DeliveryPolicy{
		FocusFilter:            loadedConfig.Attention.ResolvedFocusFilter(),
		SuppressStaleUnfocused: loadedConfig.Attention.ResolvedSuppressStaleUnfocused(),
		MuteServices:           loadedConfig.Attention.MuteServices,
		AlwaysAlert:            loadedConfig.Attention.AlwaysAlert,
	}
}

func runHookPostTool(cmd *cobra.Command, hostFlag, project string) error {
	if hookEditMode() {
		return writeJSON(cmd.OutOrStdout(), map[string]any{})
	}
	raw, err := io.ReadAll(io.LimitReader(cmd.InOrStdin(), 1<<20))
	if err != nil {
		return err
	}
	ev, err := agenthooks.NormalizeHookEvent(raw, "")
	if err != nil {
		return err
	}
	host := resolveHookHost(hostFlag, ev)
	if project == "" {
		project = ev.Cwd
	}
	root, skip, err := hookWorktreeRoot(project)
	if err != nil {
		return err
	}
	if skip {
		// Lazy fallback for hosts that do not fire SessionStart or PreToolUse:
		// auto-bootstrap oberth.yaml once when runnable declarations exist.
		if resolved, ok := hookResolvedWorktree(project); ok {
			if msg, created := maybeAutoBootstrapManifest(cmd.Context(), resolved); created && msg != "" {
				out, fmtErr := agenthooks.FormatPostTool(host, msg)
				if fmtErr != nil {
					return fmtErr
				}
				_, err = cmd.OutOrStdout().Write(append(out, '\n'))
				return err
			}
		}
		return writeJSON(cmd.OutOrStdout(), map[string]any{})
	}
	ensureHookWorktreeObserved(cmd.Context(), root)
	taskHint := strings.TrimSpace(ev.TaskHint)
	if taskHint == "" {
		taskHint = strings.TrimSpace(os.Getenv("OBERTH_TASK_HINT"))
	}
	_ = attnengine.NoteStore{Home: paths.Dir()}.RecordFocusSignal(root, attnengine.FocusSignal{
		Services: touchedFocusServices(root, ev),
		Files:    ev.FilePaths,
		TaskHint: taskHint,
	}, time.Now())
	if agenthooks.IsOberthToolOrCommand(ev) {
		return writeJSON(cmd.OutOrStdout(), map[string]any{})
	}
	store := attnengine.NoteStore{Home: paths.Dir()}
	brief, ok := store.TakeMidTurnBriefWithPolicy(root, autoScopeServices(root), activeAttentionPolicy())
	if !ok || strings.TrimSpace(brief.Text) == "" {
		return writeJSON(cmd.OutOrStdout(), map[string]any{})
	}
	out, err := agenthooks.FormatPostTool(host, brief.Text)
	if err != nil {
		return err
	}
	recordImpact(impact.Event{
		Action:       impact.ActionHookPostTool,
		Channel:      impact.ChannelHook,
		WorktreeRoot: root,
	})
	_, err = cmd.OutOrStdout().Write(append(out, '\n'))
	return err
}

func runHookStop(cmd *cobra.Command, hostFlag, project string) error {
	if hookEditMode() {
		return writeJSON(cmd.OutOrStdout(), map[string]any{})
	}
	raw, err := io.ReadAll(io.LimitReader(cmd.InOrStdin(), 1<<20))
	if err != nil {
		return err
	}
	ev, err := agenthooks.NormalizeHookEvent(raw, "")
	if err != nil {
		return err
	}
	if ev.StopHookActive || ev.LoopCount > 0 {
		return writeJSON(cmd.OutOrStdout(), map[string]any{})
	}
	host := resolveHookHost(hostFlag, ev)
	if project == "" {
		project = ev.Cwd
	}
	root, skip, err := hookWorktreeRoot(project)
	if err != nil {
		return err
	}
	if skip {
		// Lazy fallback for hosts that do not fire SessionStart or PreToolUse:
		// auto-bootstrap oberth.yaml once when runnable declarations exist.
		if resolved, ok := hookResolvedWorktree(project); ok {
			if msg, created := maybeAutoBootstrapManifest(cmd.Context(), resolved); created && msg != "" {
				out, fmtErr := agenthooks.FormatPostTool(host, msg)
				if fmtErr != nil {
					return fmtErr
				}
				_, err = cmd.OutOrStdout().Write(append(out, '\n'))
				return err
			}
		}
		return writeJSON(cmd.OutOrStdout(), map[string]any{})
	}
	ensureHookWorktreeObserved(cmd.Context(), root)
	store := attnengine.NoteStore{Home: paths.Dir()}
	doc, err := store.Load(root)
	if err != nil {
		return writeJSON(cmd.OutOrStdout(), map[string]any{})
	}
	scopeServices := autoScopeServices(root)
	scopeSet := make(map[string]bool, len(scopeServices))
	for _, svc := range scopeServices {
		scopeSet[svc] = true
	}
	policy := activeAttentionPolicy()
	var urgent []attnengine.Note
	for _, note := range attnengine.ActiveNotes(doc) {
		if !attnengine.NoteNeedsDelivery(note, doc.WorldRevision) {
			continue
		}
		if !attnengine.NoteEligibleForStopDeliveryWithFocusPolicy(note, doc.Focus, policy) {
			continue
		}
		if len(scopeSet) > 0 && note.Service != "" && !scopeSet[note.Service] {
			continue
		}
		urgent = append(urgent, note)
	}
	if len(urgent) == 0 {
		return writeJSON(cmd.OutOrStdout(), map[string]any{})
	}
	services := make([]string, 0, len(urgent))
	seen := map[string]bool{}
	for _, note := range urgent {
		if note.Service != "" && !seen[note.Service] {
			seen[note.Service] = true
			services = append(services, note.Service)
		}
	}
	if len(services) == 0 {
		services = scopeServices
	}
	brief, ok := store.TakeMidTurnBriefWithPolicy(root, services, policy)
	if !ok || strings.TrimSpace(brief.Text) == "" {
		return writeJSON(cmd.OutOrStdout(), map[string]any{})
	}
	out, err := agenthooks.FormatStop(host, brief.Text)
	if err != nil {
		return err
	}
	recordImpact(impact.Event{
		Action:       impact.ActionHookStop,
		Channel:      impact.ChannelHook,
		WorktreeRoot: root,
	})
	_, err = cmd.OutOrStdout().Write(append(out, '\n'))
	return err
}

// ensureHookWorktreeObserved registers a worktree with an already-running
// Runtime Service on the first hook event. It never autostarts and never
// returns an error to the host.
func ensureHookWorktreeObserved(ctx context.Context, root string) {
	if noRuntimeServiceFlag || !manifestInTree(root) || notesObservedForRoot(root) {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	dialCtx, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer cancel()
	conn, err := connectRunning(dialCtx)
	if err != nil {
		return
	}
	defer conn.Close()
	var world rpc.RuntimeWorldReadResult
	err = conn.Call(dialCtx, "runtime.world.read", rpc.RuntimeWorldReadParams{WorktreePath: root}, &world)
	if err == nil {
		return
	}
	var rpcErr *rpc.Error
	if !errors.As(err, &rpcErr) || rpcErr.Code != rpc.CodeNotFound {
		return
	}
	path := manifestAt(root)
	if path == "" {
		return
	}
	var indexed rpc.GroupsConfigGetResult
	_ = conn.Call(dialCtx, "groups.config.get", rpc.GroupsConfigGetParams{Path: &path}, &indexed)
}

// autoScopeServices names the services a worktree's own manifest declares. An
// unreadable or invalid manifest names none: scope the person did not write is
// not scope this build invents.
func autoScopeServices(root string) []string {
	for _, name := range groups.ConfigNames() {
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

func resolveHookHost(flag string, ev agenthooks.NormalizedEvent) agenthooks.Host {
	if flag = strings.TrimSpace(flag); flag != "" {
		if kind, err := agenthooks.ParseAgentKind(flag); err == nil {
			return hostFromAgentKind(kind)
		}
	}
	if ev.Host != "" {
		return ev.Host
	}
	return agenthooks.HostClaude
}

func hostFromAgentKind(k agenthooks.AgentKind) agenthooks.Host {
	switch k {
	case agenthooks.AgentCodex:
		return agenthooks.HostCodex
	case agenthooks.AgentCursor:
		return agenthooks.HostCursor
	case agenthooks.AgentGrok:
		return agenthooks.HostGrok
	case agenthooks.AgentPi:
		return agenthooks.HostPi
	case agenthooks.AgentOmp:
		return agenthooks.HostOmp
	case agenthooks.AgentAgy:
		return agenthooks.HostAgy
	default:
		return agenthooks.HostClaude
	}
}

func hookWorktreeRoot(start string) (root string, skip bool, err error) {
	start = strings.TrimSpace(start)
	if start == "" {
		return "", true, nil
	}
	root, err = resolveWorktree(start)
	if err != nil {
		return "", true, nil
	}
	hasManifest := manifestInTree(root)
	notesExist := notesExistForRoot(root)
	if !hasManifest && !notesExist {
		return "", true, nil
	}
	return root, false, nil
}

func manifestInTree(root string) bool {
	for _, name := range groups.ConfigNames() {
		if st, err := os.Stat(filepath.Join(root, name)); err == nil && st.Mode().IsRegular() {
			return true
		}
	}
	return false
}

func notesExistForRoot(root string) bool {
	path := attnengine.NotesPath(paths.Dir(), root)
	st, err := os.Stat(path)
	return err == nil && st.Mode().IsRegular()
}

func writeJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	return enc.Encode(v)
}
