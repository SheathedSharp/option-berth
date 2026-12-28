package agenthooks

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

func quoteHookBinary(binary string) string {
	if !strings.ContainsAny(binary, " \t'\"") {
		return binary
	}
	return "'" + strings.ReplaceAll(binary, "'", "'\"'\"'") + "'"
}

func isOberthHookCommand(cmd string) bool {
	if strings.Contains(cmd, "oberth-hook.ts") {
		return true
	}
	return isOberthHookSubcommand(cmd, "session-start") ||
		isOberthHookSubcommand(cmd, "pre-tool") ||
		isOberthHookSubcommand(cmd, "post-tool") ||
		isOberthHookSubcommand(cmd, "stop")
}

func isOberthHookSubcommand(cmd, sub string) bool {
	first, rest := splitFirstShellToken(cmd)
	if first == "" {
		return false
	}
	base := strings.ToLower(filepath.Base(strings.ReplaceAll(first, "\\", "/")))
	if base != "oberth" && base != "oberth.exe" {
		return false
	}
	rest = strings.TrimSpace(rest)
	prefix := "hook " + sub
	if !strings.HasPrefix(rest, prefix) {
		return false
	}
	if len(rest) == len(prefix) {
		return true
	}
	next := rest[len(prefix)]
	return next == ' ' || next == '\t'
}

func splitFirstShellToken(s string) (string, string) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", ""
	}
	if s[0] == '\'' || s[0] == '"' {
		q := s[0]
		if end := strings.IndexByte(s[1:], q); end >= 0 {
			return s[1 : 1+end], s[2+end:]
		}
	}
	if idx := strings.IndexAny(s, " \t"); idx >= 0 {
		return s[:idx], s[idx:]
	}
	return s, ""
}

// HookWiringState describes which unified Oberth hook events a Claude/Codex
// hook file wires.
type HookWiringState struct {
	HasSessionStart bool
	HasPreTool      bool
	HasPostTool     bool
	HasStop         bool
}

// Complete reports whether the core attention delivery hooks (post-tool + stop)
// are wired.
func (s HookWiringState) Complete() bool { return s.HasPostTool && s.HasStop }

// Full reports whether all v5 unified hook events (pre-tool, post-tool, stop)
// are wired. SessionStart is intentionally retired in v5 (zero cold noise).
func (s HookWiringState) Full() bool {
	return s.HasPreTool && s.HasPostTool && s.HasStop
}

// Partial reports whether exactly one of the core attention hook events is wired.
func (s HookWiringState) Partial() bool { return (s.HasPostTool || s.HasStop) && !s.Complete() }

// InspectClaudeStyleHooks parses a Claude/Codex JSON hooks file and reports
// which unified `oberth hook` events are wired under any oberth binary path.
func InspectClaudeStyleHooks(raw string) HookWiringState {
	root, ok := parseJSONMap(raw)
	if !ok {
		return HookWiringState{}
	}
	hooks := asMap(root["hooks"])
	if hooks == nil {
		return HookWiringState{}
	}
	return HookWiringState{
		HasSessionStart: claudeArrayHasOberthSubcommand(asSlice(hooks["SessionStart"]), "session-start"),
		HasPreTool:      claudeArrayHasOberthSubcommand(asSlice(hooks["PreToolUse"]), "pre-tool"),
		HasPostTool:     claudeArrayHasOberthSubcommand(asSlice(hooks["PostToolUse"]), "post-tool"),
		HasStop:         claudeArrayHasOberthSubcommand(asSlice(hooks["Stop"]), "stop"),
	}
}

func claudeArrayHasOberthSubcommand(arr []any, sub string) bool {
	for _, e := range arr {
		m := asMap(e)
		if m == nil {
			continue
		}
		if isOberthHookSubcommand(asString(m["command"]), sub) {
			return true
		}
		for _, item := range asSlice(m["hooks"]) {
			im := asMap(item)
			if im != nil && isOberthHookSubcommand(asString(im["command"]), sub) {
				return true
			}
		}
	}
	return false
}

func hookCommand(binary, sub, host string) string {
	bin := quoteHookBinary(binary)
	if host == "" {
		return fmt.Sprintf("%s hook %s", bin, sub)
	}
	return fmt.Sprintf("%s hook %s --host %s", bin, sub, host)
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

func arrayHasAnyOberthHook(arr []any) bool {
	for _, e := range arr {
		m := asMap(e)
		if m == nil {
			continue
		}
		if isOberthHookCommand(asString(m["command"])) {
			return true
		}
		for _, item := range asSlice(m["hooks"]) {
			im := asMap(item)
			if im != nil && isOberthHookCommand(asString(im["command"])) {
				return true
			}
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
	// Prune any retired v4 SessionStart oberth hook entries so upgrades leave zero cold noise.
	if existingSession := asSlice(hooks["SessionStart"]); len(existingSession) > 0 {
		cleaned, removed := removeFromClaudeEventArray(existingSession)
		if removed {
			if len(cleaned) == 0 {
				delete(hooks, "SessionStart")
			} else {
				hooks["SessionStart"] = cleaned
			}
			changed = true
		}
	}
	preCmd := hookCommand(binary, "pre-tool", "")
	postCmd := hookCommand(binary, "post-tool", "")
	stopCmd := hookCommand(binary, "stop", "")
	for _, spec := range []struct {
		event   string
		cmd     string
		timeout float64
	}{
		{"PreToolUse", preCmd, 5},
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
	specs := []struct {
		event string
		cmd   string
	}{
		{"preToolUse", hookCommand(binary, "pre-tool", host)},
		{"postToolUse", hookCommand(binary, "post-tool", host)},
		{"stop", hookCommand(binary, "stop", host)},
	}
	for _, spec := range specs {
		arr := asSlice(hooks[spec.event])
		if arr == nil {
			arr = []any{}
		}
		if arrayHasCommand(arr, spec.cmd) {
			hooks[spec.event] = arr
			continue
		}
		arr = append(arr, map[string]any{
			"command":    spec.cmd,
			"failClosed": false,
		})
		hooks[spec.event] = arr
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
	preCmd := hookCommand(binary, "pre-tool", "agy")
	postCmd := hookCommand(binary, "post-tool", "agy")
	stopCmd := hookCommand(binary, "stop", "agy")

	for _, spec := range []struct {
		event string
		cmd   string
	}{
		{"PreToolUse", preCmd},
		{"PostToolUse", postCmd},
	} {
		arr := asSlice(oberthHook[spec.event])
		if arr == nil {
			arr = []any{}
		}
		if !claudeArrayHasCommand(arr, spec.cmd) {
			arr = append(arr, map[string]any{
				"matcher": ".*",
				"hooks": []any{
					map[string]any{"type": "command", "command": spec.cmd},
				},
			})
			oberthHook[spec.event] = arr
			changed = true
		}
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

func hooksConfiguredInFile(agent AgentKind, path, binary string) bool {
	raw, err := readFileString(path)
	if err != nil {
		return false
	}
	if binary == "" {
		binary = "oberth"
	}
	switch agent {
	case AgentPi, AgentOmp:
		return piOmpIsOberthExtension(raw)
	case AgentAgy:
		return agyHooksConfigured(raw, binary)
	case AgentCursor:
		return cursorGrokHooksConfigured(raw, binary, "cursor")
	case AgentGrok:
		return cursorGrokHooksConfigured(raw, binary, "grok")
	case AgentClaude, AgentCodex:
		return claudeStyleHooksConfigured(raw, binary)
	default:
		return false
	}
}

func hooksPresentForUninit(agent AgentKind, path string) bool {
	raw, err := readFileString(path)
	if err != nil {
		return false
	}
	switch agent {
	case AgentPi, AgentOmp:
		return piOmpIsOberthExtension(raw)
	case AgentAgy:
		root, ok := parseJSONMap(raw)
		if !ok {
			return false
		}
		spec := asMap(root["oberth"])
		return spec != nil && (arrayHasAnyOberthHook(asSlice(spec["PreToolUse"])) || arrayHasAnyOberthHook(asSlice(spec["PostToolUse"])) || arrayHasAnyOberthHook(asSlice(spec["Stop"])))
	case AgentCursor, AgentGrok:
		root, ok := parseJSONMap(raw)
		if !ok {
			return false
		}
		hooks := asMap(root["hooks"])
		return hooks != nil && (arrayHasAnyOberthHook(asSlice(hooks["preToolUse"])) || arrayHasAnyOberthHook(asSlice(hooks["postToolUse"])) || arrayHasAnyOberthHook(asSlice(hooks["stop"])))
	case AgentClaude, AgentCodex:
		root, ok := parseJSONMap(raw)
		if !ok {
			return false
		}
		hooks := asMap(root["hooks"])
		return hooks != nil && (arrayHasAnyOberthHook(asSlice(hooks["SessionStart"])) || arrayHasAnyOberthHook(asSlice(hooks["PreToolUse"])) || arrayHasAnyOberthHook(asSlice(hooks["PostToolUse"])) || arrayHasAnyOberthHook(asSlice(hooks["Stop"])))
	default:
		return false
	}
}

func parseJSONMap(raw string) (map[string]any, bool) {
	trimmed := strings.TrimSpace(stripUTF8BOM(raw))
	if trimmed == "" {
		return nil, false
	}
	var root map[string]any
	if err := json.Unmarshal([]byte(trimmed), &root); err != nil || root == nil {
		return nil, false
	}
	return root, true
}

func claudeStyleHooksConfigured(raw, binary string) bool {
	root, ok := parseJSONMap(raw)
	if !ok {
		return false
	}
	hooks := asMap(root["hooks"])
	if hooks == nil {
		return false
	}
	return claudeArrayHasCommand(asSlice(hooks["PreToolUse"]), hookCommand(binary, "pre-tool", "")) &&
		claudeArrayHasCommand(asSlice(hooks["PostToolUse"]), hookCommand(binary, "post-tool", "")) &&
		claudeArrayHasCommand(asSlice(hooks["Stop"]), hookCommand(binary, "stop", ""))
}

func cursorGrokHooksConfigured(raw, binary, host string) bool {
	root, ok := parseJSONMap(raw)
	if !ok {
		return false
	}
	hooks := asMap(root["hooks"])
	if hooks == nil {
		return false
	}
	return arrayHasCommand(asSlice(hooks["preToolUse"]), hookCommand(binary, "pre-tool", host)) &&
		arrayHasCommand(asSlice(hooks["postToolUse"]), hookCommand(binary, "post-tool", host)) &&
		arrayHasCommand(asSlice(hooks["stop"]), hookCommand(binary, "stop", host))
}

func agyHooksConfigured(raw, binary string) bool {
	root, ok := parseJSONMap(raw)
	if !ok {
		return false
	}
	spec := asMap(root["oberth"])
	if spec == nil {
		return false
	}
	return claudeArrayHasCommand(asSlice(spec["PreToolUse"]), hookCommand(binary, "pre-tool", "agy")) &&
		claudeArrayHasCommand(asSlice(spec["PostToolUse"]), hookCommand(binary, "post-tool", "agy")) &&
		arrayHasCommand(asSlice(spec["Stop"]), hookCommand(binary, "stop", "agy"))
}

func piOmpIsOberthExtension(raw string) bool {
	return strings.Contains(raw, "oberth hook post-tool") ||
		strings.Contains(raw, "recordPostToolWithOberth") ||
		strings.Contains(raw, "oberth-hook.ts")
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
	if _, err := os.Stat(path); err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	root, _, err := readJSONObject(path)
	if err != nil {
		return false, err
	}
	hooks := asMap(root["hooks"])
	if hooks == nil {
		return false, nil
	}
	changed := false
	for _, event := range []string{"SessionStart", "PreToolUse", "PostToolUse", "Stop"} {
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
	if _, err := os.Stat(path); err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	root, _, err := readJSONObject(path)
	if err != nil {
		return false, err
	}
	hooks := asMap(root["hooks"])
	if hooks == nil {
		return false, nil
	}
	changed := false
	for _, event := range []string{"preToolUse", "postToolUse", "stop"} {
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
	if _, err := os.Stat(path); err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	root, _, err := readJSONObject(path)
	if err != nil {
		return false, err
	}
	spec := asMap(root["oberth"])
	if spec == nil {
		return false, nil
	}
	changed := false
	for _, event := range []string{"PreToolUse", "PostToolUse", "Stop"} {
		arr := asSlice(spec[event])
		if arr == nil {
			continue
		}
		var newArr []any
		var c bool
		if event == "Stop" {
			newArr, c = removeFromSimpleHookArray(arr)
		} else {
			newArr, c = removeFromClaudeEventArray(arr)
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
