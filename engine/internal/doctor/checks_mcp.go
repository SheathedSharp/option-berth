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

	"github.com/sheathedsharp/option-berth/engine/internal/agenthooks"
	"github.com/sheathedsharp/option-berth/engine/internal/groups"
	"github.com/sheathedsharp/option-berth/engine/internal/runtimesvc/rpc"
)

const (
	mcpFixHint            = "run `oberth init-hooks` or `oberth mcp --print-config` to review a launcher snippet"
	globalClaudeJSONLimit = 16 * 1024 * 1024
)

type mcpPitfall struct {
	path   string
	reason string
}

func checkMCPConfig(_ context.Context, env *Env) rpc.DoctorCheck {
	if env.Project == "" {
		return skip("no project directory", "")
	}
	if len(nearestManifest(projectConfigDirs(env.Project))) == 0 {
		return skip("no "+groups.ConfigName+" for this project", "")
	}

	var pitfalls []mcpPitfall
	var validPaths []string
	var projectErrorOrValid bool

	for _, dir := range projectConfigDirs(env.Project) {
		for _, spec := range projectMCPConfigFiles(dir) {
			path := spec.path
			switch spec.kind {
			case "json":
				if _, err := os.Stat(path); os.IsNotExist(err) {
					continue
				}
				text, err := readMCPConfigBytes(path, projectSettingsLimit)
				if err != nil {
					return warn(
						"this worktree has "+groups.ConfigName+" but its project MCP config could not be read",
						path+": "+err.Error(),
						mcpFixHint)
				}
				if !json.Valid(text) {
					return warn(
						"this worktree has "+groups.ConfigName+" but its project MCP config is not valid JSON",
						path,
						mcpFixHint)
				}
				v, p := inspectJSONMCPServers(path, string(text))
				validPaths = append(validPaths, v...)
				pitfalls = append(pitfalls, p...)
				if len(v) > 0 || len(p) > 0 {
					projectErrorOrValid = true
				}
			case "codex":
				if _, err := os.Stat(path); os.IsNotExist(err) {
					continue
				}
				v, p, err := inspectCodexMCPConfig(path)
				if err != nil {
					return warn(
						"this worktree has "+groups.ConfigName+" but its Codex MCP config could not be read",
						path+": "+err.Error(),
						mcpFixHint)
				}
				validPaths = append(validPaths, v...)
				pitfalls = append(pitfalls, p...)
				if len(v) > 0 || len(p) > 0 {
					projectErrorOrValid = true
				}
			}
		}
	}

	if len(validPaths) > 0 && len(pitfalls) == 0 {
		return ok("MCP config registers oberth mcp", strings.Join(validPaths, ", "))
	}
	if len(pitfalls) > 0 {
		return mcpPitfallsWarn(pitfalls)
	}

	if home := strings.TrimSpace(env.Home); home != "" && !projectErrorOrValid {
		for _, spec := range globalMCPConfigFiles(home) {
			path := spec.path
			switch spec.kind {
			case "codex":
				v, p, err := inspectCodexMCPConfig(path)
				if err != nil {
					continue
				}
				validPaths = append(validPaths, v...)
				pitfalls = append(pitfalls, p...)
			default:
				if _, err := os.Stat(path); os.IsNotExist(err) {
					continue
				}
				text, err := readMCPConfigBytes(path, spec.limit)
				if err != nil || !json.Valid(text) {
					continue
				}
				v, p := inspectJSONMCPServers(path, string(text))
				validPaths = append(validPaths, v...)
				pitfalls = append(pitfalls, p...)
			}
		}
	}

	if len(validPaths) > 0 && len(pitfalls) == 0 {
		return ok("MCP config registers oberth mcp", strings.Join(validPaths, ", "))
	}
	if len(pitfalls) > 0 {
		return mcpPitfallsWarn(pitfalls)
	}

	return skipWithFix(
		"no MCP config registers oberth mcp for this project",
		"CLI-only usage is valid; hooks and MCP are optional",
		mcpFixHint)
}

type mcpConfigFile struct {
	path  string
	kind  string
	limit int64
}

func projectMCPConfigFiles(dir string) []mcpConfigFile {
	return []mcpConfigFile{
		{filepath.Join(dir, ".mcp.json"), "json", projectSettingsLimit},
		{filepath.Join(dir, ".cursor", "mcp.json"), "json", projectSettingsLimit},
		{filepath.Join(dir, ".codex", "config.toml"), "codex", projectSettingsLimit},
	}
}

func globalMCPConfigFiles(home string) []mcpConfigFile {
	return []mcpConfigFile{
		// ~/.claude.json stores Claude Code project metadata alongside mcpServers and can exceed 256 KiB.
		{filepath.Join(home, ".claude.json"), "json", globalClaudeJSONLimit},
		{filepath.Join(home, ".cursor", "mcp.json"), "json", projectSettingsLimit},
		{filepath.Join(home, ".codex", "config.toml"), "codex", projectSettingsLimit},
	}
}

func readMCPConfigBytes(path string, limit int64) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil {
		return nil, fmt.Errorf("reading: %w", err)
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("file exceeds %d bytes", limit)
	}
	return data, nil
}

func inspectJSONMCPServers(path, text string) (valid []string, pitfalls []mcpPitfall) {
	var root map[string]any
	if err := json.Unmarshal([]byte(text), &root); err != nil {
		pitfalls = append(pitfalls, mcpPitfall{path, "invalid JSON"})
		return valid, pitfalls
	}
	servers, _ := root["mcpServers"].(map[string]any)
	if servers == nil {
		return valid, pitfalls
	}
	names := make([]string, 0, len(servers))
	for name := range servers {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		entry, ok := servers[name].(map[string]any)
		if !ok {
			continue
		}
		if !jsonMCPServerInvokesOberth(name, entry) {
			continue
		}
		command, _ := entry["command"].(string)
		args := stringSlice(entry["args"])
		if issue := validateMCPLauncher(command, args); issue != "" {
			pitfalls = append(pitfalls, mcpPitfall{path, fmt.Sprintf("server %q: %s", name, issue)})
			continue
		}
		valid = append(valid, path)
	}
	return valid, pitfalls
}

func jsonMCPServerInvokesOberth(name string, entry map[string]any) bool {
	if name == "option-berth" || name == "option_berth" {
		return true
	}
	command, _ := entry["command"].(string)
	return commandIsOberthBinary(command)
}

func inspectCodexMCPConfig(path string) (valid []string, pitfalls []mcpPitfall, err error) {
	spec, err := agenthooks.InspectCodexMCP(path, projectSettingsLimit)
	if err != nil {
		return nil, nil, err
	}
	if !spec.Present {
		return valid, pitfalls, nil
	}
	if issue := validateMCPLauncher(spec.Command, spec.Args); issue != "" {
		pitfalls = append(pitfalls, mcpPitfall{path, "[mcp_servers.option_berth]: " + issue})
	}
	if !codexEnvVarsOK(spec.EnvVars) {
		pitfalls = append(pitfalls, mcpPitfall{
			path,
			`[mcp_servers.option_berth] omits env_vars containing "BERTH_HOME" and "BERTH_RUNTIME_SERVICE_SOCKET"`,
		})
	}
	if len(pitfalls) > 0 {
		return valid, pitfalls, nil
	}
	valid = append(valid, path)
	return valid, pitfalls, nil
}

func codexEnvVarsOK(envVars []string) bool {
	need := map[string]bool{"BERTH_HOME": false, "BERTH_RUNTIME_SERVICE_SOCKET": false}
	for _, v := range envVars {
		if _, ok := need[v]; ok {
			need[v] = true
		}
	}
	for _, ok := range need {
		if !ok {
			return false
		}
	}
	return true
}

func validateMCPLauncher(command string, args []string) string {
	command = strings.TrimSpace(command)
	if command == "" {
		return "command is empty"
	}
	if filepath.IsAbs(command) {
		info, err := os.Stat(command)
		if err != nil {
			return "command path does not exist: " + command
		}
		if info.IsDir() {
			return "command path is a directory: " + command
		}
	}
	if !argsIncludeMCPSubcommand(args) {
		return `args must include "mcp" subcommand`
	}
	if issue := validateWorktreeArgs(args); issue != "" {
		return issue
	}
	return ""
}

func commandIsOberthBinary(command string) bool {
	trimmed := strings.TrimSpace(command)
	if trimmed == "" {
		return false
	}
	base := strings.ToLower(filepath.Base(trimmed))
	return base == "oberth" || base == "oberth.exe"
}

func argsIncludeMCPSubcommand(args []string) bool {
	for _, arg := range args {
		if arg == "mcp" {
			return true
		}
	}
	return false
}

func validateWorktreeArgs(args []string) string {
	for i, arg := range args {
		var wt string
		switch {
		case arg == "--worktree":
			if i+1 >= len(args) {
				return "--worktree flag is present without a path"
			}
			wt = strings.TrimSpace(args[i+1])
		case strings.HasPrefix(arg, "--worktree="):
			wt = strings.TrimSpace(strings.TrimPrefix(arg, "--worktree="))
		default:
			continue
		}
		if wt == "" {
			return "--worktree path is empty"
		}
		if !filepath.IsAbs(wt) {
			return "--worktree path must be absolute: " + wt
		}
		if info, err := os.Stat(wt); err != nil || !info.IsDir() {
			return "--worktree path is not an existing directory: " + wt
		}
	}
	return ""
}

func mcpPitfallsWarn(pitfalls []mcpPitfall) rpc.DoctorCheck {
	var lines []string
	for _, p := range pitfalls {
		lines = append(lines, p.path+": "+p.reason)
	}
	return warn(
		"MCP config for oberth mcp has problems",
		strings.Join(lines, "; "),
		mcpFixHint)
}

func stringSlice(v any) []string {
	raw, ok := v.([]any)
	if !ok {
		return nil
	}
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		s, ok := item.(string)
		if ok {
			out = append(out, s)
		}
	}
	return out
}
