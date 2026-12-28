package mcp

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// RenderClientConfig prints reviewable MCP launcher config without touching disk.
func RenderClientConfig(target, binaryPath, pinnedWorktree string, readOnly bool) (string, error) {
	binaryPath = strings.TrimSpace(binaryPath)
	if binaryPath == "" {
		return "", errors.New("binary path is required")
	}
	args := []string{"mcp"}
	if strings.TrimSpace(pinnedWorktree) != "" {
		args = append(args, "--worktree", pinnedWorktree)
	}
	if readOnly {
		args = append(args, "--read-only")
	}
	switch strings.ToLower(strings.TrimSpace(target)) {
	case "", "generic", "claude", "cursor":
		return indentJSON(map[string]any{
			"mcpServers": map[string]any{
				"option-berth": map[string]any{"command": binaryPath, "args": args},
			},
		})
	case "codex":
		var b strings.Builder
		b.WriteString("[mcp_servers.option_berth]\n")
		b.WriteString("command = ")
		quote, _ := json.Marshal(binaryPath)
		b.Write(quote)
		b.WriteString("\nargs = ")
		argJSON, _ := json.Marshal(args)
		b.Write(argJSON)
		b.WriteString("\nenv_vars = ")
		envJSON, _ := json.Marshal([]string{"BERTH_HOME", "BERTH_KERNEL_SOCKET"})
		b.Write(envJSON)
		b.WriteByte('\n')
		return b.String(), nil
	default:
		return "", fmt.Errorf("unknown config target %q", target)
	}
}

func indentJSON(v any) (string, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		return "", err
	}
	return buf.String(), nil
}
