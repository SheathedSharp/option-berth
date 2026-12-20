<p align="center"><picture><source media="(prefers-color-scheme: dark)" srcset="brand/option-berth-lockup-dark.svg"><img src="brand/option-berth-lockup-light.svg" alt="option-berth" width="420"></picture></p>

# option-berth

English | [中文](README.zh.md)

**A per-worktree runtime layer and causal debugger for multi-service stacks, built for both humans and coding agents.**

Open a second Git worktree or hand a branch to a coding agent, and local dev stacks fall apart fast: fixed ports collide across checkouts, one dead dependency cascades into ten failing services, stale binaries keep serving old edits, and agents burn dozens of turns running `ps`, `lsof`, and `tail` guessing what broke.

`oberth` gives every Git worktree its own isolated service lifecycle, automatic port allocation, and deterministic Runtime World (`oberth.runtime.world/v1`). Humans run the CLI; coding agents read the exact same verified facts through a five-tool stdio MCP server (`oberth mcp`), passive hooks, and a bundled skill installed in one command.

## Before and after

```text
Without oberth (1 auth failure in a 20-service stack)
  edge-proxy  502  ->  web-store  502  ->  bff-store  502  ->  svc-orders  401
  + 3 parallel worktrees fighting over :8080 and :5432
  + Agent spends 35+ turns grepping logs, probing ports, and restarting downstream noise

With oberth (one read: `oberth runtime inspect --json` or MCP `oberth_inspect`)
  worktree   feat/checkout  (wt_8a4f2c1e, isolated ports + DB namespace)
  health     broken  ·  coverage: observable
  root_cause svc-identity (crash_loop, 3 exits in 10m)
             impacted: [svc-orders, bff-store, web-store, edge-proxy]
             first_error: "E_SIGNING_KEY_REVOKED: active key kid=k2 rejected"
  next       [read_only] oberth logs svc-identity --once --run current --first-error
```

## Measured on a 29.8K LOC, 20-service benchmark

We test real coding agents in isolated Linux sandboxes on **Meridian v6** (`examples/platform-bench`: 29,806 LOC across Go, Python, and JavaScript, 222 files, 20 services, 46 dependency edges, depth 8). Results below come from CI run [49736914169](https://github.com/SheathedSharp/option-berth/actions/runs/49736914169) (`2026-12-16`, Claude Code / `deepseek-v4.1-flash`, 5 clean comparable scenarios, `repeat=2`, 10 runs per arm, 0 out-of-bounds edits):

| Arm | Completed | Avg Score | Avg Steps | Avg Wall-Clock | Total Cost (10 runs) |
| --- | --- | --- | --- | --- | --- |
| `native` (no `oberth`) | 10 / 10 | 90.5 | 37.1 | 242.2s | $86.81 |
| `oberth` (CLI + bundled skill) | 10 / 10 | **99.0** | **21.0** (-43.4%) | 150.0s (-38.1%) | $28.21 (-67.5%) |
| `oberth-mcp` (5-tool stdio MCP) | 10 / 10 | 98.5 | 21.7 (-41.5%) | **115.3s (-52.4%)** | **$26.40 (-69.6%)** |

> Scope note: The 6th scenario (`plat-unannounced-mid-task-drift`) had a benchmark allowlist/judge defect in that run and is excluded from the 5-scenario summary above; the optional Attention model triage arms are re-evaluated separately after triage noise fixes land.

## Install in one command

macOS and Linux:

```sh
curl -fsSL https://raw.githubusercontent.com/SheathedSharp/option-berth/main/install.sh | sh
```

The installer verifies SHA256 checksums, installs `oberth`, registers the user-level background Runtime Service, and launches `oberth setup` — a unified four-step arrow-key TUI that wires detected coding agents (Claude Code, Codex, Cursor, Grok, Pi, OpenMP, Agy) with hooks, `oberth mcp`, and the bundled skill, optionally configures and live-tests Attention, and sets up redacted feedback (via `gh` or a coding-agent prompt). Re-run `oberth setup` anytime, or pass `--no-setup` / `--no-hooks` for scripted installs; Windows PowerShell, manual archives, `.deb`/`.rpm`, and uninstall instructions live in the [installation guide](docs/install.md).

Full service lifecycle verification covers macOS and Linux. Windows provides native builds and smoke verification.

## Declare once, run isolated everywhere

Create `oberth.yaml` at the root of a project (or draft one with `oberth init`):

```yaml
name: demo
services:
  - name: db
    cmd: postgres -D .data/${worktree} -p ${port}
    port: auto
    health:
      command: pg_isready -h 127.0.0.1 -p ${port}
  - name: api
    cmd: go run ./cmd/api
    port: auto
    depends_on: [db]
    env:
      DATABASE_URL: "postgres://127.0.0.1:${db.port}/app_${worktree}"
    health: /healthz
```

Four commands cover everyday development:

```sh
oberth up --wait          # Start in dependency order and wait for real readiness
oberth status             # Process, listener, health, code drift, and root causes
oberth logs api --once    # Scoped to the current run; add --first-error for the first failure
oberth down               # Stop this worktree's runs only and release auto ports
```

Want a zero-dependency walkthrough using only Python 3? Start with the [quick start](docs/quickstart.md).

## CLI for humans, 5-tool MCP for agents

Both interfaces read and mutate the same Runtime World (`worktree -> manifest -> service -> run -> runtime facts`), with clear ownership so neither duplicates the other:

| Job | Interface | Why |
| --- | --- | --- |
| Coding agent daily loop (inspect, logs, up, restart, down) | **MCP** (`oberth mcp`: `oberth_inspect`, `oberth_logs`, `oberth_up`, `oberth_restart`, `oberth_down`) | Fixed O(1) tool schema, compact delta reads (`since_revision` / `detail=delta`), smaller payloads, and deduplicated Attention alerts |
| Human terminal work and live dashboard | **CLI** (`oberth status`, `oberth status --watch`, `oberth logs -f`, `oberth up --wait`) | Color tables, live status dashboard, and guided interactive TUI flows |
| Setup, manifest drafting, diagnostics, and hooks | **CLI** (`setup`, `init`, `init-hooks`, `doctor`, `attn config`, `git`, `workplace`, `runtime`, `feedback`) | Kept off the 5-tool MCP surface so agent tool lists stay small |
| Destructive port takeover and ad-hoc processes | **CLI** (`oberth up --replace`, `oberth start`, `oberth kill`) | Keeps MCP `oberth_up` strictly non-destructive (`destructiveHint: false`) |

Agents running without MCP fall back to `oberth status --json --brief`, `oberth up --wait --json`, and `oberth logs <service> --once --json --run current --first-error`. See [MCP](docs/mcp.md) and the [bundled skill](skills/option-berth/SKILL.md).

## Two-layer Attention: deterministic first, model opt-in

- **Layer 1 (always on, zero keys, offline):** Every Runtime World reduction writes local Attention Notes (`oberth attn notes`) to `BERTH_HOME` with owner-only `0600` permissions. They track crashes, port conflicts, stale code/binaries, and recovery automatically.
- **Layer 2 (opt-in model triage):** Run `oberth attn config` to walk through the five-step interactive TUI (Provider, Model, Mode, Key, Verify) with a live connectivity probe before saving. Choose `strict`, `assist`, or `reconcile`; triage sends only a redacted causal summary (never source files, full logs, or secrets) and shares a single on-disk delivery cursor between hooks and MCP so alerts never double-deliver.

Review consent rules and privacy boundaries in the [Attention guide](docs/attention.md).

## Documentation

| Topic | Guide |
| --- | --- |
| Product model, Runtime World, and safety boundaries | [Product overview](docs/product.md) |
| Install, upgrade, `.deb`/`.rpm`, and uninstall | [Installation](docs/install.md) |
| Running multiple Git worktrees side by side | [Multiple worktrees](docs/worktrees.md) |
| Built-in stdio MCP server (`oberth mcp`) | [MCP](docs/mcp.md) |
| Connecting Claude Code, Codex, Cursor, and orchestrators | [Integrations](docs/integrations.md), [coding-agent skill](skills/option-berth/SKILL.md) |
| Attention notes, model triage, and hooks | [Attention](docs/attention.md) |
| Background Runtime Service lifecycle | [Runtime Service](docs/runtime-service.md) |
| Structured worktree handoffs | [Work records](docs/workplace.md) |
| Startup, port, and sandbox troubleshooting | [Troubleshooting](docs/troubleshooting.md) |
| Full CLI flags, JSON contracts, RPC, and manifest schema | [CLI reference](docs/cli.md) |

Browse the full [documentation index](docs/index.md) or visit the [website](https://oberth.zayju.de/).

## Contributing

Read [CONTRIBUTING.md](CONTRIBUTING.md) and [AGENTS.md](AGENTS.md) before making changes. Tests run against isolated temporary `HOME` and `BERTH_HOME` directories so your everyday runtime state stays untouched.

## License and provenance

Project source is licensed under the [MIT License](LICENSE). Bundled and third-party components keep their original licenses and notices in [third_party/README.md](third_party/README.md) and the [third-party source guide](docs/third-party.md). External tool names mentioned in these docs describe compatibility.
