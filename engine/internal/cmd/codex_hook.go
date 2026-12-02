package cmd

// Codex's native hook envelope is wire compatible with Claude Code's: the same
// hook_event_name/session_id/cwd stdin and the same hookSpecificOutput,
// decision and reason stdout fields. Two things are Codex's own vocabulary:
// it has no StopFailure (an interrupted turn arrives as Interrupt) and it reads
// project hooks from .codex/hooks.json. Everything else is shared with
// claude-hook; this file only states the differences.

import (
	"github.com/sheathedsharp/option-berth/engine/internal/claudehook"

	"github.com/spf13/cobra"
)

var codexNativeHook = nativeHookSpec{
	Verb: "codex-hook", Observer: "codex-observe", Provider: "codex", Label: "Codex",
	EditEnv: "OBERTH_CODEX_TASK_MODE",
	Events: []nativeHookEvent{
		{Name: "UserPromptSubmit", FailClosed: true},
		{Name: "PostToolUse"},
		{Name: "Stop"},
		{Name: "Interrupt"},
		{Name: "SessionEnd"},
	},
}

func addCodexHooks(parent *cobra.Command) { addNativeHooks(parent, codexNativeHook) }

func codexAdapter(root string) claudehook.Adapter { return nativeHookAdapter(root, codexNativeHook) }
