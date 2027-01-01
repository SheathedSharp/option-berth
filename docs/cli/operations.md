# Operations

English | [中文](operations.zh.md)

Make services run or stop. Each command below is its full contract, including what it refuses to do and what it keeps running.

## oberth up [project] [--blueprint] [--only name,...] [--no-deps] [--wait|--ready] [--wait-timeout duration] [--allow-outside-home] [--replace] [--json]

`--blueprint` starts the [bound revision](declaration.md#oberth-blueprint) of the current checkout. Omit the project name. An unbound checkout fails. Plain `up` and `restart` still use the manifest.

Starts services in the order of `oberth.yaml`'s `depends_on`. When `--only` names services, their
transitive `depends_on` closure is started along with them by default (for example `--only web` with
`web → api → db` starts db, api, web in that order). Explicitly named services keep their named
identity, and services pulled in as dependencies are marked with the named service that pulled them
in. `--no-deps` starts only the named services themselves without expanding dependencies; without
`--only` it changes nothing.

In human output, pulled-in lines carry a dim note (`started (dependency of web)`,
`skipped · required by web`), and the summary adds `included dependencies: api, db` when non-empty.
In `--json`, they stay ordinary `services[]` entries carrying `included_by` (sorted named roots),
and the summary carries `included` (sorted). Capability negotiation: `--only` requires
`include_dependencies` on the runtime service; an older host returns a direct error suggesting a
runtime service restart or `--no-deps`, while plain `up` and `--no-deps` are unaffected.

When a service declares `prepare:`, that prerequisite runs in the same cwd first, and only on
success does the long-running `cmd:` start. Prepare output goes to that service's log, and a prepare
failure stops the service from starting. When `env_file:` is set, both `prepare:` and `cmd:` read
its variables first (see [Shared environment files](declaration.md#shared-environment-files)).
`prepare_inputs:` lists files that `prepare:` reads (relative to service cwd, e.g.
`[package.json, package-lock.json]`). When the previous prepare succeeded and those inputs are
unchanged, `up` skips prepare outright. Fingerprints are saved only after success under
`$BERTH_HOME/prepare`; missing or unreadable inputs always force a rerun, and deleting the cache
only makes the next start slower.

`sources:` lists files or directories used to check whether a running process still matches current
code (relative to service cwd, defaulting to that directory). At start, `oberth` records content
fingerprints and current HEAD; `status` recomputes them to publish `code_changed_since_start`. In
Git checkouts, only tracked and non-ignored untracked files count, and build/dependency trees like
`node_modules`, `target`, and `dist` are excluded even when listed explicitly (non-Git directories
use a fixed ignore list). `sources:` paths must not traverse symlinks (declare the target instead);
nested symlinks are hashed as links, not followed. Multiple services sharing the default repo root
report changes together unless each declares its own `sources:`. Setting `sources: []` turns the
check off for self-reloading services.

Dependencies with a port wait for a listener, and portless workers wait for their run record to
become active. Already-running services are skipped, and each service gets its own log file and run
record. A listener not started by option-berth is also skipped with a reason and a `hint` naming the
port to free; option-berth never takes over an unmanaged process unless `--replace` is passed.

`--replace` is the explicit opt-in takeover for the services selected by this call: before starting,
it stops the process holding each selected service's declared fixed port (such as a stale dev server
or crashed build). Plain `up` never signals a process it did not start.

`--replace` applies only to explicitly selected services: dependencies pulled in by `--only` keep
the safe skip behavior, `machine:` dependencies are never started or stopped, already-running
managed services keep their runs (use `oberth restart` to restart them), and `port: auto` services
have no fixed port to take over. The takeover uses the same identity-checked kill path as
`oberth kill <port>`. If the holder cannot be stopped, listener observation is blind or bind-denied,
or the port stays occupied, the service fails with `port_occupied` and nothing starts. Passing
`--replace` requires `groups.start.replace` on the runtime service; an older host refuses and points
to `oberth runtime service restart` and `oberth kill <port>`.

With no arguments, `up` uses the nearest manifest from the current directory, or a project name can
be passed explicitly. `ready_timeout:` declares each service's readiness budget (a positive Go
duration like `90s`, default `30s`) used by both `depends_on` waiters and `up --wait`; `prepare:`
does not count against it. Declaring `ready_timeout:` requires `groups.start.ready_timeout` on the
runtime service (older hosts suggest `oberth runtime service restart`). When starting by project
name (`oberth up <project>`, `oberth restart <project>`), the CLI locates and parses the manifest
via `state.snapshot` so the same capability rules apply without blocking if the manifest is missing.

`health:` has three forms: an HTTP path (`/healthz`, the default form), a TCP connection
(`health: {tcp: 5432}`, whose port must match the service's declared port) and a command
(`health: {command: pg_isready -h 127.0.0.1 -p ${port}}`). The command runs in the service cwd, is
split into argv by the `cmd:` rules (not through a shell), supports `${port}`, `${url}`,
`${<service>.port}` and `${worktree}` references, and exit code 0 counts as healthy. HTTP and TCP only
say the port is reachable; services such as databases, whose port opens before the protocol is ready,
use a command check. Health results and dependency waiting use the same fact.

On success, human-readable output reports per service and then prints a summary; during `--wait`, a
single dim hint line appears first and results follow line by line. `--json` outputs one document
containing `services[]` and summary fields. Each `services[]` entry carries `state` (`started`,
`skipped`, or `failed`), plus a machine-branchable `reason`, executable `hint`, and human `error` on
failure.

`hint` points only at real evidence: `oberth logs <service> --once` when a process actually started,
the **dependency's** logs when a dependency failed, the refusal's remedy when rejected before start
(such as outside `$HOME`), or nothing when no direct command applies. On `port_occupied`,
`services[]` also carries `port_holder` (`port`, `pid`, `command`, `kind`, plus
`group`/`name`/`run_id` when managed).

`services[].ready` is a CLI annotation: `true` after `--wait` confirms readiness, `false` on
`started` services when not waiting (shown in human output as `~` and
`started, readiness not confirmed`), and omitted on `skipped`/`failed`. `false` is not a failure.
When any `started` service remains unconfirmed, `up` publishes `next` in JSON and `next:` in human
output pointing to `oberth up --only <services> --wait --json`. Wait matching uses run identity
first (`run_id`), falling back to second-aligned exit time only for legacy records without a
`run_id`, so older exits never poison a new start.

`--wait` (alias `--ready`) waits for selected services (including already-running skipped ones) to
listen and pass any declared `health:` check (command checks do not require a listener; portless
workers are ready when their run record is active). Without `--wait-timeout`, each service uses its
own `ready_timeout:` (default `30s`), counted from the run's start time for newly started runs or
from wait start for skipped runs. An explicit `--wait-timeout` must be positive, requires `--wait`
or `--ready` (exit 2 otherwise), and acts as an overall ceiling that only tightens each service's
budget.

On timeout, the service fails with `ready_timeout`, the message names whether `ready_timeout:` or
`--wait-timeout` expired, and `up` exits 1. Only runs newly started by this invocation enter
timeout cleanup (scoped strictly by `run_id` via `groups.kill.expect_runs`; older hosts without that
capability leave runs intact and report them running). If a service's live run is replaced mid-wait,
the wait ends with `run_replaced` without stopping the replacement. Unattributed listeners never
confirm a named run, and cleaned-up timed-out runs record `ready_timeout` as their last exit reason
so status, attention, and events do not confuse them with manual stops.

Health facts carry `status`, `code`, `reason`, and `observed_at`. Successors in `depends_on` wait
for a dependency's `health:` to become `ok`, using the maximum `ready_timeout:` of their
dependencies (undeclared dependencies default to `30s`). Dependency wait failures record
`dependency_not_ready` immediately if a dependency attempted in this `groups.start` already exited
(with its exit code, reason, and log hint), or `dependency_timeout` if it stays alive without
listening. Any start failure exits 1 and preserves the exit reason for `status`. Services may only
start inside `$HOME` unless `--allow-outside-home` is passed.

When the runtime service announces the `groups.start.phases` capability, `up` sends `progress: true` in the
request and receives progress chunks with `state: "starting"` as services enter the
`waiting_dependency`, `prepare` and `spawning` phases: `phase`, `started_at`, `ready_timeout`,
`elapsed_ms`, `waiting_on`, `last_prepare_ms`. `waiting_on` shrinks as dependencies are polled: each
time a declared dependency is observed ready it disappears from the set, and the set is empty when all
are ready; when observation itself fails the last known set is kept, so "cannot read" is not shown as
"not waiting". These chunks are diagnostics, not results: they do not enter `services[]`, do not take
part in readiness waiting, and do not affect the summary. Human-readable mode prints them as dim
progress lines; with `--json` the progress lines go to stderr only, and stdout still holds exactly one
final JSON value with no diagnostics mixed in. An old runtime service does not know `progress`, and an old CLI
does not send it, so behavior is as before.

For example, a partial success is still one JSON value:

~~~json
{"services":[
  {"service":"api","state":"started","ready":false,"pid":1234,"port":3000},
  {"service":"worker","state":"failed","reason":"start_failed",
   "error":"exec: \"nosuchcmd\": executable file not found in $PATH",
   "hint":"check the command and its working directory"}
],"started":["api"],"skipped":[],"errors":["worker"]}
~~~

## oberth restart [project] [--only name,...] [--all] [--run id|name] [--force] [--allow-outside-home] [--wait|--ready] [--wait-timeout duration] [--json]

Stops the project's services first and then starts them again from the manifest. When the manifest
declares more than one service, bare `oberth restart` is refused: pass `--only <name,...>` to
restart specific services, or `--all` to restart every declared service (including stateful
databases and containers). A single-service manifest still restarts without a selector, and `--all`
cannot combine with `--only` or `--run`.

Human output reports the stop result first, then a blank line, then the start result. `--only`
restarts only the named services while keeping dependencies and other services running, preserving
their `port: auto` reservations so they keep their original addresses. `--force` skips graceful
stop. `--json` returns one document with `stopped`, `services`, and summary fields.

Without `--wait` or `--ready`, `restart` does not wait for readiness: `started` services carry
`ready: false` and `--json` may publish `next` naming `oberth up --only <services> --wait --json`
for idempotent readiness confirmation without restarting a second time. `--wait` (alias `--ready`)
applies only to declared manifest restarts (`restart`, `--only`, or `--all`), never `--run` (mixing
`--run` with `--wait`/`--ready`/`--wait-timeout` exits 2 before stopping anything). Readiness
budgets, timeouts, observation failures, and cleanup match `oberth up --wait`, and in-flight
`starting` progress goes to stderr so `--json` stdout stays one document.

If cancellation or a transport failure interrupts the sequence after a stop receipt is known, that receipt and any received service outcomes are still reported. JSON keeps the same `stopped`/`services`/`start_id` shape; without a terminal start reply, `started`, `skipped` and `errors` are null (unknown), not a successful empty summary. The operation error retains the standard stderr error shape and nonzero exit status (130 for interruption). Human output likewise keeps known outcomes without printing a terminal start summary. A failed stop never starts services; failure before any stop receipt does not invent one.

A run started with `oberth start` has no manifest entry: `--run <id|name>` restarts it from its
recorded argv. It stops that exact run through `groups.kill`'s run-id selector (a portless run is
included, and the ending is recorded as `stopped`), then starts the recorded argv, cwd, group, name
and port hint again through the host. The argv is the exact vector the run was started with, recorded
from this version on; a run started before that cannot be replayed faithfully and returns `not_found`
with its recorded start line instead of guessing at quotes. A name is accepted only when exactly one
live run in the group has it; an id is always unambiguous. `--run` and `--only` select different
subjects and cannot be combined. `--json` returns `restarted_of` (the original run's id), `stopped`
(absent when the run had already ended), and the new `run_id`, `pid` and `log_path`. The exact-run
stop requires a host that advertises `groups.kill.runs`; an older host is refused rather than
widening the stop to the whole service or group.

For a run recorded as starting from a blueprint, `restart --run` and MCP `oberth_restart` with
`run_id` return `invalid_params` before stopping or starting a process. This also applies to
exited runs. The command arguments alone cannot reproduce preparation steps, runtime references
or the binding generation. In the original checkout, check `oberth blueprint show --json`
before using `oberth up --blueprint`. The current binding may have changed since startup.

For ad-hoc runs without a manifest entry, `--run` is required. When `restart --only`
names such a run and the run ledger knows it, the `not_found` hint prints the recorded start line
(cwd, group, name, port and command) instead of pointing back at `status`. That hint does not depend
on the manifest being there: a worktree with no `oberth.yaml` at all still gets the recorded start
line, because the run ledger rather than the manifest is what knows it. A name the ledger does not
know falls back to the missing-manifest `not_found` and its `oberth init` hint.

A listener option-berth did not start is reported by the start half the same way `up` reports it:
skipped, with a reason and hint naming the process and port. `--force` only skips the graceful stop;
it does not take over a process option-berth did not start.

Before the stop, `restart` reads the same code comparison `status` publishes (through the narrow
`groups.code` call) for the services it is about to stop, and prints a warning before stopping when a
running service's `sources:` changed since it started, or the executable that run started was rebuilt
after it. The warning never blocks the restart and never invents a build command: it says the restart
will keep running the old build, or that it will start the new binary. `--json` carries the same facts
as `warnings` (`service`, `code_changed`, `code_changed_files`, `executable_changed`); the field is
absent when there is nothing to warn about. A comparison that did not run (a run predating the fact,
a deleted snapshot, or an older runtime service without `groups.code`) produces no warning, because
unknown is not "unchanged".

## oberth down [project] [--worktree path | --identity wt_…] [--force] [--destroy-state] [--json]

Stops all services in the project's manifest and, once the action confirms they can be released,
returns the `port: auto` reservations. When the worktree holds dedicated state branch engines, `down`
suspends them by default so CoW disk state and config deltas stay intact without burning RAM; pass
`--destroy-state` to permanently tear down this worktree's owned state branch clones (never touching
master). With no arguments the current directory's manifest is used.
`--force` uses a forced signal directly and does not skip the run-identity or reservation-release
gates. On success `--json` returns the stop result and the number actually released. A service or run
that could not be stopped is not success: `--json` still returns the envelope (`ok: false`, with the
failed rows carrying the reason) and the command exits 1, so callers checking only the exit code do
not treat the project as stopped.

`machine:` dependencies declared in the project manifest are read-only; `down` never stops them.
`down` stops every run in the group, including ad-hoc runs started by `oberth start` that the
manifest does not declare. Because `up` starts only declared services, any ad-hoc run stopped by
`down` must be restarted with `oberth start`; `worktree.ad_hoc_runs` in the brief document names
those runs while alive.

`--worktree PATH` stops by checkout root path, `--identity wt_…` by `${worktree}` identity. Neither can
be combined with a project name or a manifest path. They are the explicit entry point after a worktree
has been deleted or moved: while the directory still exists the runtime service re-reads that manifest; once it
is gone, the runtime service stops the listeners and runs still belonging to it under the group name recorded
in the identity ledger, and returns the `port: auto` reservations recorded for that worktree. An
identity that cannot be found returns not_found and does not guess a group. When the target already
has no runs or reservations, an explicit identity is still a successful empty stop. `--identity`'s
value comes from `status --json`'s `worktree.identity` or from `oberth worktrees`.

Stopping by project name is group-name scoped: different worktrees of the same repository are
published as `<project>` and `<project>@<worktree>`, and different names do not affect each other.
When two checkouts really do take the same group name (for example different repository directories
with the same name, or two same-named linked worktrees under different parent directories), the
runtime service's groups are already merged and any group-scoped stop hits both; in that case `down <project>`
and an explicit identity both return ambiguous, suggesting `kill` by port or pid instead of picking
one for the caller.

On cancellation, an incomplete stop, an observation failure after the action, runs or listeners still
registered, or a reservation that has already been refreshed, no unconfirmed reservation is returned;
the existing RPC error is returned with a suggestion to check `status` and the logs and then retry.
Signals already sent are not undone by this error; `not_found` alone does not prove the port can be
released. A real stop of a portless run needs an accurate birth identity. Low-level dry-run and scoped
stops do not release reservations; `restart --only` therefore keeps the original allocation. This
promises no atomicity between OS observation and ledger writes, nor that arbitrary old versions
writing the same ledger at the same time will work.

## oberth state <status|fork|checkpoint|rewind|diff|suspend|wake|promote|destroy|prune> [--project dir] [--json]

Manages the worktree's coordinated `state:` branches declared in `oberth.yaml` (built-in drivers
`fs`, `redis`, `postgres`, `command`, plus any `oberth-state-<driver>` executable on `PATH`).
`oberth up` automatically forks/wakes declared state branches and expands `${state.<name>.<field>}`
before starting services; use `oberth state` directly for versioned workflows (`checkpoint`,
`rewind`, `diff`, sibling `fork --from`, `suspend`/`wake`, read-only `promote`, `destroy`, and
gone-worktree `prune`). Full contract and external provider protocol live in
[Worktree state branching](../state.md).

## oberth start [flags] -- <command> [args...]

`start` runs only one low-level entry point, `oberth start [flags] -- <command> [args...]`; day-to-day
project services use `up` / `down`. `${<name>.port}`, `${<name>.url}` and `${worktree}` in command
arguments are expanded before execution from the current worktree's address book: services in this
manifest, `machine:` references and `workspace:` references all work, and `port: auto` takes the
current actual port. So `oberth start -- curl '${api.url}/health'` reaches this checkout's service and
does not connect to the other one during two-worktree integration work. A declared reference that
currently has no address makes the command fail outright rather than executing `${...}` literally;
bare `${port}` / `${url}` expand only when `--port` is given. Other arguments are passed through
unchanged. A detached start (`-d`) also publishes the listener the runtime service attributes to the run
(`port N`); with `--port` it waits briefly for that attribution and says when no port has been
observed yet, because the command may bind a fallback port instead of the hint.

## oberth kill <port|pid|run>...

Stops listeners and runs by name; `--all` is an explicit batch operation and still confirms.
A positional argument is parsed as a port, then a PID, and otherwise a run name or run ID (the name
`status` publishes in `worktree.ad_hoc_runs`). Run names resolve against the current worktree's run
ledger with the same rule as `restart --run`: an exact run ID always wins, and a name must identify
exactly one live run.

A named run is stopped as a whole process tree (including portless runs), and an already-ended
generation is a no-op rather than a target. When a runtime service answers, it pins the generation
from its ledger; without one, the CLI pins the recorded root PID and start time directly and refuses
runs without a recorded start. `--no-escalate` cannot combine with run names, and one invocation
cannot mix run names with ports or PIDs.

When a Docker forwarder holds a TCP port, oberth checks the published addresses and destination ports. If it cannot identify a unique container mapping, the stop request returns `ambiguous` and leaves the forwarder running. Check the bindings with `docker ps` before retrying.

Human output uses plain terms (`stopped (SIGTERM)`, `stopped (SIGKILL)`, `stopped container`) and
shows the manifest service name when `down` stops a portless run rather than the interpreter name.
Released addresses print `released <url>`. `--json` keeps the wire `method` enum
(`sigterm`, `sigkill`, `docker_stop`, `none`). Legacy group and session selectors stay hidden for
migration only.
