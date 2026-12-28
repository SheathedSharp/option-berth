package agenthooks

import (
	"encoding/json"
	"path/filepath"
	"regexp"
	"strings"
)

// Host names the coding-agent protocol formatter.
type Host string

const (
	HostClaude Host = "claude"
	HostCodex  Host = "codex"
	HostCursor Host = "cursor"
	HostGrok   Host = "grok"
	HostPi     Host = "pi"
	HostOmp    Host = "omp"
	HostAgy    Host = "agy"
)

// NormalizedEvent is the cross-host hook stdin envelope.
type NormalizedEvent struct {
	SessionID      string
	Cwd            string
	HookEvent      string
	ToolName       string
	ToolInput      map[string]any
	Command        string
	FilePaths      []string
	TaskHint       string
	StopHookActive bool
	LoopCount      int
	Host           Host
	Raw            map[string]any
}

var oberthMCPTool = regexp.MustCompile(`(?i)(mcp[_\-.].*option[-_]berth|(^|[_\-.])(oberth_(inspect|logs|up|restart|down)|berth_(sense|apply|verify))$)`)

// NormalizeHookEvent parses stdin JSON from any supported host.
func NormalizeHookEvent(raw []byte, fallbackCwd string) (NormalizedEvent, error) {
	var root map[string]any
	if len(strings.TrimSpace(string(raw))) == 0 {
		root = map[string]any{}
	} else if err := json.Unmarshal(raw, &root); err != nil {
		return NormalizedEvent{}, err
	}
	ev := NormalizedEvent{Raw: root}
	ev.SessionID = firstString(root, "session_id", "conversation_id", "sessionId")
	ev.Cwd = firstString(root, "cwd", "working_directory", "workspace_root", "workspaceRoot")
	if ev.Cwd == "" {
		if ws := firstWorkspacePath(root); ws != "" {
			ev.Cwd = ws
		}
	}
	if ev.Cwd == "" {
		ev.Cwd = fallbackCwd
	}
	ev.HookEvent = strings.ToLower(firstString(root, "hook_event_name", "hookEventName", "event", "hook_event"))
	ev.ToolName = strings.ToLower(firstString(root, "tool_name", "toolName", "tool", "name"))
	if ev.ToolName == "" {
		if tc := asMap(root["toolCall"]); tc != nil {
			ev.ToolName = strings.ToLower(firstString(tc, "name", "tool_name", "toolName"))
		}
		if tc := asMap(root["tool_call"]); tc != nil && ev.ToolName == "" {
			ev.ToolName = strings.ToLower(firstString(tc, "name", "tool_name", "toolName"))
		}
	}
	ev.ToolInput = toolInput(root)
	ev.Command = firstString(root, "command", "cmd", "command_line")
	if ev.Command == "" {
		if ev.ToolInput != nil {
			ev.Command = firstString(ev.ToolInput, "command", "cmd", "command_line", "CommandLine", "Command")
		}
	}
	ev.StopHookActive = firstBool(root, "stop_hook_active", "stopHookActive")
	ev.LoopCount = int(firstNumber(root, "loop_count", "loopCount"))
	ev.FilePaths = filePathsFromEvent(root)
	ev.TaskHint = firstString(root, "task_hint", "taskHint", "user_prompt", "userPrompt", "prompt", "task")
	ev.Host = DetectHost(root, ev)
	return ev, nil
}

func filePathsFromEvent(root map[string]any) []string {
	input := toolInput(root)
	if input == nil {
		return nil
	}
	var paths []string
	addPath := func(s string) {
		s = strings.TrimSpace(s)
		if s != "" {
			paths = append(paths, s)
		}
	}
	for _, key := range []string{
		"file_path", "path", "filePath", "target_file", "TargetFile", "filename", "file",
		"directory", "dir",
	} {
		addPath(firstString(input, key))
	}
	for _, key := range []string{"paths", "files"} {
		for _, item := range asSlice(input[key]) {
			if s, ok := item.(string); ok {
				addPath(s)
			}
		}
	}
	return paths
}

func firstWorkspacePath(root map[string]any) string {
	for _, key := range []string{"workspacePaths", "workspace_paths"} {
		arr := asSlice(root[key])
		for _, item := range arr {
			if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
				return s
			}
		}
	}
	return ""
}

func toolInput(root map[string]any) map[string]any {
	for _, key := range []string{"tool_input", "toolInput", "input"} {
		if m := asMap(root[key]); m != nil {
			return m
		}
	}
	return nil
}

func firstString(m map[string]any, keys ...string) string {
	for _, key := range keys {
		if v, ok := m[key]; ok {
			if s, ok := v.(string); ok {
				return strings.TrimSpace(s)
			}
		}
	}
	return ""
}

func firstBool(m map[string]any, keys ...string) bool {
	for _, key := range keys {
		if v, ok := m[key]; ok {
			switch t := v.(type) {
			case bool:
				return t
			case float64:
				return t != 0
			}
		}
	}
	return false
}

func firstNumber(m map[string]any, keys ...string) float64 {
	for _, key := range keys {
		if v, ok := m[key]; ok {
			switch t := v.(type) {
			case float64:
				return t
			case int:
				return float64(t)
			}
		}
	}
	return 0
}

// DetectHost picks the response formatter; explicit --host wins at the CLI layer.
func DetectHost(root map[string]any, ev NormalizedEvent) Host {
	if h := strings.ToLower(firstString(root, "host")); h != "" {
		if kind, err := ParseAgentKind(h); err == nil {
			return hostFromAgent(kind)
		}
	}
	// Cursor payloads sometimes carry camelCase keys only.
	if _, ok := root["hookEventName"]; ok {
		return HostCursor
	}
	if _, ok := root["hook_event_name"]; ok {
		return HostClaude
	}
	return HostClaude
}

func hostFromAgent(k AgentKind) Host {
	switch k {
	case AgentCodex:
		return HostCodex
	case AgentCursor:
		return HostCursor
	case AgentGrok:
		return HostGrok
	case AgentPi:
		return HostPi
	case AgentOmp:
		return HostOmp
	case AgentAgy:
		return HostAgy
	default:
		return HostClaude
	}
}

// IsOberthToolOrCommand reports whether the finished tool was Oberth itself.
func IsOberthToolOrCommand(ev NormalizedEvent) bool {
	tool := ev.ToolName
	if oberthMCPTool.MatchString(tool) {
		return true
	}
	switch tool {
	case "berth_sense", "berth_apply", "berth_verify",
		"oberth_inspect", "oberth_logs", "oberth_up", "oberth_restart", "oberth_down":
		return true
	}
	cmd := strings.TrimSpace(ev.Command)
	if cmd == "" {
		return false
	}
	lower := strings.ToLower(cmd)
	for _, verb := range []string{
		"oberth sense",
		"oberth status",
		"oberth logs",
		"oberth up",
		"oberth fork",
		"oberth restart",
		"oberth checkpoint",
		"oberth reset",
		"oberth down",
		"oberth verify",
	} {
		if strings.Contains(lower, verb) {
			return true
		}
	}
	if strings.HasPrefix(filepath.Base(lower), "oberth") && strings.Contains(lower, " mcp") {
		return true
	}
	return false
}
