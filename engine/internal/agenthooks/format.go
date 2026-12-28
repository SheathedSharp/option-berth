package agenthooks

import (
	"encoding/json"
	"strings"
)

// FormatSessionStart returns host-specific JSON for session-start context.
func FormatSessionStart(host Host, text string) ([]byte, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return []byte("{}"), nil
	}
	switch host {
	case HostAgy, HostCursor, HostGrok, HostPi, HostOmp:
		return json.Marshal(map[string]any{"additionalContext": text})
	default:
		return json.Marshal(map[string]any{
			"hookSpecificOutput": map[string]any{
				"hookEventName":     "SessionStart",
				"additionalContext": text,
			},
		})
	}
}

// FormatPreToolContext returns host-specific JSON adding context before a tool runs.
func FormatPreToolContext(host Host, text string) ([]byte, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return []byte("{}"), nil
	}
	switch host {
	case HostAgy, HostCursor, HostGrok, HostPi, HostOmp:
		return json.Marshal(map[string]any{"additionalContext": text})
	default:
		return json.Marshal(map[string]any{
			"hookSpecificOutput": map[string]any{
				"hookEventName":     "PreToolUse",
				"additionalContext": text,
			},
		})
	}
}

// FormatPreToolAsk returns host-specific JSON requesting human confirmation
// before a coding agent mutates an existing oberth.yaml.
func FormatPreToolAsk(host Host, reason string) ([]byte, error) {
	reason = strings.TrimSpace(reason)
	if reason == "" {
		return []byte("{}"), nil
	}
	switch host {
	case HostCursor, HostGrok:
		return json.Marshal(map[string]any{
			"permission":    "ask",
			"user_message":  reason,
			"agent_message": "User confirmation requested before modifying oberth.yaml.",
		})
	case HostAgy, HostPi, HostOmp:
		return json.Marshal(map[string]any{
			"decision": "ask",
			"reason":   reason,
		})
	default:
		return json.Marshal(map[string]any{
			"hookSpecificOutput": map[string]any{
				"hookEventName":            "PreToolUse",
				"permissionDecision":       "ask",
				"permissionDecisionReason": reason,
			},
		})
	}
}

// FormatPreToolDeny returns host-specific JSON blocking a destructive tool
// invocation that would breach cross-worktree physical isolation.
func FormatPreToolDeny(host Host, reason string) ([]byte, error) {
	reason = strings.TrimSpace(reason)
	if reason == "" {
		return []byte("{}"), nil
	}
	switch host {
	case HostCursor, HostGrok:
		return json.Marshal(map[string]any{
			"permission":    "deny",
			"user_message":  reason,
			"agent_message": reason,
		})
	case HostAgy, HostPi, HostOmp:
		return json.Marshal(map[string]any{
			"decision": "deny",
			"reason":   reason,
		})
	default:
		return json.Marshal(map[string]any{
			"hookSpecificOutput": map[string]any{
				"hookEventName":            "PreToolUse",
				"permissionDecision":       "deny",
				"permissionDecisionReason": reason,
			},
		})
	}
}

// FormatPostTool returns host-specific JSON for a mid-turn brief.
func FormatPostTool(host Host, text string) ([]byte, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return []byte("{}"), nil
	}
	switch host {
	case HostAgy:
		return json.Marshal(map[string]any{"additionalContext": text})
	case HostCursor, HostGrok:
		return json.Marshal(map[string]any{"additionalContext": text})
	case HostPi, HostOmp:
		return json.Marshal(map[string]any{"additionalContext": text})
	default:
		return json.Marshal(map[string]any{
			"hookSpecificOutput": map[string]any{
				"hookEventName":     "PostToolUse",
				"additionalContext": text,
			},
		})
	}
}

// FormatStop returns host-specific JSON for an end-of-turn reminder.
func FormatStop(host Host, reason string) ([]byte, error) {
	reason = strings.TrimSpace(reason)
	if reason == "" {
		return []byte("{}"), nil
	}
	switch host {
	case HostAgy:
		return json.Marshal(map[string]any{"decision": "deny", "reason": reason})
	case HostCursor, HostGrok, HostPi, HostOmp:
		return json.Marshal(map[string]any{"followup_message": reason})
	default:
		return json.Marshal(map[string]any{"decision": "block", "reason": reason})
	}
}
