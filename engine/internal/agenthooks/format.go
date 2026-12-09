package agenthooks

import (
	"encoding/json"
	"strings"
)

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
