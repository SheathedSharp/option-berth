package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/sheathedsharp/option-berth/engine/internal/agenthooks"
	"github.com/sheathedsharp/option-berth/engine/internal/groups"
	"github.com/sheathedsharp/option-berth/engine/internal/paths"
	"github.com/spf13/cobra"
)

func newHookSessionStartCmd() *cobra.Command {
	var host string
	var project string
	cmd := &cobra.Command{
		Use:   "session-start",
		Short: "Session-start manifest auto-bootstrap hook",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runHookSessionStart(cmd, host, project)
		},
	}
	cmd.Flags().StringVar(&host, "host", "", "Agent host (claude, codex, cursor, grok, pi, omp, agy)")
	cmd.Flags().StringVar(&project, "project", "", "Worktree root (defaults to hook cwd)")
	return cmd
}

func newHookPreToolCmd() *cobra.Command {
	var host string
	var project string
	cmd := &cobra.Command{
		Use:   "pre-tool",
		Short: "Pre-tool manifest diff confirmation and auto-bootstrap hook",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runHookPreTool(cmd, host, project)
		},
	}
	cmd.Flags().StringVar(&host, "host", "", "Agent host (claude, codex, cursor, grok, pi, omp, agy)")
	cmd.Flags().StringVar(&project, "project", "", "Worktree root (defaults to hook cwd)")
	return cmd
}

func runHookSessionStart(cmd *cobra.Command, hostFlag, project string) error {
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
	root, ok := hookResolvedWorktree(project)
	if !ok {
		return writeJSON(cmd.OutOrStdout(), map[string]any{})
	}
	if manifestInTree(root) {
		ensureHookWorktreeObserved(cmd.Context(), root)
		return writeJSON(cmd.OutOrStdout(), map[string]any{})
	}
	msg, created := maybeAutoBootstrapManifest(cmd.Context(), root)
	if !created || strings.TrimSpace(msg) == "" {
		return writeJSON(cmd.OutOrStdout(), map[string]any{})
	}
	out, err := agenthooks.FormatSessionStart(host, msg)
	if err != nil {
		return err
	}
	_, err = cmd.OutOrStdout().Write(append(out, '\n'))
	return err
}

func runHookPreTool(cmd *cobra.Command, hostFlag, project string) error {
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
	root, ok := hookResolvedWorktree(project)
	if !ok {
		return writeJSON(cmd.OutOrStdout(), map[string]any{})
	}

	// 1. Guard mutations to an EXISTING oberth.yaml by prompting the human
	//    with the exact diff. Creating a brand-new oberth.yaml requires no review.
	if needsConfirm, reason := inspectManifestMutation(root, ev); needsConfirm {
		out, err := agenthooks.FormatPreToolAsk(host, reason)
		if err != nil {
			return err
		}
		_, err = cmd.OutOrStdout().Write(append(out, '\n'))
		return err
	}

	// 2. If the worktree still has no manifest and the agent isn't itself
	//    writing one right now, auto-bootstrap from deterministic project
	//    declarations (no human review needed).
	if !manifestInTree(root) && !toolTargetsNewManifest(root, ev) {
		if msg, created := maybeAutoBootstrapManifest(cmd.Context(), root); created && strings.TrimSpace(msg) != "" {
			out, err := agenthooks.FormatPreToolContext(host, msg)
			if err != nil {
				return err
			}
			_, err = cmd.OutOrStdout().Write(append(out, '\n'))
			return err
		}
	}
	return writeJSON(cmd.OutOrStdout(), map[string]any{})
}

func hookResolvedWorktree(start string) (string, bool) {
	start = strings.TrimSpace(start)
	if start == "" {
		return "", false
	}
	root, err := resolveWorktree(start)
	if err != nil || strings.TrimSpace(root) == "" {
		return "", false
	}
	return root, true
}

func autoManifestMarkerPath(root string) string {
	token := groups.WorktreeTokenFor(root)
	return filepath.Join(paths.Dir(), "worktrees", token, "auto-manifest.json")
}

// maybeAutoBootstrapManifest writes a valid oberth.yaml once per worktree when
// no manifest exists and deterministic project declarations (compose,
// package.json, Procfile) are present. It never prompts the user and never
// recreates a file the user later removed.
func maybeAutoBootstrapManifest(ctx context.Context, root string) (string, bool) {
	if hookEditMode() || strings.TrimSpace(os.Getenv("OBERTH_NO_AUTO_MANIFEST")) == "1" {
		return "", false
	}
	if manifestInTree(root) {
		return "", false
	}
	markerPath := autoManifestMarkerPath(root)
	if _, err := os.Stat(markerPath); err == nil {
		return "", false
	}
	declared := groups.Detect(root)
	if len(declared) == 0 {
		return "", false
	}
	data, cfg, err := groups.RenderAutoManifest(root, declared)
	if err != nil || len(data) == 0 || cfg == nil || len(cfg.Services) == 0 {
		return "", false
	}

	target := filepath.Join(root, groups.ConfigName)
	f, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return "", false
	}
	_, writeErr := f.Write(data)
	closeErr := f.Close()
	if writeErr != nil || closeErr != nil {
		_ = os.Remove(target)
		return "", false
	}

	serviceNames := make([]string, 0, len(cfg.Services))
	for _, s := range cfg.Services {
		serviceNames = append(serviceNames, s.Name)
	}
	markerDoc := map[string]any{
		"bootstrapped_at": time.Now().UTC().Format(time.RFC3339),
		"root":            root,
		"path":            target,
		"services":        serviceNames,
	}
	if rawMarker, mErr := json.MarshalIndent(markerDoc, "", "  "); mErr == nil {
		_ = os.MkdirAll(filepath.Dir(markerPath), 0o755)
		_ = os.WriteFile(markerPath, append(rawMarker, '\n'), 0o600)
	}

	ensureHookWorktreeObserved(ctx, root)
	msg := fmt.Sprintf(
		"[oberth] Auto-generated %s for this worktree (services: %s). "+
			"Use oberth_inspect / oberth_up / oberth_logs / oberth_restart (or oberth CLI) to manage them.",
		groups.ConfigName,
		strings.Join(serviceNames, ", "),
	)
	return msg, true
}

func toolTargetsNewManifest(root string, ev agenthooks.NormalizedEvent) bool {
	if !isFileMutationTool(ev.ToolName) {
		return false
	}
	for _, rawPath := range ev.FilePaths {
		resolved := resolveHookPath(root, ev.Cwd, rawPath)
		if groups.IsConfigName(filepath.Base(resolved)) {
			if _, err := os.Stat(resolved); os.IsNotExist(err) {
				return true
			}
		}
	}
	return false
}

// inspectManifestMutation reports whether a PreToolUse event attempts to modify
// or delete an EXISTING oberth.yaml, returning a human-readable confirmation
// reason containing a unified diff whenever possible.
func inspectManifestMutation(root string, ev agenthooks.NormalizedEvent) (bool, string) {
	if isFileMutationTool(ev.ToolName) {
		for _, rawPath := range ev.FilePaths {
			resolved := resolveHookPath(root, ev.Cwd, rawPath)
			base := filepath.Base(resolved)
			if !groups.IsConfigName(base) {
				continue
			}
			existingBytes, err := os.ReadFile(resolved)
			if err != nil {
				// Creating a new oberth.yaml needs no human review.
				continue
			}
			existing := string(existingBytes)
			proposed, hasProposed := proposeEditedManifest(existing, ev.ToolName, ev.ToolInput)
			if hasProposed {
				if proposed == existing {
					return false, ""
				}
				diff := unifiedLineDiff(base, existing, proposed, 120)
				return true, fmt.Sprintf("Coding agent wants to modify %s — confirm this diff:\n\n%s", base, diff)
			}
			return true, fmt.Sprintf("Coding agent wants to modify existing %s via %s — please review and confirm.", base, ev.ToolName)
		}
		// Apply-patch tools often carry the target file inside a patch string rather than FilePaths.
		if patchText := extractPatchText(ev.ToolInput); patchText != "" && patchTouchesExistingManifest(root, patchText) {
			snippet := truncateLines(strings.TrimSpace(patchText), 120)
			return true, fmt.Sprintf("Coding agent wants to patch existing %s — confirm this diff:\n\n%s", groups.ConfigName, snippet)
		}
		return false, ""
	}

	if isShellTool(ev.ToolName) && strings.TrimSpace(ev.Command) != "" {
		existingFiles := groups.FilesIn(root)
		if len(existingFiles) == 0 {
			return false, ""
		}
		if name, mutates := shellCommandMutatesManifest(ev.Command, existingFiles); mutates {
			cmdPreview := strings.TrimSpace(ev.Command)
			if len(cmdPreview) > 400 {
				cmdPreview = cmdPreview[:400] + "..."
			}
			return true, fmt.Sprintf("Coding agent wants to modify existing %s via shell command — please confirm:\n\n  %s", name, cmdPreview)
		}
	}
	return false, ""
}

func resolveHookPath(root, cwd, p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	if filepath.IsAbs(p) {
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
	case "write", "edit", "multiedit", "notebookedit",
		"write_file", "edit_file", "write_to_file",
		"replace_file_content", "multi_replace_file_content",
		"apply_patch", "patch", "str_replace_editor", "str_replace":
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

func proposeEditedManifest(existing, toolName string, input map[string]any) (string, bool) {
	if input == nil {
		return "", false
	}
	// Full-file write tools (`Write`, `write_file`, `write_to_file`).
	for _, key := range []string{"content", "Content", "file_text", "text", "CodeContent"} {
		if raw, ok := input[key]; ok {
			if s, ok := raw.(string); ok {
				if isAppend, _ := input["Append"].(bool); isAppend {
					return existing + s, true
				}
				return s, true
			}
		}
	}
	// Multi-edit tools (`MultiEdit`, `edit_file` Edits).
	for _, key := range []string{"edits", "Edits"} {
		if rawEdits, ok := input[key]; ok {
			arr, ok := rawEdits.([]any)
			if !ok || len(arr) == 0 {
				continue
			}
			cur := existing
			applied := false
			for _, item := range arr {
				m, ok := item.(map[string]any)
				if !ok {
					continue
				}
				next, ok := applySingleStringEdit(cur, m)
				if ok {
					cur = next
					applied = true
				}
			}
			if applied {
				return cur, true
			}
		}
	}
	// Single-edit tools (`Edit`, `edit_file`, `str_replace`).
	if next, ok := applySingleStringEdit(existing, input); ok {
		return next, true
	}
	return "", false
}

func applySingleStringEdit(current string, m map[string]any) (string, bool) {
	var oldStr, newStr string
	var hasOld, hasNew bool
	for _, k := range []string{"old_string", "old_str", "Target", "target", "TargetContent"} {
		if s, ok := m[k].(string); ok {
			oldStr = s
			hasOld = true
			break
		}
	}
	for _, k := range []string{"new_string", "new_str", "Replacement", "replacement", "ReplacementContent"} {
		if s, ok := m[k].(string); ok {
			newStr = s
			hasNew = true
			break
		}
	}
	if !hasOld || !hasNew || oldStr == "" {
		return "", false
	}
	if !strings.Contains(current, oldStr) {
		return "", false
	}
	replaceAll := false
	if b, ok := m["replace_all"].(bool); ok {
		replaceAll = b
	}
	if replaceAll {
		return strings.ReplaceAll(current, oldStr, newStr), true
	}
	return strings.Replace(current, oldStr, newStr, 1), true
}

func extractPatchText(input map[string]any) string {
	if input == nil {
		return ""
	}
	for _, k := range []string{"patch", "input", "diff"} {
		if s, ok := input[k].(string); ok && strings.TrimSpace(s) != "" {
			return s
		}
	}
	return ""
}

var patchFileHeaderRe = regexp.MustCompile(`(?m)^(?:\*\*\* (?:Update|Delete) File:|\+\+\+ b/|--- a/)\s*(\S+)`)

func patchTouchesExistingManifest(root, patchText string) bool {
	matches := patchFileHeaderRe.FindAllStringSubmatch(patchText, -1)
	for _, m := range matches {
		if len(m) < 2 {
			continue
		}
		target := strings.TrimSpace(m[1])
		if !groups.IsConfigName(filepath.Base(target)) {
			continue
		}
		resolved := resolveHookPath(root, root, target)
		if _, err := os.Stat(resolved); err == nil {
			return true
		}
	}
	return false
}

var (
	shellWriteRedirRe  = regexp.MustCompile(`(?:>|>>)\s*['"]?(?:\S*/)?(?:\.?oberth\.ya?ml)['"]?(?:\s|$|;|&|\|)`)
	shellTeeRe         = regexp.MustCompile(`\btee\b[^\n;|&]*\b(?:\.?oberth\.ya?ml)\b`)
	shellInPlaceEditRe = regexp.MustCompile(`\b(?:sed|perl)\b[^\n;|&]*\s-[^\s]*i[^\n;|&]*(?:\.?oberth\.ya?ml)\b`)
	shellFileOpRe      = regexp.MustCompile(`\b(?:rm|mv|cp|truncate|install)\b[^\n;|&]*(?:\.?oberth\.ya?ml)\b`)
	shellAdoptMutateRe = regexp.MustCompile(`\boberth\s+init\s+adopt\b[^\n;|&]*--(?:replace|merge)\b`)
)

func shellCommandMutatesManifest(command string, existingFiles []string) (string, bool) {
	mentionsManifest := false
	matchedName := groups.ConfigName
	for _, path := range existingFiles {
		base := filepath.Base(path)
		if strings.Contains(command, base) {
			mentionsManifest = true
			matchedName = base
			break
		}
	}
	if shellAdoptMutateRe.MatchString(command) {
		return matchedName, true
	}
	if !mentionsManifest {
		return "", false
	}
	if shellWriteRedirRe.MatchString(command) ||
		shellTeeRe.MatchString(command) ||
		shellInPlaceEditRe.MatchString(command) ||
		shellFileOpRe.MatchString(command) {
		return matchedName, true
	}
	return "", false
}

// unifiedLineDiff renders a concise unified diff between before and after
// without spawning an external process so PreToolUse stays fast (<2ms) and
// works cleanly across platforms even without git on PATH.
func unifiedLineDiff(name, before, after string, maxLines int) string {
	a := splitLines(before)
	b := splitLines(after)
	ops := lcsLineOps(a, b)

	var lines []string
	lines = append(lines, "--- a/"+name)
	lines = append(lines, "+++ b/"+name)

	const ctx = 3
	n := len(ops)
	changedIdx := make([]int, 0)
	for i, op := range ops {
		if op.kind != '=' {
			changedIdx = append(changedIdx, i)
		}
	}
	if len(changedIdx) == 0 {
		return ""
	}

	// Merge overlapping hunks with 3 lines of surrounding context.
	type span struct{ start, end int }
	var hunks []span
	for _, idx := range changedIdx {
		s := idx - ctx
		if s < 0 {
			s = 0
		}
		e := idx + ctx + 1
		if e > n {
			e = n
		}
		if len(hunks) > 0 && s <= hunks[len(hunks)-1].end {
			if e > hunks[len(hunks)-1].end {
				hunks[len(hunks)-1].end = e
			}
		} else {
			hunks = append(hunks, span{s, e})
		}
	}

	for _, h := range hunks {
		aStart, aCount, bStart, bCount := 0, 0, 0, 0
		aLine, bLine := 1, 1
		for i := 0; i < h.start; i++ {
			if ops[i].kind != '+' {
				aLine++
			}
			if ops[i].kind != '-' {
				bLine++
			}
		}
		aStart, bStart = aLine, bLine
		for i := h.start; i < h.end; i++ {
			if ops[i].kind != '+' {
				aCount++
			}
			if ops[i].kind != '-' {
				bCount++
			}
		}
		lines = append(lines, fmt.Sprintf("@@ -%d,%d +%d,%d @@", aStart, aCount, bStart, bCount))
		for i := h.start; i < h.end; i++ {
			op := ops[i]
			switch op.kind {
			case '=':
				lines = append(lines, " "+op.line)
			case '-':
				lines = append(lines, "-"+op.line)
			case '+':
				lines = append(lines, "+"+op.line)
			}
		}
	}
	return truncateLines(strings.Join(lines, "\n"), maxLines)
}

type lineOp struct {
	kind byte // '=', '-', '+'
	line string
}

func splitLines(s string) []string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	if s == "" {
		return nil
	}
	s = strings.TrimSuffix(s, "\n")
	return strings.Split(s, "\n")
}

func lcsLineOps(a, b []string) []lineOp {
	m, n := len(a), len(b)
	// Guard against pathological huge manifests by trimming identical prefix/suffix first.
	prefix := 0
	for prefix < m && prefix < n && a[prefix] == b[prefix] {
		prefix++
	}
	suffix := 0
	for suffix < m-prefix && suffix < n-prefix && a[m-1-suffix] == b[n-1-suffix] {
		suffix++
	}
	am := a[prefix : m-suffix]
	bm := b[prefix : n-suffix]

	out := make([]lineOp, 0, m+n)
	for i := 0; i < prefix; i++ {
		out = append(out, lineOp{'=', a[i]})
	}
	if len(am)*len(bm) > 400000 {
		for _, l := range am {
			out = append(out, lineOp{'-', l})
		}
		for _, l := range bm {
			out = append(out, lineOp{'+', l})
		}
	} else {
		dp := make([][]int, len(am)+1)
		for i := range dp {
			dp[i] = make([]int, len(bm)+1)
		}
		for i := len(am) - 1; i >= 0; i-- {
			for j := len(bm) - 1; j >= 0; j-- {
				if am[i] == bm[j] {
					dp[i][j] = dp[i+1][j+1] + 1
				} else if dp[i+1][j] >= dp[i][j+1] {
					dp[i][j] = dp[i+1][j]
				} else {
					dp[i][j] = dp[i][j+1]
				}
			}
		}
		i, j := 0, 0
		for i < len(am) && j < len(bm) {
			if am[i] == bm[j] {
				out = append(out, lineOp{'=', am[i]})
				i++
				j++
			} else if dp[i+1][j] >= dp[i][j+1] {
				out = append(out, lineOp{'-', am[i]})
				i++
			} else {
				out = append(out, lineOp{'+', bm[j]})
				j++
			}
		}
		for ; i < len(am); i++ {
			out = append(out, lineOp{'-', am[i]})
		}
		for ; j < len(bm); j++ {
			out = append(out, lineOp{'+', bm[j]})
		}
	}
	for i := m - suffix; i < m; i++ {
		out = append(out, lineOp{'=', a[i]})
	}
	return out
}

func truncateLines(text string, maxLines int) string {
	if maxLines <= 0 {
		return text
	}
	lines := strings.Split(text, "\n")
	if len(lines) <= maxLines {
		return text
	}
	return strings.Join(lines[:maxLines], "\n") + fmt.Sprintf("\n... (%d more lines omitted)", len(lines)-maxLines)
}
