<p align="center"><picture><source media="(prefers-color-scheme: dark)" srcset="brand/option-berth-lockup-dark.svg"><img src="brand/option-berth-lockup-light.svg" alt="option-berth" width="420"></picture></p>

# option-berth

English | [中文](README.zh.md)

Running a multi-service stack on one laptop gets messy fast once you open a second Git branch or hand a worktree to a coding agent. Ports collide across checkouts, an upstream crash cascades into five failing health checks, and a long-running server keeps serving code from three edits ago while everyone greps through logs guessing what actually happened.

`oberth` gives each Git worktree its own isolated runtime layer. You describe the services a checkout needs in `oberth.yaml`, and `oberth` handles startup order, per-worktree port allocation, live process and health observation, and causal diagnosis. People and coding agents read from the same CLI and get the same verified picture of what is running, which branch owns each port, and what broke first.

## Start a stack in minutes

Install the `oberth` binary on macOS or Linux:

```sh
curl -fsSL https://raw.githubusercontent.com/SheathedSharp/option-berth/main/install.sh | sh
```

See the [installation guide](docs/install.md) for Windows PowerShell setup, manual archives, SHA256 verification, version pinning, and uninstall steps. Full service lifecycle verification covers macOS and Linux, while Windows provides native builds and smoke verification.

To try the workflow end to end with only Python 3's standard library, follow the [quick start](docs/quickstart.md). In any project that has a reviewed `oberth.yaml`, four commands cover daily work:

```sh
oberth up --wait
oberth status --json
oberth logs api --once
oberth down
```

`oberth up --wait` starts declared services in dependency order and returns once their readiness checks pass. `oberth status` keeps process liveness, listening sockets, and application health checks separate, reporting unobserved state explicitly as `unknown`. `oberth logs api --once` jumps straight to the service's output and first error line, and `oberth down` stops only the services belonging to the current worktree. Replace `api` with any service name from your manifest, and read the [product overview](docs/product.md) for the full model and boundaries.

## Collapse cascading failures into one root cause

When a database or auth service drops out, downstream APIs and gateways fail together. `oberth runtime inspect` reduces everything known about a worktree into one `oberth.runtime.world/v1` document with a deterministic content revision:

```sh
oberth runtime inspect --json
```

Each snapshot declares its observation `coverage` (`observable`, `partial`, or `blind`), the overall worktree `health`, and every service's `state` (`ready`, `crash_loop`, `port_conflict`, `blocked_by_dep`, and others) along with `drifts` and `first_error`. When something breaks, `diagnosis` collapses downstream noise into `root_causes` backed by evidence and `next_actions` ordered by `safety` (`read_only`, `local_restart`, or `human_decision`). `oberth status` and `oberth status --brief` embed the same `diagnosis` object, so scripts and agents share one contract.

## Stay ahead of drift with Attention

While you edit code or run tests, `oberth attn notes` continuously derives local runtime findings for each worktree from the Runtime World and stores them with owner-only permissions under `BERTH_HOME`. It runs locally with zero external keys or network calls:

```sh
oberth attn notes
oberth attn on
```

When you want automated triage or mid-turn alerts delivered into a coding-agent session, opt in explicitly with `oberth attn on` and choose `strict`, `assist`, or `reconcile`. Even in `reconcile` mode, `oberth` limits automatic recovery eligibility strictly to declared services owned by the active worktree. Review consent rules and data handling in the [Attention guide](docs/attention.md).

## Where to go next

| Goal | Guide |
| --- | --- |
| Run several Git branches side by side | [Multiple worktrees](docs/worktrees.md) |
| Manage the background Runtime Service | [Runtime Service](docs/runtime-service.md) |
| Debug startup, port, or observation errors | [Troubleshooting](docs/troubleshooting.md) |
| Connect Claude Code, Codex, Cursor, or Conductor | [Integrations](docs/integrations.md), [coding-agent skill](https://github.com/SheathedSharp/option-berth-skill) |
| Use the built-in MCP server (`oberth mcp`) | [MCP](docs/mcp.md) |
| Configure Attention triage and hooks | [Attention](docs/attention.md) |
| Record structured worktree handoffs | [Work records](docs/workplace.md) |
| Look up CLI flags, JSON schemas, RPC, or manifest fields | [CLI reference](docs/cli.md) |

Browse the full [documentation index](docs/index.md) to explore every topic, or visit the [website](https://oberth.zayju.de/).

## Contributing

Read [AGENTS.md](AGENTS.md) and the [development guide](docs/agent/develop.md) before making changes, then check [architecture](docs/agent/architecture.md) and [validation scope](docs/agent/validation.md) for module boundaries and test commands. Tests run against isolated temporary `HOME` and `BERTH_HOME` directories so your everyday runtime state stays untouched. Release tagging and packaging follow the [release process](docs/agent/releasing.md).

## License and provenance

Project source is licensed under the [MIT License](LICENSE). Bundled and third-party components keep their original licenses and notices in [third_party/README.md](third_party/README.md) and the [third-party source guide](docs/third-party.md). External tool names mentioned in these docs describe compatibility.
