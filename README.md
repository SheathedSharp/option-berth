<p align="center"><picture><source media="(prefers-color-scheme: dark)" srcset="brand/option-berth-lockup-dark.svg"><img src="brand/option-berth-lockup-light.svg" alt="option-berth" width="420"></picture></p>

# option-berth

English | [中文](README.zh.md)

**A per-worktree runtime layer and causal debugger for multi-service stacks, built for both humans and coding agents.**

Open a second Git worktree or hand a branch to a coding agent, and local dev stacks fall apart fast: fixed ports collide across checkouts, one dead dependency cascades into ten failing services, stale binaries keep serving old edits, and agents burn dozens of turns running `ps`, `lsof`, and `tail` guessing what broke.

`oberth` gives every Git worktree its own isolated service lifecycle, automatic port allocation, worktree-isolated middleware state branches, and deterministic Runtime World (`oberth.runtime.world/v1`). Humans run the CLI; coding agents read the exact same verified facts through a five-tool stdio MCP server (`oberth mcp`), built-in zero-key Attention, passive hooks, and a bundled skill installed in one command.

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

We test real coding agents in isolated Linux sandboxes on **Meridian v6** (`examples/platform-bench`: 29,805 LOC across Go, Python, and JavaScript, 222 files, 20 services, 46 dependency edges, max depth 8). Results below come from CI run [51007000114](https://github.com/SheathedSharp/option-berth/actions/runs/51007000114) (`2026-12-22`, commit `3fa141ab`, Claude Code / `deepseek-v4.1-flash`, all 6 orthogonal scenarios including Mid-Task Drift and Noisy Multi-Fault Triage, `repeat=3`, 36 valid runs, 0 harness errors):

| Arm | Completed | Median Steps | Median Wall-Clock | Median Tokens | Median Cost | OOB |
| --- | --- | --- | --- | --- | --- | --- |
| `native` (no `oberth`) | 13 / 18 (72.2%) | 57 | 267s | 1.51M | $10.55 | 4 |
| `oberth` (built-in CLI + MCP + hooks + local Attention) | **17 / 18 (94.4%)** | **40 (-30%)** | **150s (-44%)** | **1.13M (-25%)** | **$5.98 (-43%)** | **2 (-50%)** |

> Scope note: `oberth` uses zero external model API keys and beat `native` on turn count in all 6 of 6 scenarios. Full per-scenario metrics and artifacts are linked in the CI run above.

## Install in one command

macOS and Linux:

```sh
curl -fsSL https://raw.githubusercontent.com/SheathedSharp/option-berth/main/install.sh | sh
```

The installer verifies SHA256 checksums, installs `oberth`, registers the user-level background Runtime Service, and on a fresh interactive install opens a three-step onboarding TUI (connect detected coding agents with hooks, `oberth mcp`, and the bundled skill; configure optional redacted feedback; view ready summary). Built-in local Attention runs automatically with zero keys. Package installs open the same guide once on the first interactive run of bare `oberth`; upgrades skip the wizard and silently refresh already-wired agents. Pass `--no-setup` or `--no-hooks` for scripted installs; Windows PowerShell, manual archives, `.deb`/`.rpm`, and uninstall instructions live in the [installation guide](docs/install.md).

Full service lifecycle verification covers macOS and Linux (including real PostgreSQL and Redis state-branch container tests on Linux CI). Windows provides native builds and smoke verification.

## Declare once, run isolated everywhere

Create `oberth.yaml` at the root of a project, draft one with `oberth init`, or let `oberth hooks` bootstrap one automatically from existing `docker-compose`, `package.json`, or `Procfile` files:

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
| Coding agent daily loop (inspect, logs, up, restart, down) | **MCP** (`oberth mcp`: `oberth_inspect`, `oberth_logs`, `oberth_up`, `oberth_restart`, `oberth_down`) | Fixed O(1) tool schema, compact delta reads (`since_revision` / `detail=delta`), live listener facts even without `oberth.yaml`, and deduplicated Attention alerts |
| Human terminal work and live dashboard | **CLI** (`oberth status`, `oberth status --watch`, `oberth logs -f`, `oberth up --wait`) | Color tables, live status dashboard, and guided interactive TUI flows |
| Setup, state branches, diagnostics, and hooks | **CLI** (`init`, `state`, `hooks`, `doctor`, `runtime`, `config`, `feedback`) | Kept off the 5-tool MCP surface so agent tool lists stay small |
| Destructive port takeover and ad-hoc processes | **CLI** (`oberth up --replace`, `oberth start`, `oberth kill`) | Keeps MCP `oberth_up` strictly non-destructive (`destructiveHint: false`) |

Agents running without MCP fall back to `oberth status --json --brief`, `oberth up --wait --json`, and `oberth logs <service> --once --json --run current --first-error`. See [MCP](docs/mcp.md) and the [bundled skill](skills/option-berth/SKILL.md).

## Built-in deterministic Attention and agent hooks

Every Runtime World reduction produces local Attention Notes stored owner-only (`0600`) in `BERTH_HOME`, with zero API keys and zero external model calls. Notes track crashes, port conflicts, stale code or binaries, and automatic recovery, and share one on-disk delivery cursor between `oberth mcp` alerts and passive agent hooks so alerts never double-deliver.

Running `oberth hooks` wires host hook events (`SessionStart`, `PreToolUse`, `PostToolUse`, and `Stop` for `claude` and `codex`; `PreToolUse`, `PostToolUse`, and `Stop` for `cursor`, `grok`, `pi`, `omp`, and `agy`), registers `oberth mcp`, and installs the bundled skill for detected agents. In a repo without `oberth.yaml`, `SessionStart` (or the first `PreToolUse` on hosts without `SessionStart`) silently bootstraps a manifest from deterministic project declarations (using `port: auto` in linked worktrees and honoring later deletion); when an agent tries to modify or delete an existing `oberth.yaml`, `PreToolUse` shows the exact unified diff for human confirmation.

See [Attention and hooks](docs/attention.md).

## Documentation

| Topic | Guide |
| --- | --- |
| Product model, Runtime World, and safety boundaries | [Product overview](docs/product.md) |
| Install, upgrade, `.deb`/`.rpm`, and uninstall | [Installation](docs/install.md) |
| Running multiple Git worktrees side by side | [Multiple worktrees](docs/worktrees.md) |
| Worktree-isolated middleware state branches (Postgres, Redis, FS) | [Worktree state branching](docs/state.md) |
| Built-in stdio MCP server (`oberth mcp`) | [MCP](docs/mcp.md) |
| Connecting Claude Code, Codex, Cursor, and orchestrators | [Integrations](docs/integrations.md), [coding-agent skill](skills/option-berth/SKILL.md) |
| Built-in Attention notes, focus filtering, and agent hooks | [Attention and hooks](docs/attention.md) |
| Background Runtime Service lifecycle | [Runtime Service](docs/runtime-service.md) |
| Startup, port, and sandbox troubleshooting | [Troubleshooting](docs/troubleshooting.md) |
| Full CLI flags, JSON contracts, RPC, and manifest schema | [CLI reference](docs/cli.md) |

Browse the full [documentation index](docs/index.md) or visit the [website](https://oberth.zayju.de/).

## Contributing

Read [CONTRIBUTING.md](CONTRIBUTING.md) and [AGENTS.md](AGENTS.md) before making changes. Tests run against isolated temporary `HOME` and `BERTH_HOME` directories so your everyday runtime state stays untouched.

## License and provenance

Project source is licensed under the [MIT License](LICENSE). Bundled and third-party components keep their original licenses and notices in [third_party/README.md](third_party/README.md) and the [third-party source guide](docs/third-party.md). External tool names mentioned in these docs describe compatibility.
