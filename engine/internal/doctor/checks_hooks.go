package doctor

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/sheathedsharp/option-berth/engine/internal/claudehook"
	"github.com/sheathedsharp/option-berth/engine/internal/groups"
	"github.com/sheathedsharp/option-berth/engine/internal/runtimesvc/rpc"
)

// linkedWorktreeMainRoot reports the primary checkout when dir (or an ancestor
// directory of dir) is a linked git worktree whose `.git` entry is a file
// pointing at the primary repository's worktree admin directory.
func linkedWorktreeMainRoot(dir string) (string, bool) {
	co, ok := groups.Locate(dir)
	if !ok || !co.Linked() || co.Main == "" {
		return "", false
	}
	return co.Main, true
}

const projectSettingsLimit = 256 * 1024

// The two native hosts whose project hook files this package reads.
const (
	claudeHookCommand = "claude-hook"
	codexHookCommand  = "codex-hook"
	oberthHookMarker  = "oberth hook"
)

// checkClaudeHooks reports whether the worktree's committable Claude settings
// or the user-global ~/.claude/settings.json already include an option-berth
// hook command. It never reads settings.local.json and never writes files.
func checkClaudeHooks(_ context.Context, env *Env) rpc.DoctorCheck {
	if env.Project == "" {
		return skip("no project directory", "")
	}
	if len(nearestManifest(projectConfigDirs(env.Project))) == 0 {
		return skip("no "+groups.ConfigName+" for this project", "")
	}
	var looked []string
	for _, dir := range projectConfigDirs(env.Project) {
		path := filepath.Join(dir, ".claude", "settings.json")
		text, err := readProjectSettingsJSON(path)
		switch {
		case os.IsNotExist(err):
			looked = append(looked, path)
		case err != nil:
			return warn(
				"this worktree has "+groups.ConfigName+" but its project Claude settings could not be read",
				path+": "+err.Error(),
				"fix the project's .claude/settings.json, then merge hooks from `oberth agent claude-hook --print-config`. doctor does not read settings.local.json")
		case settingsContainOberthClaudeHooks(text):
			if problems := hookBudgetProblemsFor(text, claudeHookCommand); len(problems) > 0 && strings.Contains(text, claudeHookCommand) {
				return warn(
					"project Claude hooks are enabled, but the hook budget is too short",
					path+": "+strings.Join(problems, "; "),
					"run `oberth init-hooks --agent claude --dir <worktree>` or merge a fresh `oberth agent claude-hook --project <worktree> --print-config`; keep timeout at 20 or higher for legacy hooks. doctor does not rewrite this file")
			}
			return ok("project .claude/settings.json enables oberth Claude hooks", path)
		default:
			looked = append(looked, path+" (no claude-hook)")
		}
	}
	if home := strings.TrimSpace(env.Home); home != "" {
		globalPath := filepath.Join(home, ".claude", "settings.json")
		if text, err := readProjectSettingsJSON(globalPath); err == nil && settingsContainOberthClaudeHooks(text) {
			return ok("global ~/.claude/settings.json enables oberth Claude hooks", globalPath)
		}
		looked = append(looked, globalPath)
	}
	return warn(
		"this worktree has "+groups.ConfigName+" but Claude hooks are not enabled for Oberth",
		"looked at "+strings.Join(looked, ", "),
		"run `oberth init-hooks --agent detected --global` or `oberth init-hooks --agent claude --dir <worktree>`; do not rely on settings.local.json")
}

// checkCodexHooks reports whether the worktree's committable Codex hooks file
// or the user-global ~/.codex/hooks.json already includes an option-berth hook
// command. It never writes hook configuration.
func checkCodexHooks(_ context.Context, env *Env) rpc.DoctorCheck {
	if env.Project == "" {
		return skip("no project directory", "")
	}
	if len(nearestManifest(projectConfigDirs(env.Project))) == 0 {
		return skip("no "+groups.ConfigName+" for this project", "")
	}
	primaryRoot, isLinked := linkedWorktreeMainRoot(env.Project)
	var looked []string
	var linkedLocalHooks string
	for _, dir := range projectConfigDirs(env.Project) {
		path := filepath.Join(dir, ".codex", "hooks.json")
		text, err := readProjectSettingsJSON(path)
		switch {
		case os.IsNotExist(err):
			looked = append(looked, path)
		case err != nil:
			return warn(
				"this worktree has "+groups.ConfigName+" but its project Codex hooks could not be read",
				path+": "+err.Error(),
				"fix the project's .codex/hooks.json, then merge hooks from `oberth agent codex-hook --print-config`. doctor does not read the user-global Codex hooks file")
		case settingsContainOberthCodexHooks(text):
			if problems := hookBudgetProblemsFor(text, codexHookCommand); len(problems) > 0 && strings.Contains(text, codexHookCommand) {
				return warn(
					"project Codex hooks are enabled, but the hook budget is too short",
					path+": "+strings.Join(problems, "; "),
					"merge a fresh `oberth agent codex-hook --project <worktree> --print-config` into the project's .codex/hooks.json; use timeout 20 or higher for UserPromptSubmit, PostToolUse, and Stop, timeout 3 for Interrupt and SessionEnd, and do not pass `--lease 10s`. A newer oberth binary cannot stop Codex from cutting a shorter hook timeout first. doctor does not rewrite this file")
			}
			if !isLinked {
				return ok("project .codex/hooks.json enables oberth Codex hooks", path)
			}
			linkedLocalHooks = path
		default:
			looked = append(looked, path+" (no codex-hook)")
		}
	}
	if isLinked {
		primaryPath := filepath.Join(primaryRoot, ".codex", "hooks.json")
		text, err := readProjectSettingsJSON(primaryPath)
		if err == nil && settingsContainOberthCodexHooks(text) &&
			strings.Contains(text, "--allow-linked-worktrees") {
			if problems := hookBudgetProblemsFor(text, codexHookCommand); len(problems) > 0 {
				return warn(
					"primary checkout Codex hooks are enabled for linked worktrees, but the hook budget is too short",
					primaryPath+": "+strings.Join(problems, "; "),
					"merge a fresh `oberth agent codex-hook --project "+primaryRoot+
						" --allow-linked-worktrees --print-config` into "+primaryPath+
						"; use timeout 20 or higher for UserPromptSubmit, PostToolUse, and Stop, timeout 3 for Interrupt and SessionEnd, and do not pass `--lease 10s`. doctor does not rewrite this file")
			}
			linkedDotCodex := filepath.Join(env.Project, ".codex")
			info, err := os.Stat(linkedDotCodex)
			if err != nil || !info.IsDir() {
				return warn(
					"Codex CLI requires a .codex directory in this linked worktree to discover primary-checkout hooks",
					linkedDotCodex+" is missing or not a directory; primary hooks at "+primaryPath,
					"create an empty directory with `mkdir -p "+linkedDotCodex+"` (doctor does not create it); keep hooks in "+primaryPath+" with `--allow-linked-worktrees`")
			}
			return ok(
				"primary checkout .codex/hooks.json enables oberth Codex hooks for this linked worktree",
				primaryPath)
		}
		if linkedLocalHooks != "" {
			return warn(
				"Codex CLI may ignore .codex/hooks.json inside a linked git worktree",
				"linked worktree hooks at "+linkedLocalHooks+"; primary checkout hooks at "+primaryPath,
				"configure "+primaryPath+" with `oberth agent codex-hook --project "+primaryRoot+
					" --allow-linked-worktrees --print-config`, then merge the printed hooks into that file")
		}
		if home := strings.TrimSpace(env.Home); home != "" {
			globalPath := filepath.Join(home, ".codex", "hooks.json")
			if text, err := readProjectSettingsJSON(globalPath); err == nil && settingsContainOberthCodexHooks(text) {
				return ok("global ~/.codex/hooks.json enables oberth Codex hooks", globalPath)
			}
			looked = append(looked, globalPath)
		}
		looked = append(looked, primaryPath)
		return warn(
			"this linked worktree has "+groups.ConfigName+" but Codex hooks are not enabled on the primary checkout or globally",
			"looked at "+strings.Join(looked, ", "),
			"run `oberth init-hooks --agent codex --global`, or merge `oberth agent codex-hook --project "+primaryRoot+
				" --allow-linked-worktrees --print-config` into "+primaryPath)
	}
	if home := strings.TrimSpace(env.Home); home != "" {
		globalPath := filepath.Join(home, ".codex", "hooks.json")
		if text, err := readProjectSettingsJSON(globalPath); err == nil && settingsContainOberthCodexHooks(text) {
			return ok("global ~/.codex/hooks.json enables oberth Codex hooks", globalPath)
		}
		looked = append(looked, globalPath)
	}
	return warn(
		"this worktree has "+groups.ConfigName+" but Codex hooks are not enabled for Oberth",
		"looked at "+strings.Join(looked, ", "),
		"run `oberth init-hooks --agent detected --global` or `oberth init-hooks --agent codex --dir <worktree>`")
}

func readProjectSettingsJSON(path string) (string, error) {
	switch filepath.Base(path) {
	case "settings.json", "hooks.json":
	default:
		return "", fmt.Errorf("refusing to read %s", filepath.Base(path))
	}
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, projectSettingsLimit+1))
	if err != nil {
		return "", fmt.Errorf("reading: %w", err)
	}
	if len(data) > projectSettingsLimit {
		return "", fmt.Errorf("file exceeds %d bytes", projectSettingsLimit)
	}
	if !json.Valid(data) {
		return "", fmt.Errorf("not valid JSON")
	}
	return string(data), nil
}

func settingsContainHook(text, name string) bool {
	return strings.Contains(text, name)
}

func settingsContainOberthClaudeHooks(text string) bool {
	return strings.Contains(text, oberthHookMarker) || settingsContainHook(text, claudeHookCommand)
}

func settingsContainOberthCodexHooks(text string) bool {
	return strings.Contains(text, oberthHookMarker) || settingsContainHook(text, codexHookCommand)
}

// hookBudgetProblemsFor reports hook commands whose explicit timeout or
// --lease is shorter than the hook command budget. A newer binary cannot stop
// the host from cutting a shorter explicit timeout first. Omitting timeout is
// not a short budget: each host uses its own official default.
func hookBudgetProblemsFor(text, name string) []string {
	var doc map[string]any
	if err := json.Unmarshal([]byte(text), &doc); err != nil {
		return nil
	}
	hooks, _ := doc["hooks"].(map[string]any)
	provider := "claude"
	if name == codexHookCommand {
		provider = "codex"
	}
	leaseBudget := claudehook.HookCommandTimeout
	var problems []string
	for event, raw := range hooks {
		blocks, _ := raw.([]any)
		for _, block := range blocks {
			holder, _ := block.(map[string]any)
			inner, _ := holder["hooks"].([]any)
			for _, hook := range inner {
				item, _ := hook.(map[string]any)
				command, _ := item["command"].(string)
				if !strings.Contains(command, name) {
					continue
				}
				eventBudget := claudehook.HookEventTimeout(provider, event)
				timeout, hasTimeout := hookCommandTimeout(item)
				if hasTimeout && timeout < eventBudget {
					problems = append(problems, fmt.Sprintf("%s timeout is %s, shorter than the %s hook command budget", event, timeout, eventBudget))
				}
				if lease, ok := hookCommandLease(command); ok && lease < leaseBudget {
					problems = append(problems, fmt.Sprintf("%s --lease is %s, shorter than the %s hook command budget", event, lease, leaseBudget))
				}
			}
		}
	}
	sort.Strings(problems)
	return problems
}

func hookCommandTimeout(item map[string]any) (time.Duration, bool) {
	raw, ok := item["timeout"]
	if !ok || raw == nil {
		return 0, false
	}
	switch v := raw.(type) {
	case float64:
		return time.Duration(v * float64(time.Second)), true
	case json.Number:
		seconds, err := v.Float64()
		if err != nil {
			return 0, false
		}
		return time.Duration(seconds * float64(time.Second)), true
	default:
		return 0, false
	}
}

func hookCommandLease(command string) (time.Duration, bool) {
	tokens := splitHookCommand(command)
	for i, token := range tokens {
		switch {
		case token == "--lease" && i+1 < len(tokens):
			d, err := time.ParseDuration(tokens[i+1])
			if err != nil {
				return 0, false
			}
			return d, true
		case strings.HasPrefix(token, "--lease="):
			d, err := time.ParseDuration(strings.TrimPrefix(token, "--lease="))
			if err != nil {
				return 0, false
			}
			return d, true
		}
	}
	return 0, false
}

func splitHookCommand(command string) []string {
	var out []string
	var b strings.Builder
	var quote rune
	for _, r := range command {
		switch {
		case quote != 0:
			if r == quote {
				quote = 0
			} else {
				b.WriteRune(r)
			}
		case r == '\'' || r == '"':
			quote = r
		case unicode.IsSpace(r):
			if b.Len() > 0 {
				out = append(out, b.String())
				b.Reset()
			}
		default:
			b.WriteRune(r)
		}
	}
	if b.Len() > 0 {
		out = append(out, b.String())
	}
	return out
}
