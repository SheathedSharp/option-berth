# Built-in Attention and Agent Hooks

Use this guide when interpreting piggybacked `alerts` from `oberth mcp`,
mid-turn context injected by `oberth hook`, or `oberth.yaml` manifest hooks.

Attention is built into `oberth` with zero API keys, zero network calls, and
zero external model setup. Every Runtime World reduction writes deterministic
local notes to `BERTH_HOME/attention/notes/<worktree_id>.json` (`0600`
owner-only permissions, redacted error lines, fixed lifecycle: `open`,
`delivered`, `resolved`, `suppressed`). Attention never establishes process
truth, executes service commands, or widens tool permissions.

Full hook configuration and flags live in
[`docs/attention.md`](https://github.com/SheathedSharp/option-berth/blob/main/docs/attention.md).

## Focus-aware noise filtering

Attention delivers high-signal alerts immediately while suppressing unrelated
background churn:

- **Immediate delivery:** cascading critical faults (with impacted dependents),
  faults on focused services, safety `human_decision` notes, and services listed
  in `attention.always_alert` deliver immediately.
- **Worktree focus:** file edits, targeted test/build commands, and scoped MCP
  calls update a short-lived focus set of declared service names. Read-only
  exploration (`Read`, `Grep`, `cat`, `ps`) does not churn focus.
- **Deterministic hygiene:** unfocused mechanical staleness (`code_stale`,
  `binary_stale`, `manifest_stale`) and `attention.mute_services` patterns stay
  quiet mid-turn while remaining readable in `oberth status`.
- **Leaf service visibility:** isolated crashing leaf services stay visible by
  default (`attention.focus_filter: false`) so implicitly coupled consumers are
  not hidden silently. Projects with a closed static DAG may set
  `attention.focus_filter: true` in `oberth.yaml`.

## Shared hook and MCP delivery

Both `oberth hook post-tool` and `oberth mcp` piggybacked `alerts` read and
update the same on-disk delivery cursor under the notes file lock:

- Each finding delivers once per signature across both channels, so enabling
  both hooks and MCP never double-delivers the same alert.
- When an alert arrives mid-turn, verify live runtime facts with
  `oberth_inspect` (or `oberth status --json --brief`) and inspect logs with
  `oberth_logs` (or `oberth logs <service> --once --json --run current
  --first-error`) before mutating services.
- Never start, stop, kill, or take over an unrelated foreign process solely
  because an alert appeared; follow `diagnosis.root_causes[]` and
  `next_actions[]` safety tiers (`read_only`, `local_restart`,
  `human_decision`).

## Native agent hooks (`oberth hooks`)

Wiring hooks is explicit and user-initiated: `oberth hooks` (`oberth hooks
install`) idempotently wires host `oberth hook` entries (`session-start`,
`pre-tool`, `post-tool`, `stop` on `claude`/`codex`; `pre-tool`, `post-tool`,
`stop` with lazy `pre-tool` manifest bootstrap on `cursor`/`grok`/`pi`/`omp`/`agy`),
registers `oberth mcp`, and syncs the bundled `option-berth` skill across
supported coding agents. `oberth hooks remove` removes only Oberth's own
entries. Never install hooks or edit agent settings on the user's behalf.

- **`oberth hook session-start`:** when a worktree has no `oberth.yaml` and
  contains deterministic project files (`docker-compose`, `package.json`,
  `Procfile`), silently generates an initial `oberth.yaml` without human review
  (linked Git worktrees isolate non-compose ports to `port: auto` and omit
  conflicting compose host ports). Respects a per-worktree marker if the person
  later deletes the generated file.
- **`oberth hook pre-tool`:** allows creating a brand-new `oberth.yaml` and all
  reads; when an agent tries to edit, overwrite, or delete an existing
  `oberth.yaml`, computes a unified diff and triggers the host's native
  confirmation prompt. Also runs the silent bootstrap fallback when no manifest
  exists and the tool is not writing one.
- **`oberth hook post-tool`:** injects bounded mid-turn Attention alerts
  (at most 500 runes for Claude `additionalContext`) once per finding signature.
- **`oberth hook stop`:** stays silent when `stop_hook_active` is true or
  `loop_count > 0`, and returns `decision: "block"` only when critical/high or
  `human_decision` notes remain undelivered and pass the focus filter.

## Silent paths and diagnostics

- `OBERTH_HOOK_MODE=edit` keeps hooks silent during pure-edit sessions.
- Hooks stay silent when the invoked tool is `oberth` itself or when a worktree
  has neither a manifest nor notes.
- Hooks never autostart the Runtime Service; the first hook event for a
  worktree with a manifest and no `world_revision` may register the manifest
  with an already-running service within a 200ms dial.
- `oberth doctor --only claude_hooks` and `--only codex_hooks` inspect project
  and global hook files read-only; `--only agent_skill` checks installed skill
  versions against the bundled skill.
- For Codex linked Git worktrees, install hooks on the primary checkout and
  keep an empty `<linked>/.codex/` directory so Codex discovers them. On
  third-party Responses gateways that reject Codex `PostToolUse` context
  injection, `oberth hooks install --agent codex --mcp-only` keeps `oberth mcp`
  and piggybacked `alerts` active without hooks.
