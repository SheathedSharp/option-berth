# Built-in Attention and agent hooks

English | [中文](attention.zh.md)

Attention is built into `oberth` with zero API keys, zero network calls, and zero external model configuration. Every Runtime World reduction writes deterministic local notes on this machine, and passive coding-agent hooks deliver those notes, surface read-only onboarding advice when no `oberth.yaml` exists, and guard edits to existing `oberth.yaml` files with unified-diff confirmation. Attention never establishes process truth, runs a service command, fixes a service, or widens permissions.

## Deterministic local notes

Each Runtime World reduction updates a worktree's local notes file at `BERTH_HOME/attention/notes/<worktree_id>.json` with owner-only `0600` permissions, atomic renames, and a cross-process file lock. Hooks, `oberth mcp`, and the CLI all read the same persisted notes.

- **Fixed lifecycle:** each note moves through `open`, `delivered`, `resolved`, or `suppressed`, and resolves automatically once the worktree becomes healthy again.
- **Redacted at write time:** error lines and path strings are redacted locally before writing to disk.
- **Read surfaces:** `oberth status` shows open and resolved counts in the `help` strip, `oberth status --watch` raises an alert state when a critical note or failure is active, `oberth worktrees` reports `open_alerts` per checkout, and `oberth mcp` piggybacks undelivered alerts onto tool replies.

## Focus-aware noise filtering

Attention avoids interrupting an agent with unrelated background churn while keeping real failures visible:

- **Immediate delivery:** cascading critical faults (with impacted dependents), faults on services in the current worktree focus, safety `human_decision` notes, and services listed in `attention.always_alert` deliver immediately.
- **Worktree focus:** file edits, targeted test or build commands, and service-scoped MCP calls update a short-lived focus set of declared service names. Read-only exploration (`Read`, `Grep`, `cat`, `ps`) does not move focus.
- **Mechanical staleness suppression:** unfocused mechanical staleness (`code_stale`, `binary_stale`, `manifest_stale`) and patterns matching `attention.mute_services` are suppressed from mid-turn alerts while remaining visible in `oberth status`.
- **Leaf service visibility:** isolated leaf-service crashes stay visible by default (`attention.focus_filter: false`) so implicitly coupled queue, database, or webhook consumers are not hidden silently. Projects with a closed static dependency graph can set `attention.focus_filter: true` in `oberth.yaml` to restrict mid-turn alerts to focused services and their dependency overlap.

## Agent hooks

Supported coding agents (`claude`, `codex`, `cursor`, `grok`, `pi`, `omp`, `agy`) connect to `oberth` through `oberth hooks`. The command idempotently wires hook entries, registers the stdio MCP server (`oberth mcp`), and syncs the bundled `option-berth` skill.

Running bare `oberth hooks` in an interactive terminal opens a multi-select TUI checklist. Scripts and CI use explicit subcommands:

```sh
oberth hooks install --agent detected --global
oberth hooks install --agent claude --dir <worktree>
oberth hooks install --agent codex --dir <worktree> --binary oberth
oberth hooks status
oberth hooks remove --agent claude --global
```

Supported flags include `--dir <repo>`, `--global`, `--no-mcp`, `--mcp-only`, `--no-skill`, `--dry-run`, `--binary <cmd>`, and `--json`. Live symlinks at a skill directory are preserved, dangling symlinks are replaced, `hooks remove` deletes only directories carrying its managed marker, and unrelated user keys, hooks, and TOML comments stay intact.

The JSON hook entries written into `.claude/settings.json` (or `~/.claude/settings.json`) and `.codex/hooks.json` (or `~/.codex/hooks.json`) wire all four events (`SessionStart`, `PreToolUse`, `PostToolUse`, `Stop`) using `timeout: 5` on each entry (do not pass `--lease`). Hosts whose hook protocol does not expose `SessionStart` (`cursor`, `grok`, `pi`, `omp`, and `agy`) wire `PreToolUse`, `PostToolUse`, and `Stop`:

```json
{
  "hooks": {
    "SessionStart": [
      {
        "hooks": [
          {
            "type": "command",
            "command": "oberth hook session-start",
            "timeout": 5
          }
        ]
      }
    ],
    "PreToolUse": [
      {
        "hooks": [
          {
            "type": "command",
            "command": "oberth hook pre-tool",
            "timeout": 5
          }
        ]
      }
    ],
    "PostToolUse": [
      {
        "hooks": [
          {
            "type": "command",
            "command": "oberth hook post-tool",
            "timeout": 5
          }
        ]
      }
    ],
    "Stop": [
      {
        "hooks": [
          {
            "type": "command",
            "command": "oberth hook stop",
            "timeout": 5
          }
        ]
      }
    ]
  }
}
```

### What each hook event does

- **`oberth hook session-start` (read-only hazard notice):** strictly read-only and silent on ordinary repositories without `oberth.yaml` (avoiding onboarding noise on pure-coding or clean single-checkout sessions). It injects one terse read-only line pointing at `oberth_inspect` only when active/exited external Compose containers or static Compose collision hazards (such as fixed `container_name` or fixed host ports in a linked worktree) are present. Repositories with an existing `oberth.yaml` stay silent.
- **`oberth hook pre-tool` (manifest diff confirmation):** strictly read-only—it never writes `oberth.yaml` on disk. It allows creating a brand-new `oberth.yaml` and allows all read-only reads. When a coding agent attempts to edit, overwrite, or delete an existing `oberth.yaml`, it computes the unified diff and triggers the host's native confirmation prompt so a human reviews the exact change before disk writes happen.
- **`oberth hook post-tool` (mid-turn alerts)** reads the worktree's notes and emits host-formatted context (at most 500 runes for Claude `additionalContext`). Hooks and MCP `alerts` share a delivery record. Once either channel records delivery, unchanged content stays quiet for that occurrence. When a resolved fault recurs, it can alert again even in the same MCP session. A late receipt from the previous occurrence cannot silence the new one.
- **`oberth hook stop` (exit guard):** reads Stop JSON from stdin, stays silent when `stop_hook_active` is true or `loop_count > 0`, and returns `decision: "block"` with a bounded reason only when critical or high-severity notes or `human_decision` notes remain undelivered and pass the focus filter.

When `api` depends on `state:db`, either hook can report a database failure even while `api` still answers requests. A hook checks the affected services against the worktree manifest. Notes that do not fit in a brief remain eligible for the next hook or MCP call.

### Silent paths and diagnostics

- Set `OBERTH_HOOK_MODE=edit` for pure-edit sessions to keep hooks silent.
- `post-tool` and `stop` stay silent when the invoked tool is `oberth` itself or when the worktree has neither a manifest nor a notes file.
- Hooks never autostart the Runtime Service. On the first hook event for a worktree that has a manifest but no `world_revision` in its notes file yet, the hook may register the manifest with an already-running Runtime Service within a 200ms dial.
- `oberth doctor --only claude_hooks` and `oberth doctor --only codex_hooks` inspect project and global hook files and point missing setups at `oberth hooks install`.
- For Codex linked Git worktrees, install hooks on the primary checkout and keep an empty `<linked>/.codex/` directory so Codex discovers them. On third-party Responses gateways that reject Codex `PostToolUse` context injection, run `oberth hooks install --agent codex --mcp-only`.
