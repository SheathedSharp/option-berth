package cmd

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/sheathedsharp/option-berth/engine/internal/agenthooks"
	"github.com/sheathedsharp/option-berth/engine/internal/berth"
	"github.com/sheathedsharp/option-berth/engine/internal/groups"
	"github.com/sheathedsharp/option-berth/engine/internal/kernel"
	"github.com/spf13/cobra"
)

var (
	hookHostFlag    string
	hookProjectFlag string
)

var hookCmd = &cobra.Command{
	Use:     "hook",
	Short:   "Coding-agent lifecycle hook endpoints (pre-tool blast-radius shield, post-tool, stop)",
	Hidden:  true,
	GroupID: commandGroupAgents,
}

var hookPreToolCmd = &cobra.Command{
	Use:   "pre-tool",
	Short: "Guard sibling berths against destructive shell commands and confirm existing oberth.yaml edits",
	Args:  cobra.NoArgs,
	RunE:  runHookPreTool,
}

var hookPostToolCmd = &cobra.Command{
	Use:   "post-tool",
	Short: "Emit compact failure alerts ONLY when the active berth has a live crash/OOM",
	Args:  cobra.NoArgs,
	RunE:  runHookPostTool,
}

var hookStopCmd = &cobra.Command{
	Use:   "stop",
	Short: "Remind the agent before stopping ONLY when the active berth has an unresolved crash/OOM",
	Args:  cobra.NoArgs,
	RunE:  runHookStop,
}

func init() {
	hookCmd.PersistentFlags().StringVar(&hookHostFlag, "host", "", "Explicit agent host protocol (claude, codex, cursor, grok, agy, pi, omp)")
	hookCmd.PersistentFlags().StringVar(&hookProjectFlag, "project", "", "Override worktree path")
	hookCmd.AddCommand(hookPreToolCmd, hookPostToolCmd, hookStopCmd)
	rootCmd.AddCommand(hookCmd)
}

func parseHookEvent(cmd *cobra.Command) (agenthooks.NormalizedEvent, agenthooks.Host, string) {
	raw, _ := io.ReadAll(io.LimitReader(cmd.InOrStdin(), 1<<20))
	fallbackCwd, _ := os.Getwd()
	if strings.TrimSpace(hookProjectFlag) != "" {
		fallbackCwd = hookProjectFlag
	}
	ev, err := agenthooks.NormalizeHookEvent(raw, fallbackCwd)
	if err != nil {
		ev = agenthooks.NormalizedEvent{Cwd: fallbackCwd, Host: agenthooks.HostClaude}
	}
	host := ev.Host
	if strings.TrimSpace(hookHostFlag) != "" {
		if k, kErr := agenthooks.ParseAgentKind(hookHostFlag); kErr == nil {
			host = agenthooks.Host(k.Slug())
		}
	}
	root := ev.Cwd
	if strings.TrimSpace(hookProjectFlag) != "" {
		root = hookProjectFlag
	}
	return ev, host, root
}

func runHookPreTool(cmd *cobra.Command, _ []string) error {
	ev, host, root := parseHookEvent(cmd)

	// 1. Cross-worktree physical blast-radius shield for shell commands.
	if isShellTool(ev.ToolName) && strings.TrimSpace(ev.Command) != "" {
		targets := fetchProtectedTargets(cmd.Context(), root)
		if hit := berth.CheckBlastRadius(ev.Command, targets); hit != nil {
			reason := fmt.Sprintf("[Option-Berth Shield] Blocked cross-worktree action (%s): %s. %s",
				hit.Scope, hit.Reason, hit.SuggestedAction)
			out, _ := agenthooks.FormatPreToolDeny(host, reason)
			fmt.Fprintln(cmd.OutOrStdout(), string(out))
			return nil
		}
	}

	// 2. Human confirmation with unified diff before modifying an existing oberth.yaml/berth.yaml.
	if mutates, reason := inspectManifestMutation(root, ev); mutates {
		out, _ := agenthooks.FormatPreToolAsk(host, reason)
		fmt.Fprintln(cmd.OutOrStdout(), string(out))
		return nil
	}

	return nil
}

func runHookPostTool(cmd *cobra.Command, _ []string) error {
	ev, host, root := parseHookEvent(cmd)
	if strings.TrimSpace(root) == "" {
		return nil
	}
	// Never nag after the agent just called berth_sense / berth_apply / berth_verify.
	if agenthooks.IsOberthToolOrCommand(ev) {
		return nil
	}
	msg := activeBerthFailureBrief(cmd.Context(), root)
	if msg == "" {
		return nil
	}
	out, _ := agenthooks.FormatPostTool(host, msg)
	fmt.Fprintln(cmd.OutOrStdout(), string(out))
	return nil
}

func runHookStop(cmd *cobra.Command, _ []string) error {
	ev, host, root := parseHookEvent(cmd)
	if ev.StopHookActive || strings.TrimSpace(root) == "" {
		return nil
	}
	msg := activeBerthFailureBrief(cmd.Context(), root)
	if msg == "" {
		return nil
	}
	out, _ := agenthooks.FormatStop(host, msg+" Run berth_sense or berth_apply(action='restart') to recover before finishing.")
	fmt.Fprintln(cmd.OutOrStdout(), string(out))
	return nil
}

func fetchProtectedTargets(ctx context.Context, activeRoot string) []berth.ProtectedTarget {
	if ctx == nil {
		ctx = context.Background()
	}
	c := kernel.NewClient("")
	kCtx, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
	defer cancel()
	if targets, err := c.Protected(kCtx, activeRoot); err == nil {
		return targets
	}
	return berth.CollectProtectedTargets(ctx, activeRoot)
}

// activeBerthFailureBrief stays 100% silent (returns "") unless this worktree
// has an active berth record with a live crashed/OOM/crash-loop node.
func activeBerthFailureBrief(ctx context.Context, root string) string {
	if ctx == nil {
		ctx = context.Background()
	}
	wtID := groups.WorktreeTokenFor(groups.Canonical(root))
	if _, active, _ := berth.LoadRecord(wtID); !active {
		return ""
	}
	sCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	st, err := senseViaKernelOrLocal(sCtx, berth.SenseRequest{WorktreeRoot: root})
	if err != nil {
		return ""
	}
	var failed []string
	for _, n := range st.Nodes {
		if n.Lifecycle == berth.LifecycleCrashed || n.Lifecycle == berth.LifecycleOOMKilled || n.Lifecycle == berth.LifecycleCrashLoop {
			line := fmt.Sprintf("%s=%s", n.Name, n.Lifecycle)
			if n.FirstError != "" {
				line += " (" + n.FirstError + ")"
			}
			failed = append(failed, line)
		}
	}
	if len(failed) == 0 {
		return ""
	}
	return "[Option-Berth] Active berth failure detected: " + strings.Join(failed, "; ")
}

func inspectManifestMutation(root string, ev agenthooks.NormalizedEvent) (bool, string) {
	isManifestBase := func(base string) bool {
		return base == "berth.yaml" || groups.IsConfigName(base)
	}
	if isFileMutationTool(ev.ToolName) {
		for _, rawPath := range ev.FilePaths {
			resolved := resolveHookPath(root, ev.Cwd, rawPath)
			base := filepath.Base(resolved)
			if !isManifestBase(base) {
				continue
			}
			existingBytes, err := os.ReadFile(resolved)
			if err != nil {
				continue // Creating a brand-new file needs no diff review.
			}
			existing := string(existingBytes)
			if proposed, ok := proposeEditedManifest(existing, ev.ToolInput); ok {
				if proposed == existing {
					return false, ""
				}
				return true, fmt.Sprintf("Coding agent wants to modify %s — confirm this change:\n\n%s", base, simpleLineDiff(base, existing, proposed))
			}
			return true, fmt.Sprintf("Coding agent wants to modify existing %s via %s — please review and confirm.", base, ev.ToolName)
		}
		return false, ""
	}
	if isShellTool(ev.ToolName) && strings.TrimSpace(ev.Command) != "" {
		existingFiles := groups.FilesIn(root)
		if info, err := os.Stat(filepath.Join(root, "berth.yaml")); err == nil && !info.IsDir() {
			existingFiles = append(existingFiles, filepath.Join(root, "berth.yaml"))
		}
		if len(existingFiles) == 0 {
			return false, ""
		}
		if name, mutates := shellCommandMutatesManifest(ev.Command, existingFiles); mutates {
			return true, fmt.Sprintf("Coding agent wants to modify existing %s via shell command — please confirm:\n\n  %s", name, strings.TrimSpace(ev.Command))
		}
	}
	return false, ""
}

func resolveHookPath(root, cwd, p string) string {
	p = strings.TrimSpace(p)
	if p == "" || filepath.IsAbs(p) {
		return filepath.Clean(p)
	}
	base := strings.TrimSpace(cwd)
	if base == "" {
		base = root
	}
	return filepath.Clean(filepath.Join(base, p))
}

func isFileMutationTool(tool string) bool {
	switch strings.ToLower(strings.TrimSpace(tool)) {
	case "write", "edit", "multiedit", "write_file", "edit_file", "write_to_file",
		"replace_file_content", "multi_replace_file_content", "apply_patch", "patch", "str_replace":
		return true
	default:
		return false
	}
}

func isShellTool(tool string) bool {
	switch strings.ToLower(strings.TrimSpace(tool)) {
	case "bash", "shell", "sh", "zsh", "run_command", "exec_command", "terminal", "command":
		return true
	default:
		return false
	}
}

func proposeEditedManifest(existing string, input map[string]any) (string, bool) {
	if input == nil {
		return "", false
	}
	for _, key := range []string{"content", "Content", "file_text", "text", "CodeContent"} {
		if s, ok := input[key].(string); ok {
			return s, true
		}
	}
	var oldStr, newStr string
	for _, k := range []string{"old_string", "old_str", "Target", "target"} {
		if s, ok := input[k].(string); ok && s != "" {
			oldStr = s
			break
		}
	}
	for _, k := range []string{"new_string", "new_str", "Replacement", "replacement"} {
		if s, ok := input[k].(string); ok {
			newStr = s
			break
		}
	}
	if oldStr != "" && strings.Contains(existing, oldStr) {
		return strings.Replace(existing, oldStr, newStr, 1), true
	}
	return "", false
}

var (
	shellManifestMutateRe = regexp.MustCompile(`(?:>|>>|\btee\b|\bsed\b[^\n;|&]*\s-[^\s]*i|\b(?:rm|mv|cp|truncate)\b)[^\n;|&]*(?:\.?oberth|berth)\.ya?ml\b`)
)

func shellCommandMutatesManifest(command string, existingFiles []string) (string, bool) {
	if !shellManifestMutateRe.MatchString(command) {
		return "", false
	}
	for _, path := range existingFiles {
		base := filepath.Base(path)
		if strings.Contains(command, base) {
			return base, true
		}
	}
	return "", false
}

func simpleLineDiff(name, before, after string) string {
	a := strings.Split(strings.TrimRight(before, "\n"), "\n")
	b := strings.Split(strings.TrimRight(after, "\n"), "\n")
	var out []string
	out = append(out, "--- a/"+name, "+++ b/"+name)
	maxLen := len(a)
	if len(b) > maxLen {
		maxLen = len(b)
	}
	for i := 0; i < maxLen && len(out) < 80; i++ {
		var al, bl string
		if i < len(a) {
			al = a[i]
		}
		if i < len(b) {
			bl = b[i]
		}
		if al == bl {
			out = append(out, " "+al)
			continue
		}
		if i < len(a) {
			out = append(out, "-"+al)
		}
		if i < len(b) {
			out = append(out, "+"+bl)
		}
	}
	return strings.Join(out, "\n")
}
