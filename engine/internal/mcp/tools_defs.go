package mcp

import "encoding/json"

// Tool schemas are inlined as compact JSON to keep tools/list small.
var (
	schemaInspect = json.RawMessage(`{"type":"object","additionalProperties":false,"properties":{"scope":{"type":"string","enum":["worktree","worktrees"]},"worktree":{"type":"string"},"services":{"type":"array","items":{"type":"string"}},"detail":{"type":"string","enum":["compact","delta","full"]},"since_revision":{"type":"string"},"gone":{"type":"boolean"}}}`)
	schemaLogs    = json.RawMessage(`{"type":"object","additionalProperties":false,"properties":{"service":{"type":"string"},"worktree":{"type":"string"},"run":{"type":"string","description":"current (default), previous, or run_id"},"mode":{"type":"string","enum":["first_error","tail"]},"lines":{"type":"integer"},"max_bytes":{"type":"integer"}},"required":["service"]}`)
	schemaUp      = json.RawMessage(`{"type":"object","additionalProperties":false,"properties":{"worktree":{"type":"string"},"services":{"type":"array","items":{"type":"string"}},"no_deps":{"type":"boolean"},"blueprint":{"type":"boolean","description":"Use the revision bound to this checkout; never fall back to a manifest."},"wait":{"type":"boolean"},"wait_timeout":{"type":"string"},"allow_outside_home":{"type":"boolean"}}}`)
	schemaRestart = json.RawMessage(`{"type":"object","additionalProperties":false,"properties":{"worktree":{"type":"string"},"services":{"type":"array","items":{"type":"string"}},"all":{"type":"boolean"},"run_id":{"type":"string"},"force":{"type":"boolean"},"wait":{"type":"boolean"},"wait_timeout":{"type":"string"},"allow_outside_home":{"type":"boolean"}}}`)
	schemaDown    = json.RawMessage(`{"type":"object","additionalProperties":false,"properties":{"worktree":{"type":"string"},"identity":{"type":"string"},"force":{"type":"boolean"}}}`)
)

func roTools() []Tool {
	t := boolHint(true)
	f := boolHint(false)
	return []Tool{
		{
			Name: "oberth_inspect", Description: "Inspect runtime world (services, external_containers, port_conflicts, compose_hazards, diagnosis); scope='worktrees' lists checkouts.",
			InputSchema: schemaInspect,
			Annotations: ToolAnnotations{Title: "Inspect", ReadOnlyHint: t, DestructiveHint: f, IdempotentHint: t, OpenWorldHint: f},
		},
		{
			Name: "oberth_logs", Description: "Read bounded service logs (default mode='first_error', or 'tail').",
			InputSchema: schemaLogs,
			Annotations: ToolAnnotations{Title: "Logs", ReadOnlyHint: t, DestructiveHint: f, IdempotentHint: t, OpenWorldHint: f},
		},
	}
}

func allTools() []Tool {
	t := boolHint(true)
	f := boolHint(false)
	tools := roTools()
	tools = append(tools,
		Tool{
			Name: "oberth_up", Description: "Start declared services and wait for readiness (default wait=true).",
			InputSchema: schemaUp,
			Annotations: ToolAnnotations{Title: "Up", ReadOnlyHint: f, DestructiveHint: f, IdempotentHint: t, OpenWorldHint: f},
		},
		Tool{
			Name: "oberth_restart", Description: "Restart specific manifest services, all=true, or one run_id (mutually exclusive). Blueprint runs cannot be replayed by run_id. Check the binding first.",
			InputSchema: schemaRestart,
			Annotations: ToolAnnotations{Title: "Restart", ReadOnlyHint: f, DestructiveHint: t, IdempotentHint: f, OpenWorldHint: f},
		},
		Tool{
			Name: "oberth_down", Description: "Stop all running services for a worktree (or identity).",
			InputSchema: schemaDown,
			Annotations: ToolAnnotations{Title: "Down", ReadOnlyHint: f, DestructiveHint: t, IdempotentHint: t, OpenWorldHint: f},
		},
	)
	return tools
}

func listToolsResult(readOnly bool) ListToolsResult {
	if readOnly {
		return ListToolsResult{Tools: roTools()}
	}
	return ListToolsResult{Tools: allTools()}
}
