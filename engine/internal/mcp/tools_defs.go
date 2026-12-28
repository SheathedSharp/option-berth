package mcp

import "encoding/json"

// Compact JSON schemas keep `tools/list` strictly under 1,500 bytes total.
var (
	schemaSense  = json.RawMessage(`{"type":"object","properties":{"worktree":{"type":"string"},"all":{"type":"boolean"},"since_revision":{"type":"string"}}}`)
	schemaApply  = json.RawMessage(`{"type":"object","properties":{"action":{"type":"string","enum":["up","fork","restart","checkpoint","reset","down"]},"worktree":{"type":"string"},"only":{"type":"array","items":{"type":"string"}},"borrow_deps":{"type":"boolean"},"parent":{"type":"string"},"ephemeral":{"type":"boolean"},"checkpoint":{"type":"string"},"build":{"type":"boolean"},"force":{"type":"boolean"},"wait":{"type":"boolean"},"name":{"type":"string"},"cmd":{"type":"string"},"port":{"type":"integer"}},"required":["action"]}`)
	schemaVerify = json.RawMessage(`{"type":"object","properties":{"worktree":{"type":"string"},"urls":{"type":"array","items":{"type":"string"}},"http_path":{"type":"string"},"check_git_clean":{"type":"boolean"},"check_siblings":{"type":"boolean"}}}`)
)

func roTools() []Tool {
	t := boolHint(true)
	f := boolHint(false)
	return []Tool{
		{
			Name:        "berth_sense",
			Description: "Observe worktree nodes, first_error, port conflicts, CoW state; all=true lists worktrees.",
			InputSchema: schemaSense,
			Annotations: ToolAnnotations{ReadOnlyHint: t, IdempotentHint: t, DestructiveHint: f},
		},
		{
			Name:        "berth_verify",
			Description: "Verify HTTP/TCP probes, node errors, git cleanliness, siblings.",
			InputSchema: schemaVerify,
			Annotations: ToolAnnotations{ReadOnlyHint: t, IdempotentHint: t, DestructiveHint: f},
		},
	}
}

func allTools() []Tool {
	t := boolHint(true)
	f := boolHint(false)
	ro := roTools()
	return []Tool{
		ro[0],
		{
			Name:        "berth_apply",
			Description: "Run up/fork/restart/checkpoint/reset/down (port remap, CoW state, borrow_deps).",
			InputSchema: schemaApply,
			Annotations: ToolAnnotations{ReadOnlyHint: f, IdempotentHint: t},
		},
		ro[1],
	}
}

func listToolsResult(readOnly bool) ListToolsResult {
	if readOnly {
		return ListToolsResult{Tools: roTools()}
	}
	return ListToolsResult{Tools: allTools()}
}
