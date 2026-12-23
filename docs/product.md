# What oberth is responsible for

English | [中文](product.zh.md)

`oberth` is a local service lifecycle and observation tool for Git worktrees. A person and a coding agent read the same CLI/JSON interface, so neither has to guess which checkout owns a process. Start with the [quick start](quickstart.md), or use the [reference](cli.md) for exact behavior.

## The objects it manages

| Object | Meaning | Authority |
| --- | --- | --- |
| Worktree | A checkout directory and its Git identity | Code and filesystem observation |
| Manifest | `oberth.yaml`, the intended services | A person owns changes; hooks may auto-bootstrap a starter once from deterministic declarations |
| Service | A command, dependencies, optional port and readiness checks | The manifest |
| Run | One concrete invocation with identity, PID, start/end and logs | The runtime records it |
| Runtime facts | Observed process, listener, health, exits and changes | Deterministic code, not model inference |

A live process, an open port and a healthy application are three different facts. A missing observation is unknown, not proof of absence. A run stays attached to its worktree and its generation; a delayed observation cannot be reassigned to the replacement run.

## One Runtime World

Those objects meet in a single reduced document, the Runtime World (`oberth.runtime.world/v1`), which `oberth runtime inspect` prints and the Runtime Service also serves over RPC. Its parts are produced in one direction:

- **Intent** — `oberth.yaml`, reviewed and adopted by a person.
- **Execution** — the runs, ports and generations the engine started and still owns.
- **Observation** — process, listener, health and code facts read from this machine, carrying an explicit coverage.
- **Causal diagnosis** — root causes, drifts, loops and next actions reduced from the three above by deterministic code.

Coverage is part of the answer: `observable`, `partial` or `blind` says how much of the machine this round actually saw, and a blind round never becomes "nothing is running". Health summarizes the worktree; each service carries a state such as `ready`, `crash_loop`, `port_conflict` or `blocked_by_dep`. When something is wrong, `diagnosis` names the root cause with its evidence and offers next actions ranked by safety: `read_only`, `local_restart` or `human_decision`. The same diagnosis arrives additively in `oberth status`, so an existing consumer keeps working.

`oberth status` remains the per-command read; the Runtime World is the single reduction they share. Neither is a second source of truth for the other.

## What you can do

Declare services, start them in dependency order, wait for readiness, read logs and stop only the selected worktree's runs. Automatic ports are reservations, not permission to take an occupied fixed port. Portless workers are valid services. A deleted checkout can still be addressed by its recorded identity; application data is never automatically deleted.

“Oberth Runtime” names this domain. “Runtime Service” is the local background host that owns the live registry, observation and storage. It is not a second product or a project service; see [background service](runtime-service.md).

## Who may change what

| Action | Boundary |
| --- | --- |
| Edit the manifest | Hooks may auto-bootstrap a starter `oberth.yaml` once from deterministic project declarations with no prompt; any agent edit or deletion of an existing manifest prompts a person with a unified diff, and `oberth init adopt` remains the explicit CLI adoption step |
| Start/stop/restart | Only the selected declared services or explicitly named low-level target; verify identity before signalling |
| Observe `machine:` dependencies | Read-only; never include them in project start/stop targets |
| Read `workspace:` addresses | Explicit relations only; an address reference does not grant lifecycle control |
| Use Git context | Product Git operations are read-only |
| Use a model | Optional, separately consented advice; never a prerequisite for control |
| Send feedback | Opt-in with the stated collection and redaction boundaries |

Cancellation, failure and partial progress stay distinct. A successful stop request is not proof of exit; failures preserve per-item receipts. Recovery validates records before publishing them without relying on a second state cache.

## Attention is optional, and layered

Two layers share the name. Attention Notes are deterministic: they are derived from the Runtime World, stored owner-only on this machine, and computed with no key, no network call and no consent. Above them sits an opt-in model triage that can judge whether an anomaly matters to the current task.

The triage runs in one of three modes. `strict` keeps it to facts and evidence. `assist` adds urgency, relevance, a bounded summary and one recommended fixed option. `reconcile` may additionally mark a note eligible for an automatic local restart, and only when every gate holds: a restarted local service, low uncertainty, high confidence, no crash loop and no foreign port holder. Even then it does not kill a process it did not start and does not edit a manifest. Model output can select only from the published option vocabulary; it cannot produce a command or widen authority. See [Attention](attention.md).

## Agents and interfaces

The CLI and the built-in stdio MCP server (`oberth mcp`) expose the same runtime state with distinct jobs. MCP owns the coding agent's daily inspect, logs, up, restart, and down loop with compact delta reads, an O(1) five-tool catalog, live port and candidate guidance when `oberth.yaml` is absent, and deduplicated Attention alerts ([MCP](mcp.md)). The CLI owns the human terminal experience, interactive setup (`init`, `hooks`, `attn config`), diagnostics (`doctor`), destructive port takeover (`up --replace`), ad-hoc `start`/`kill`, and the `--json` fallback for shell-only agents and orchestrators ([integrations](integrations.md)). Coding assistants learn the operating rules from the [bundled skill](../skills/option-berth/SKILL.md). `oberth hooks` wires passive runtime hooks (`session-start`, `pre-tool`, `post-tool`, `stop`) and MCP registration and installs the bundled skill for detected coding agents (reversible with `oberth hooks remove`), auto-bootstrapping starter manifests from deterministic declarations and prompting with a unified diff before an agent modifies an existing `oberth.yaml`.

External agent sessions remain the external provider's responsibility: login, model, approvals, tool execution and conversation history are not reimplemented here. Oberth never auto-approves, weakens provider permissions, or takes over an agent's terminal.

## What this does not promise

It is not OS-level isolation: service commands run with the user's permissions and can reach shared files, databases and containers. It is not a production scheduler, remote-host manager, public port-sharing service, whole-machine radar or autonomous cleanup agent.

Attention can judge task relevance but cannot establish process truth or authorize side effects. The engine stays usable without keys, network access or a model. [Open work](backlog.md) limits claims to evidence actually obtained.
