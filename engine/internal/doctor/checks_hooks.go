package doctor

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/sheathedsharp/option-berth/engine/internal/agenthooks"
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

func unifiedOberthHooksConfigured(text string) bool {
	return agenthooks.InspectClaudeStyleHooks(text).Complete()
}

func partialOberthHooks(text string) bool {
	return agenthooks.InspectClaudeStyleHooks(text).Partial()
}

// checkClaudeHooks reports whether the worktree's committable Claude settings
// or the user-global ~/.claude/settings.json already include unified Oberth
// hooks. It never reads settings.local.json and never writes files.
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
				"fix the project's .claude/settings.json, then run `oberth hooks install --agent claude --dir <worktree>`. doctor does not read settings.local.json")
		case unifiedOberthHooksConfigured(text):
			return ok("project .claude/settings.json enables oberth hooks", path)
		case partialOberthHooks(text):
			return warn(
				"project Claude hooks mention oberth but are incomplete",
				path+": must wire both `oberth hook post-tool` and `oberth hook stop`",
				"run `oberth hooks install --agent claude --dir <worktree>`")
		default:
			looked = append(looked, path+" (no oberth hooks)")
		}
	}
	if home := strings.TrimSpace(env.Home); home != "" {
		globalPath := filepath.Join(home, ".claude", "settings.json")
		if text, err := readProjectSettingsJSON(globalPath); err == nil && unifiedOberthHooksConfigured(text) {
			return ok("global ~/.claude/settings.json enables oberth hooks", globalPath)
		}
		looked = append(looked, globalPath)
	}
	return warn(
		"this worktree has "+groups.ConfigName+" but Claude hooks are not enabled for Oberth",
		"looked at "+strings.Join(looked, ", "),
		"run `oberth hooks install --agent detected --global` or `oberth hooks install --agent claude --dir <worktree>`; do not rely on settings.local.json")
}

// checkCodexHooks reports whether the worktree's committable Codex hooks file
// or the user-global ~/.codex/hooks.json already includes unified Oberth
// hooks. It never writes hook configuration.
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
				"fix the project's .codex/hooks.json, then run `oberth hooks install --agent codex --dir <worktree>`")
		case unifiedOberthHooksConfigured(text):
			if !isLinked {
				return ok("project .codex/hooks.json enables oberth hooks", path)
			}
			linkedLocalHooks = path
		case partialOberthHooks(text):
			return warn(
				"project Codex hooks mention oberth but are incomplete",
				path+": must wire both `oberth hook post-tool` and `oberth hook stop`",
				"run `oberth hooks install --agent codex --dir <worktree>`")
		default:
			looked = append(looked, path+" (no oberth hooks)")
		}
	}
	if isLinked {
		primaryPath := filepath.Join(primaryRoot, ".codex", "hooks.json")
		text, err := readProjectSettingsJSON(primaryPath)
		if err == nil && unifiedOberthHooksConfigured(text) {
			linkedDotCodex := filepath.Join(env.Project, ".codex")
			info, err := os.Stat(linkedDotCodex)
			if err != nil || !info.IsDir() {
				return warn(
					"Codex CLI requires a .codex directory in this linked worktree to discover primary-checkout hooks",
					linkedDotCodex+" is missing or not a directory; primary hooks at "+primaryPath,
					"create an empty directory with `mkdir -p "+linkedDotCodex+"` (doctor does not create it); install hooks with `oberth hooks install --agent codex --dir "+primaryRoot+"` on the primary checkout")
			}
			return ok(
				"primary checkout .codex/hooks.json enables oberth hooks for this linked worktree",
				primaryPath)
		}
		if linkedLocalHooks != "" {
			return warn(
				"Codex CLI may ignore .codex/hooks.json inside a linked git worktree",
				"linked worktree hooks at "+linkedLocalHooks+"; primary checkout hooks at "+primaryPath,
				"run `oberth hooks install --agent codex --dir "+primaryRoot+"` on the primary checkout")
		}
		if home := strings.TrimSpace(env.Home); home != "" {
			globalPath := filepath.Join(home, ".codex", "hooks.json")
			if text, err := readProjectSettingsJSON(globalPath); err == nil && unifiedOberthHooksConfigured(text) {
				return ok("global ~/.codex/hooks.json enables oberth hooks", globalPath)
			}
			looked = append(looked, globalPath)
		}
		looked = append(looked, primaryPath)
		return warn(
			"this linked worktree has "+groups.ConfigName+" but Codex hooks are not enabled on the primary checkout or globally",
			"looked at "+strings.Join(looked, ", "),
			"run `oberth hooks install --agent codex --global` or `oberth hooks install --agent codex --dir "+primaryRoot+"`")
	}
	if home := strings.TrimSpace(env.Home); home != "" {
		globalPath := filepath.Join(home, ".codex", "hooks.json")
		if text, err := readProjectSettingsJSON(globalPath); err == nil && unifiedOberthHooksConfigured(text) {
			return ok("global ~/.codex/hooks.json enables oberth hooks", globalPath)
		}
		looked = append(looked, globalPath)
	}
	return warn(
		"this worktree has "+groups.ConfigName+" but Codex hooks are not enabled for Oberth",
		"looked at "+strings.Join(looked, ", "),
		"run `oberth hooks install --agent detected --global` or `oberth hooks install --agent codex --dir <worktree>`")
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
