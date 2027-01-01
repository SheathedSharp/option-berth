# MCP: built-in stdio server

English | [中文](mcp.zh.md)

`oberth mcp` is the Model Context Protocol entry point for coding agents. It exposes the same **worktree → manifest → service → run → runtime facts** chain as `oberth --json` and the CLI facts commands: one reduced world, one revision, no second cache of runtime state. The server keeps a fixed **five-tool** surface (`tools/list` is O(1)); it does not grow tool catalogs, prompts, or ad-hoc shells.

Operating rules for agents (when to inspect before mutating, manifest boundaries, and built-in Attention behavior) stay in the [bundled skill](../skills/option-berth/SKILL.md) and [manifest contract](cli/declaration.md); MCP carries facts and bounded mutations only. For passive Attention delivery, read-only onboarding advice, and manifest diff confirmation in the host session, use [agent hooks](attention.md#agent-hooks). Tool names, input shapes, and annotation hints are also summarized in the generated schema at [engine/docs/schema/mcp.schema.json](../engine/docs/schema/mcp.schema.json).

## MCP vs CLI: when to use each

Both surfaces read and mutate the same Runtime World. Pick the surface by task, not by preference:

| Task | Interface | Reason |
| --- | --- | --- |
| Coding agent daily loop: inspect state, read first error, start/restart/stop services | **MCP** (`oberth_inspect`, `oberth_logs`, `oberth_up`, `oberth_restart`, `oberth_down`) | Compact delta projections (`detail=delta`, `since_revision`), O(1) tool schema, no shell quoting, and shared Attention alerts |
| Human terminal workflows, color tables, live log/event following, interactive TUI setup | **CLI** (`oberth status`, `oberth logs -f`, `oberth hooks`) | Built for terminal reading and guided interactive confirmation |
| Manifest drafting, state branches, diagnostics, hooks, runtime host control | **CLI** (`init`, `state`, `doctor`, `hooks`, `runtime`, `config`, `feedback`) | Intentionally kept off the 5-tool MCP surface so the tool catalog stays fixed |
| Unmanaged port takeover (`--replace`) and ad-hoc process control (`start`, `kill`) | **CLI** (`oberth up --replace`, `oberth start`, `oberth kill`) | Keeps MCP `oberth_up` non-destructive (`destructiveHint: false`) |
| Agents running without MCP enabled, or CI/orchestrator shell hooks | **CLI `--json`** (`oberth status --json --brief`, `oberth up --wait --json`) | Identical Runtime World facts and error codes over plain stdout |

## Entrypoint and flags

Stdio transport only: **newline-delimited JSON-RPC on stdout**; diagnostics and internal errors go to **stderr** only (stdout never mixes human text with RPC).

```sh
oberth mcp [--worktree <path>] [--read-only]
oberth mcp --print-config[=generic|claude|codex|cursor] [--worktree <path>] [--read-only]
```

| Flag | Effect |
| --- | --- |
| `--worktree <path>` | Pins a default checkout root when a tool call omits `worktree` (absolute path). |
| `--read-only` | Registers only `oberth_inspect` and `oberth_logs`; mutation tools are not listed and calls are refused. |
| `--print-config` | Prints a reviewable client snippet and exits. Targets: `generic`, `claude`, `codex`, `cursor` (default `generic` when the flag is present with no value). Does not modify disk. |

To install hooks, MCP registration, and the bundled skill for supported agents in one step, use `oberth hooks` ([agent hooks](attention.md#agent-hooks)). To register MCP without hooks on Codex, use `oberth hooks install --agent codex --mcp-only`.

## Tools

| Tool | Role | `detail` / `since_revision` | Annotation hints |
| --- | --- | --- | --- |
| `oberth_inspect` | Runtime world, diagnosis, worktree list, or manifestless live facts | `scope`: `worktree` (default) or `worktrees` (merges read-only `git worktree list` with the ledger and external containers). `worktree` accepts an absolute path or a unique basename, branch, group, or `wt_*` identity. `detail`: `compact` (default), `delta`, or `full`. `since_revision`: skip payload when world revision unchanged; with `detail=delta`, defaults to the session baseline for `changed_services`. Always attaches read-only `external_containers` (running and exited), `port_conflicts`, and `compose_hazards` when a Compose project is present, folding exited containers and port conflicts into `health` and `diagnosis`; directories without `oberth.yaml` return live reality instead of failing with `not_found`. | readOnly, idempotent, not destructive, closed world |
| `oberth_logs` | Bounded log read for one service or worktree Compose container | `mode`: `first_error` (default) or `tail`; `run`: `current`, `previous`, or a `run_id`. When no managed run matches `service` (with `run=current`), falls back read-only to a matching Compose container belonging to this worktree (`source: "docker:<name>"`). | readOnly, idempotent, not destructive, closed world |
| `oberth_up` | Start declared services | Use `blueprint=true` for the [bound revision](cli/declaration.md#oberth-blueprint). Secret references use the MCP process environment. Defaults match `oberth up` (`wait` default true, `wait_timeout`, `no_deps`, `allow_outside_home`). Intentionally omits `--replace` so `oberth_up` stays non-destructive; use CLI `oberth up --replace` after inspecting `port_holder`. | not readOnly, not destructive, idempotent, closed world |
| `oberth_restart` | Restart services or one run | `services`, `all`, or `run_id` (mutually exclusive combinations enforced). | not readOnly, **destructive**, not idempotent, closed world |
| `oberth_down` | Stop all services for a worktree | `worktree` or `identity` (mutually exclusive). | not readOnly, **destructive**, idempotent, closed world |

Successful tool results use structured JSON in `structuredContent` (and a compact text mirror). Errors use the same `error.code` / `message` / `hint` vocabulary as CLI `--json` where applicable.

`oberth_inspect` reports the same binding comparison as the [CLI](cli/json.md) in `services[].blueprint`. A ready service can still report `blueprint_stale` or `blueprint_unknown`. Check `oberth blueprint show --json` before acting. For runs without a service row, check `blueprint_runs` by `run_id`. `blueprint_unobserved` means the binding matches but readiness is unconfirmed. A generation change alone updates `revision` and marks the service in `detail=delta`.

## Resources

Read-only MCP resources (with change notifications) are limited to:

| URI | Content |
| --- | --- |
| `oberth://worktrees` | Known worktree rows (JSON). |
| `oberth://worktree/{identity}/world` | Full `oberth.runtime.world/v1` JSON for one stable identity. |

There is no MCP resource for Attention notes; open-note counts and piggybacked alerts come from live note documents on inspect and mutation tools (see below).

## Progress and piggybacked alerts

When the client supplies a `progressToken` on `tools/call`, `oberth_up` and `oberth_restart` emit `notifications/progress` ticks for long readiness waits. Without a token, no progress notifications are sent.

After each successful `oberth_inspect`, `oberth_logs`, `oberth_up`, `oberth_restart`, or `oberth_down`, the result may include an `alerts` array: compact built-in Attention rows piggybacked from the same live local notes file that `oberth status` and hooks read. Alerts are deduplicated by finding signature (not world revision) and share their delivery cursor on disk with `PostToolUse` hooks, so enabling both hooks and MCP does not double-deliver the same note. Unfocused mechanical staleness and `attention.mute_services` patterns stay quiet mid-turn, while cascading critical faults, focused faults, `attention.always_alert` services, and safety `human_decision` notes deliver immediately. Alerts inform the agent; they do not approve mutations or bypass manifest diff confirmation.

## Worktree resolution (fail-closed)

Every tool that needs a checkout resolves it in this order:

1. Explicit `worktree` argument on the tool call.
2. Server pin from `oberth mcp --worktree`.
3. Exactly one path from the client's `roots/list` (file URIs).
4. Ancestor walk from the server process current directory for `oberth.yaml` or `.oberth.yaml` — **only when `roots/list` is empty**, and never stopping at `$HOME` or `/`.

If multiple MCP roots are present and no explicit `worktree` is passed, the server returns `invalid_params` (ambiguous). Use `oberth_inspect` with `scope=worktrees` to list known checkouts.

## Client setup

| Step | Command |
| --- | --- |
| Install hooks + MCP + bundled skill for detected agents | `oberth hooks` |
| Review snippet only | `oberth mcp --print-config=claude` (or `codex`, `cursor`, `generic`) |
| Codex MCP without hooks | `oberth hooks install --mcp-only --agent codex` |

Codex launcher snippets from `--print-config=codex` (and `oberth hooks`) must pass through runtime service discovery:

```toml
[mcp_servers.option_berth]
command = "oberth"
args = ["mcp"]
env_vars = ["BERTH_HOME", "BERTH_RUNTIME_SERVICE_SOCKET"]
```

Add `--worktree` with an **absolute** path to `args` when pinning a checkout. The doctor check `mcp_config` validates these files (see below).

## Client boundaries

- **Claude Code Tool Search:** With MCP, all five tools work best when directly callable on the first turn. Claude Code's deferred tool search can hide MCP tools until discovered; set `ENABLE_TOOL_SEARCH=false` if you want all five tools immediately available without deferred discovery.
- **Codex hooks on third-party Responses gateways:** `oberth mcp` works cleanly over stdio on Codex and carries piggybacked Attention alerts without hooks. Some third-party OpenAI-compatible Responses gateways reject Codex's `PostToolUse` hook `additionalContext` with HTTP 400 (`code: 11148`, mismatched tool call/result records). On such gateways, run `oberth hooks install --agent codex --mcp-only` to keep `oberth mcp` active without installing hooks.

MCP does not replace provider login, permissions, or native hook delivery; it does not write manifests, install skills, or maintain a second worktree ledger.

## Doctor `mcp_config`

For a project directory with `oberth.yaml`, `oberth doctor --only mcp_config` inspects project MCP config (`.mcp.json`, `.cursor/mcp.json`, `.codex/config.toml`) and, when the project has no oberth registration, falls back to user-global Claude/Cursor/Codex files. It reports `ok` when an `oberth mcp` launcher is present and well-formed, `warn` on JSON/TOML, missing `mcp` subcommand, missing `env_vars`, or `--worktree` path problems, and `skip` when no MCP file registers oberth (CLI-only use remains valid). Fixes point at `oberth hooks` or `oberth mcp --print-config`.

```sh
oberth doctor --only mcp_config
```
