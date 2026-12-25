---
name: option-berth
description: Start, stop, restart, inspect, or debug local development services, background servers, port conflicts, or parallel Git worktrees with oberth — including repositories without an existing oberth.yaml (use oberth start -d for detached servers that survive tool/agent exit, or oberth up/status/logs/runtime inspect when a manifest exists).
metadata:
  version: "0.17.0"
  source: "github.com/SheathedSharp/option-berth"
---

# option-berth

`oberth` is the source of truth for declared services and runtime facts. Run it
from the worktree that the task concerns. Use `--json` for a single document or
NDJSON for a stream; errors belong on stderr.

This skill ships with the repository and is part of the product, not a summary
of it: it is how a coding agent is meant to learn `oberth`. Commands are grouped
by what you are trying to do: observe, operate, agents, system. `oberth --help`
shows the same four-layer grouping.

`oberth mcp` is a peer first-class agent interface alongside the CLI's `--json`.
It serves one stdio Model Context Protocol server over the same worktree ->
manifest -> service -> run -> runtime facts chain with a fixed, O(1) five-tool
surface: `oberth_inspect`, `oberth_logs`, `oberth_up`, `oberth_restart`, and
`oberth_down`. When a Compose project is present, `oberth_inspect` (and
`oberth status --json`) also reports read-only `external_containers` (for this
worktree and sibling worktrees) and `compose_hazards` (fixed `container_name`
or fixed host port collisions in linked worktrees). When a directory has no
`oberth.yaml`, `oberth_inspect` returns live `unowned_ports`,
`external_containers`, `compose_hazards`, detected `declared_candidates`, and
onboarding `guidance` instead of failing with `not_found`. Successful tool results may piggyback
compact built-in Attention `alerts` from the same live local notes file that
`oberth status` and hooks read, deduplicated by finding signature and
synchronized with hook delivery cursors on disk so enabling both hooks and MCP
does not double-deliver the same alert. Worktree resolution is fail-closed: an
explicit `worktree` argument, the server's `--worktree` pin, exactly one client
root, or an ancestor manifest walk only when the roots list is empty; multiple
roots with no explicit worktree return `invalid_params`.
`oberth mcp --print-config=claude|codex|cursor|generic` prints a reviewable
snippet without modifying disk, and `oberth hooks` registers the same
launcher alongside hooks. The two interfaces carry the same facts and bounded
mutations, not two contracts.

## Choosing MCP vs CLI

| Need | Use | Why |
| --- | --- | --- |
| Daily inspect, logs, start, restart, stop when `oberth_*` tools are available | **MCP** (`oberth_inspect`, `oberth_logs`, `oberth_up`, `oberth_restart`, `oberth_down`) | Compact delta reads (`since_revision` / `detail=delta`), live manifestless inspect, smaller wire payloads, O(1) schema, shared Attention alerts |
| Same daily loop when MCP is not registered or in a plain shell | **CLI** (`oberth status --json --brief`, `oberth logs`, `oberth up --wait --json`, `oberth restart`, `oberth down`) | Same Runtime World facts and error codes over stdout JSON |
| Destructive port takeover (`--replace`) or ad-hoc processes (`start`, `kill`) | **CLI only** (`oberth up --replace`, `oberth start`, `oberth kill`) | `oberth_up` intentionally omits `replace` so MCP keeps `destructiveHint: false` |
| Setup, state branches, diagnostics, or hook config | **CLI only** (`init`, `state`, `doctor`, `hooks`, `runtime`, `config`, `feedback`) | Kept off the 5-tool MCP catalog to keep agent tool surfaces small |

## Default loop

Read the current worktree before reasoning about services:

```sh
oberth status --json --brief
```

The brief document is the runtime facts: service states, declared and actual
ports, per-service `port_holder` whenever a declared service's own live run
does not hold its port, `services[].health.status` when the key is present (the
full document's `health_status`), the current exit reason and next step, the
code-change and executable fields, in-flight `starting`, an additive
`diagnosis` object (`healthy`, `summary`, `root_causes[]`, `drifts[]`,
`loops[]`, `next_actions[]`) whenever faults or drifts exist, and the
top-level `observation` when the listener table cannot be trusted. It leaves
out the manifest copies, the git summary, `drafts[]`, and `changed`, which are
most of a full `status --json`. Narrow it further with `--only api,worker` when
the task is about named services.

When multiple services are broken or crashing repeatedly, read the causal
root-cause view before chasing downstream symptoms:

```sh
oberth runtime inspect --json
```

`oberth runtime inspect --json` returns the Runtime World
(`oberth.runtime.world/v1`), collapsing failure cascades into `root_causes[]`
(with `impacted`, `first_error`, `command`, and blast-radius/focus metadata:
`optional`, `dependents`, `isolated_leaf`, `focus_relation`), `loops[]`
(`crash_loop` / `restart_thrash`), and ranked `next_actions[]` (`safety`:
`read_only` / `local_restart` / `human_decision`). Isolated portless or
`optional: true` leaf crashes degrade (`severity: warning`, `health: degraded`)
instead of breaking the whole worktree (`critical` / `broken`). `status --json --brief` and full
`status --json` carry the same `diagnosis` object additively when faults or
drifts exist.

Per-service keys are present only when the fact exists. A stopped service has
no `health` or `port_actual`, and an absent `code_changed_since_start` means
unknown, not "unchanged". Absence is never a negative result: read `running`
first, and use `exit_reason` for a service that is down. A running service with
a declared health check may carry `health.status: unknown` with
`reason: pending` before its first probe; that is not a failure.

`worktree.ad_hoc_runs` attributes every listener that no running service row
already names: an `oberth start` run the manifest does not declare, a stale
generation still using a declared service's name, or a declared service's run
holding an extra port. Each row has `name`, `run_id`, `group`, `pid`, the
recorded `cmd`, `cwd` and `started_at` when the run mirror still has them, and
the `ports` it holds. The identity is `run_id`, not the name. Those ports belong
to oberth, so do not kill them by port. `worktree.unowned_ports` is the rest:
listeners with no option-berth run, each with `port` and, when observable, `pid`
and `command`; do not kill one without checking what it is.
`worktree.running_services` counts declared services only; the runs above are
not in that number.

`restart --run <id|name>` is the first-class restart for any run, including one
the manifest does not declare: it stops that exact run (portless runs included)
and starts its recorded `argv`, cwd, group, name and port hint again. A name is
accepted only when exactly one live run has it; use the `run_id` when two do. A
run that predates recorded argv is not guessed at: the `not_found` hint prints
its recorded start line instead. `restart --only` still accepts only declared
services.

Read `observation` before you use `ports`: `ports: []` together with
`observation.state: blind`, `bind_denied`, or `partial` means this process cannot see
listeners, not that nothing is running. The observation section of
[references/operations.md](references/operations.md) says what to do next.

Go to the full `oberth status --json` only when the brief document cannot
answer the question: which manifest draft is pending, what changed since the
last read, or what the repository summary is. Reading it first costs the
context the brief read saves.

For a service task, the default loop is:

0. If the repository has no `oberth.yaml` yet and you need to start a local
   development server that must remain running after your turn ends (plain shell
   `&` or `nohup` background processes are often reaped when an agent shell
   exits), start it detached through `oberth start -d --name <name> [--port
   <port>] -- <command> [args...]` (passing `env PORT=<port>` if the server
   needs an alternate port), then inspect it with `oberth_inspect` or
   `oberth status --json --brief`.
1. Read `oberth_inspect` (or `oberth status --json --brief`), the declared
   services, and `observation`.
2. Run the operation: `oberth up --wait --json`,
   `oberth restart --only <service> --json`, or `oberth down --json` (or their
   MCP equivalents). A `started` service with `services[].ready: false` is not
   confirmed ready. It is not a failure. Without `--wait`, `up` publishes `next`
   when readiness is unconfirmed; run that command instead of polling sockets.
   If a selected service's declared fixed port is held by a stale unmanaged
   process from this project, `oberth up --only <service> --replace --wait
   --json` is the explicit opt-in takeover — ONLY after inspecting `port_holder`
   and never over a sibling worktree, container, or unrelated foreign process
   without human decision. For an ad-hoc run, use `oberth restart --run
   <run_id>` instead of `restart --only`. A restart warning about changed
   sources or a rebuilt executable means the restart does not rebuild: report
   it, and build first when the task needs the new code.
3. On failure, match `services[].exit_reason` and, when present,
   `services[].health.status` against the table in
   [references/operations.md](references/operations.md), read the log the
   reason names, and report `services[].hint` when it is present. The same
   evidence is `oberth logs <service> --once --json --run current
   --first-error`, which returns the first matching line of this run instead of
   the whole file.
4. If the command itself returned an `observation_*` code, it is a fact about
   this process, not a service exit reason. Follow the observation and
   sandbox section instead of the exit table.
5. Fix the declared input, repeat the operation, and refresh
   `status --json --brief`.

## Built-in Attention and hooks

Attention is built into `oberth` with zero API keys and zero external model
calls. Every Runtime World reduction writes deterministic local notes under
`BERTH_HOME/attention/notes/<worktree_id>.json`. When `oberth hooks` is wired
for the host (`SessionStart`, `PreToolUse`, `PostToolUse`, `Stop` on `claude`/`codex`; `PreToolUse`, `PostToolUse`, `Stop` on `cursor`/`grok`/`pi`/`omp`/`agy`):

- `oberth hook session-start` is strictly read-only: when a worktree has no
  `oberth.yaml` and contains recognizable project files, it injects compact
  onboarding advice (pointing at `oberth_inspect`, `oberth start -d`, or
  drafting `oberth.yaml` yourself after reading the repo) without ever writing
  files on disk.
- `oberth hook pre-tool` never writes `oberth.yaml`; it allows creating a new
  `oberth.yaml` and prompts the human with a unified diff whenever a coding
  agent tries to edit or delete an existing `oberth.yaml`.
- `oberth hook post-tool` and `oberth hook stop` deliver deduplicated local
  Attention alerts using the same on-disk cursor as `oberth mcp` piggybacked
  `alerts`, staying silent for pure-edit sessions (`OBERTH_HOOK_MODE=edit`) or
  repositories with neither a manifest nor notes.

Do not install hooks or modify agent settings without explicit user
confirmation. See [references/attention.md](references/attention.md) for focus
filtering, hook rules, and boundaries.

Read the detailed guide only for the mode the task needs:

- Service start, stop, restart, logs, status reporting, a failed start, an
  observation or sandbox error, or worktree identity and cleanup:
  [references/operations.md](references/operations.md).
- Manifest drafting, adoption, `prepare:` / `prepare_inputs:`, `sources:`,
  `env_file:`, health checks, ports, and references such as `${worktree}`,
  `${state.<name>.<field>}`, `machine:`, or `workspace:`:
  [references/manifest.md](references/manifest.md).
- Explicitly related worktrees or repositories:
  [references/cross-worktree.md](references/cross-worktree.md).
- Built-in Attention notes, focus filtering, and agent hooks:
  [references/attention.md](references/attention.md).
- Oberth itself got in the way. A command hung, a read was far slower than its
  work, the published facts could not tell two states apart, a hint did not
  match, or an observation code survived the documented next step. Then read
  [references/feedback.md](references/feedback.md).

## When oberth itself gets in the way

The loop above assumes the facts arrive. When they do not, say so to the person
first. Then, only if this installation agreed, file one improvement report
about the engine, not about the project:

```sh
oberth feedback status --json
oberth feedback report --kind stalled --command up --elapsed 3m --dry-run
```

A failure already explained by `exit_reason`, `services[].health.status`, or the
operation table is not a report. The fixed kinds, the flags, the note rule, and
the exact steps are in [references/feedback.md](references/feedback.md).

## Boundaries

- Facts come from the CLI, MCP server, and runtime service. Do not infer runtime
  facts from ports, process names, branches, or logs that were not published by
  `oberth`.
- An observation code is evidence about this process, not about the machine.
  Do not retry the identical sandboxed call, do not start a runtime service
  from the sandbox, and never report an empty `ports` list as "nothing is
  running". Report the code and hint; the bounded next step is a normal terminal
  with `oberth runtime service run --detach`, or
  `oberth doctor --only listener_observation` to confirm the limitation.
- `machine:` entries are read-only dependencies. `up` and `down` do not operate
  them; `kill` requires a specifically named target and the existing approval
  boundary.
- `workspace:` entries are read-only addresses in another checkout. `up`,
  `down`, and `restart` never start or stop the other checkout. `oberth
  worktrees` is a read-only identity ledger: never delete a database, data
  directory, or checkout on the person's behalf. To stop a checkout whose
  directory is gone, use `oberth down --identity <wt_…>`.
- Never kill a sibling worktree's listener or a container listener (`pid <= 0`)
  on a port conflict; use `port: auto` or an isolated port instead.
- A person owns existing `oberth.yaml` files. Hooks never write `oberth.yaml`
  silently; creating a new `oberth.yaml` after inspecting the repository is
  allowed, and editing or deleting an existing `oberth.yaml` requires human
  diff confirmation. Do not edit a manifest to hide a failure.
- Do not run `oberth hooks` or edit agent settings (hooks, MCP registrations,
  or skill files) without explicit user confirmation, and never create a second
  product model. Do not answer the whole-machine port-radar question.
- A report is about oberth, not the project. Never put a path, service name, log
  line, command line, manifest field, environment value, or credential in a
  report note, and never enable reports on the person's behalf.
- Refresh `oberth_inspect` or `oberth status --json --brief` after every control
  command.

The detailed guides are part of this skill's distribution. Read only the guide
needed for the current task; do not load all references by default.
