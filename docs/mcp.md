# MCP: built-in stdio server (v5)

English | [中文](mcp.zh.md)

`oberth mcp` is the Model Context Protocol entry point for Option-Berth v5. It exposes a fixed **three-primitive** transactional surface (`berth_sense`, `berth_apply`, `berth_verify`) whose total `tools/list` schema stays under **1.5 KB**. Every call routes through the single-writer Berth Kernel (or falls back transparently to in-process execution when `BERTH_NO_KERNEL=1` or inside a sandbox).

Operating rules for agents stay in the `<1.5 KB` [bundled skill](../skills/option-berth/SKILL.md). For cross-worktree physical blast-radius protection and `oberth.yaml` edit confirmation, use [agent hooks](attention.md#agent-hooks). Tool schemas are checked in at [engine/docs/schema/mcp.schema.json](../engine/docs/schema/mcp.schema.json).

## MCP vs CLI: when to use each

Both surfaces share the same `BerthGraph` compiler, CoW state engine, and Berth Kernel:

| Task | Interface | Reason |
| --- | --- | --- |
| Agent daily loop: observe topology/errors, start/fork/restart/checkpoint/reset/stop, verify | **MCP** (`berth_sense`, `berth_apply`, `berth_verify`) | Under 1.5 KB tool catalog, inlined `first_error`, `since_revision` fast-path, zero shell quoting |
| Human terminal workflows, live SSE stream, logs, hooks setup | **CLI** (`oberth sense`, `oberth up`, `oberth watch`, `oberth logs`, `oberth hooks`) | Built for terminal inspection and interactive control |
| Explicit CoW state branching, kernel lifecycle, diagnostics | **CLI** (`oberth state`, `oberth kernel`, `oberth doctor`) | Keeps the agent MCP surface minimal and transactional |

## Entrypoint and flags

Stdio transport only: **newline-delimited JSON-RPC on stdout**; diagnostics go to **stderr** only.

```sh
oberth mcp [--worktree <path>] [--read-only]
oberth mcp config --target <generic|claude|codex|cursor> [--worktree <path>] [--read-only]
```

| Flag | Effect |
| --- | --- |
| `--worktree <path>` | Pins a default checkout root when a tool call omits `worktree` (absolute path). |
| `--read-only` | Registers only `berth_sense` and `berth_verify`; `berth_apply` is hidden and refused. |

## Tools

| Tool | Role | Key options | Annotation hints |
| --- | --- | --- | --- |
| `berth_sense` | Zero-config topology, live/crashed nodes with inlined `first_error`, `port_conflicts`, `state_units`, and `coverage` | `worktree` (absolute path or unique basename/slug/branch/`wt_*`), `all=true` (lists all worktrees), `since_revision` (skips unchanged payloads) | readOnly, idempotent, not destructive |
| `berth_apply` | Transactional berth lifecycle with automatic port remapping, Compose virtualization, CoW state & tracked-SQLite shielding, and `*.localhost` proxy routing | `action` (`up`, `fork`, `restart`, `checkpoint`, `reset`, `down`), `only`, `borrow_deps`, `parent`, `ephemeral`, `checkpoint`, `build`, `force`, `wait`, `name`/`cmd`/`port` | not readOnly, idempotent |
| `berth_verify` | Single-shot proof before finishing | `urls`, `http_path`, `check_git_clean`, `check_siblings` | readOnly, idempotent, not destructive |

## Resources

| URI | Content |
| --- | --- |
| `berth://worktrees` | All Git worktrees and active berths (JSON). |
| `berth://berth/state` | Canonical `BerthState` JSON for the active/pinned worktree (`?worktree=<path>` template supported). |

## Worktree resolution (fail-closed)

1. Explicit `worktree` argument (absolute path or unique selector matched against known worktrees).
2. Server pin from `oberth mcp --worktree`.
3. Exactly one path from the client's `roots/list`.
4. Process current working directory when `roots/list` is empty.

## Client setup

| Step | Command |
| --- | --- |
| Install 3-event hooks (`PreToolUse`/`PostToolUse`/`Stop`) + MCP + bundled skill | `oberth hooks install --agent detected --global` |
| Review MCP snippet only | `oberth mcp config --target claude` (or `codex`, `cursor`, `generic`) |

```toml
[mcp_servers.option_berth]
command = "oberth"
args = ["mcp"]
env_vars = ["BERTH_HOME", "BERTH_KERNEL_SOCKET"]
```
