package agenthooks

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
)

func isOberthHookCommand(cmd string) bool {
	return strings.Contains(cmd, "oberth hook ") || strings.Contains(cmd, "oberth-hook.ts")
}

func hookCommand(binary, sub, host string) string {
	if host == "" {
		return fmt.Sprintf("%s hook %s", binary, sub)
	}
	return fmt.Sprintf("%s hook %s --host %s", binary, sub, host)
}

func arrayHasCommand(arr []any, cmd string) bool {
	for _, e := range arr {
		m := asMap(e)
		if m == nil {
			continue
		}
		if asString(m["command"]) == cmd {
			return true
		}
	}
	return false
}

func claudeArrayHasCommand(arr []any, cmd string) bool {
	for _, e := range arr {
		m := asMap(e)
		if m == nil {
			continue
		}
		if asString(m["command"]) == cmd {
			return true
		}
		inner := asSlice(m["hooks"])
		if arrayHasCommand(inner, cmd) {
			return true
		}
	}
	return false
}

func installClaudeStyleHooks(path, binary string) (bool, error) {
	root, _, err := readJSONObject(path)
	if err != nil {
		return false, err
	}
	hooks := asMap(root["hooks"])
	if hooks == nil {
		hooks = map[string]any{}
		root["hooks"] = hooks
	}
	changed := false
	postCmd := hookCommand(binary, "post-tool", "")
	stopCmd := hookCommand(binary, "stop", "")
	for _, spec := range []struct {
		event   string
		cmd     string
		timeout float64
	}{
		{"PostToolUse", postCmd, 5},
		{"Stop", stopCmd, 5},
	} {
		arr := asSlice(hooks[spec.event])
		if arr == nil {
			arr = []any{}
		}
		if claudeArrayHasCommand(arr, spec.cmd) {
			hooks[spec.event] = arr
			continue
		}
		entry := map[string]any{
			"hooks": []any{
				map[string]any{
					"type":    "command",
					"command": spec.cmd,
					"timeout": spec.timeout,
				},
			},
		}
		arr = append(arr, entry)
		hooks[spec.event] = arr
		changed = true
	}
	if !changed {
		return false, nil
	}
	return true, writeJSONObject(path, root)
}

func installCursorGrokHooks(path, binary, host string) (bool, error) {
	root, _, err := readJSONObject(path)
	if err != nil {
		return false, err
	}
	changed := false
	if _, ok := root["version"]; !ok {
		root["version"] = 1
		changed = true
	}
	hooks := asMap(root["hooks"])
	if hooks == nil {
		hooks = map[string]any{}
		root["hooks"] = hooks
	}
	postCmd := hookCommand(binary, "post-tool", host)
	stopCmd := hookCommand(binary, "stop", host)
	for event, cmd := range map[string]string{
		"postToolUse": postCmd,
		"stop":        stopCmd,
	} {
		arr := asSlice(hooks[event])
		if arr == nil {
			arr = []any{}
		}
		if arrayHasCommand(arr, cmd) {
			hooks[event] = arr
			continue
		}
		arr = append(arr, map[string]any{
			"command":    cmd,
			"failClosed": false,
		})
		hooks[event] = arr
		changed = true
	}
	if !changed {
		return false, nil
	}
	return true, writeJSONObject(path, root)
}

func installAgyHooks(path, binary string) (bool, error) {
	root, _, err := readJSONObject(path)
	if err != nil {
		return false, err
	}
	oberthHook := asMap(root["oberth"])
	if oberthHook == nil {
		oberthHook = map[string]any{}
		root["oberth"] = oberthHook
	}
	changed := false
	postCmd := hookCommand(binary, "post-tool", "agy")
	stopCmd := hookCommand(binary, "stop", "agy")

	postArr := asSlice(oberthHook["PostToolUse"])
	if postArr == nil {
		postArr = []any{}
	}
	if !claudeArrayHasCommand(postArr, postCmd) {
		postArr = append(postArr, map[string]any{
			"matcher": ".*",
			"hooks": []any{
				map[string]any{"type": "command", "command": postCmd},
			},
		})
		oberthHook["PostToolUse"] = postArr
		changed = true
	}

	stopArr := asSlice(oberthHook["Stop"])
	if stopArr == nil {
		stopArr = []any{}
	}
	if !arrayHasCommand(stopArr, stopCmd) {
		stopArr = append(stopArr, map[string]any{"type": "command", "command": stopCmd})
		oberthHook["Stop"] = stopArr
		changed = true
	}
	if !changed {
		return false, nil
	}
	return true, writeJSONObject(path, root)
}

func installHooksForAgent(agent AgentKind, path, binary string) (bool, error) {
	switch agent {
	case AgentPi, AgentOmp:
		return installTSExtension(path)
	case AgentCursor:
		return installCursorGrokHooks(path, binary, "cursor")
	case AgentGrok:
		return installCursorGrokHooks(path, binary, "grok")
	case AgentClaude, AgentCodex:
		return installClaudeStyleHooks(path, binary)
	case AgentAgy:
		return installAgyHooks(path, binary)
	default:
		return false, fmt.Errorf("unsupported agent")
	}
}

func hooksConfiguredInFile(agent AgentKind, path string) bool {
	raw, err := readFileString(path)
	if err != nil {
		return false
	}
	switch agent {
	case AgentPi, AgentOmp:
		return piOmpIsOberthExtension(raw)
	case AgentAgy:
		return agyHooksConfigured(raw)
	default:
		return strings.Contains(raw, "oberth hook post-tool")
	}
}

func agyHooksConfigured(raw string) bool {
	trimmed := strings.TrimSpace(stripUTF8BOM(raw))
	if trimmed == "" {
		return false
	}
	var root map[string]any
	if err := json.Unmarshal([]byte(trimmed), &root); err != nil {
		return false
	}
	spec := asMap(root["oberth"])
	if spec == nil {
		return false
	}
	post := asSlice(spec["PostToolUse"])
	stop := asSlice(spec["Stop"])
	return claudeArrayHasCommand(post, "oberth hook post-tool --host agy") ||
		arrayHasCommand(stop, "oberth hook stop --host agy") ||
		strings.Contains(raw, "oberth hook post-tool --host agy")
}

func piOmpIsOberthExtension(raw string) bool {
	return strings.Contains(raw, "oberth hook post-tool") || strings.Contains(raw, "oberth-hook.ts")
}

func removeFromSimpleHookArray(arr []any) ([]any, bool) {
	var changed bool
	var out []any
	for _, e := range arr {
		m := asMap(e)
		if m == nil {
			out = append(out, e)
			continue
		}
		if isOberthHookCommand(asString(m["command"])) {
			changed = true
			continue
		}
		out = append(out, e)
	}
	return out, changed
}

func removeFromClaudeEventArray(arr []any) ([]any, bool) {
	var changed bool
	var out []any
	for _, e := range arr {
		m := asMap(e)
		if m == nil {
			out = append(out, e)
			continue
		}
		if isOberthHookCommand(asString(m["command"])) {
			changed = true
			continue
		}
		inner := asSlice(m["hooks"])
		if inner != nil {
			newInner, innerChanged := removeFromSimpleHookArray(inner)
			if innerChanged {
				changed = true
				if len(newInner) == 0 {
					continue
				}
				m["hooks"] = newInner
			}
		}
		out = append(out, m)
	}
	return out, changed
}

func uninitClaudeStyleHooks(path string) (bool, error) {
	root, _, err := readJSONObject(path)
	if err != nil {
		return false, err
	}
	hooks := asMap(root["hooks"])
	if hooks == nil {
		return false, nil
	}
	changed := false
	for _, event := range []string{"PostToolUse", "Stop"} {
		arr := asSlice(hooks[event])
		if arr == nil {
			continue
		}
		newArr, c := removeFromClaudeEventArray(arr)
		if c {
			changed = true
			if len(newArr) == 0 {
				delete(hooks, event)
			} else {
				hooks[event] = newArr
			}
		}
	}
	if !changed {
		return false, nil
	}
	return true, writeJSONObject(path, root)
}

func uninitCursorGrokHooks(path string) (bool, error) {
	root, _, err := readJSONObject(path)
	if err != nil {
		return false, err
	}
	hooks := asMap(root["hooks"])
	if hooks == nil {
		return false, nil
	}
	changed := false
	for _, event := range []string{"postToolUse", "stop"} {
		arr := asSlice(hooks[event])
		if arr == nil {
			continue
		}
		newArr, c := removeFromSimpleHookArray(arr)
		if c {
			changed = true
			if len(newArr) == 0 {
				delete(hooks, event)
			} else {
				hooks[event] = newArr
			}
		}
	}
	if !changed {
		return false, nil
	}
	return true, writeJSONObject(path, root)
}

func uninitAgyHooks(path string) (bool, error) {
	root, _, err := readJSONObject(path)
	if err != nil {
		return false, err
	}
	spec := asMap(root["oberth"])
	if spec == nil {
		return false, nil
	}
	changed := false
	for _, event := range []string{"PostToolUse", "Stop"} {
		arr := asSlice(spec[event])
		if arr == nil {
			continue
		}
		newArr, c := removeFromClaudeEventArray(arr)
		if event == "Stop" {
			newArr, c = removeFromSimpleHookArray(arr)
		}
		if c {
			changed = true
			if len(newArr) == 0 {
				delete(spec, event)
			} else {
				spec[event] = newArr
			}
		}
	}
	if len(spec) == 0 {
		delete(root, "oberth")
	}
	if !changed {
		return false, nil
	}
	return true, writeJSONObject(path, root)
}

func uninitPiOmpHook(path string) (bool, error) {
	st, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	if !st.Mode().IsRegular() {
		return false, nil
	}
	raw, err := readFileString(path)
	if err != nil {
		return false, err
	}
	if !piOmpIsOberthExtension(raw) {
		return false, nil
	}
	if err := os.Remove(path); err != nil {
		return false, err
	}
	return true, nil
}

func uninitHooksAt(agent AgentKind, path string) (bool, error) {
	switch agent {
	case AgentPi, AgentOmp:
		return uninitPiOmpHook(path)
	case AgentCursor, AgentGrok:
		return uninitCursorGrokHooks(path)
	case AgentClaude, AgentCodex:
		return uninitClaudeStyleHooks(path)
	case AgentAgy:
		return uninitAgyHooks(path)
	default:
		return false, nil
	}
}