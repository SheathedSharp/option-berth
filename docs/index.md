# Documentation

English | [中文](index.zh.md)

Pick the task you have; the protocol can wait. `oberth` runs the services a local Git worktree declares and then publishes what it can see — processes, ports, health, exits, and a diagnosis of anything that is wrong.

## Use oberth

| You want to… | Read |
| --- | --- |
| Install or upgrade | [Installation](install.md) |
| Run a first service | [Quick start](quickstart.md) |
| Work on two branches at once | [Multiple worktrees](worktrees.md) |
| Isolate stateful middleware per worktree | [Worktree state branching](state.md) |
| Understand the background host | [Runtime Service](runtime-service.md) |
| See the whole runtime picture and why a service failed | [Runtime facts](cli/facts.md#oberth-runtime-inspect-path---json) |
| Diagnose a failure step by step | [Troubleshooting](troubleshooting.md) |
| Understand built-in Attention notes and wire agent hooks | [Attention and hooks](attention.md) |
| Give an agent the operating instructions | [Integrations](integrations.md) |
| Call runtime facts from a coding agent over MCP | [MCP](mcp.md) |

## Look up a contract

[CLI, JSON, RPC and manifest reference](cli.md) is a lookup document, not a tutorial. [Product scope](product.md) explains responsibilities and exclusions; [open work](backlog.md) separates supported behavior from missing acceptance evidence. Generated schemas live in [engine/docs/schema](../engine/docs/schema/); edit their Go sources and regenerate them, not the JSON by hand.

## Develop or extend the project

Start with [CONTRIBUTING.md](../CONTRIBUTING.md) and [AGENTS.md](../AGENTS.md) for contributor setup, module boundaries and checks. [Third-party sources](third-party.md) explains the source archives and license checks.
