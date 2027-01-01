# Service operations

Use this guide after the initial `oberth status --json --brief` when the task
concerns service lifecycle, status reporting, or a start that failed. It is the
default guide for "start it and tell me why it is not running".

## Core loop

1. Read `oberth status --json --brief`: the declared services, `running`,
   `port_actual`, per-service `port_holder` whenever a declared service's own
   live run does not hold its port, `services[].health.status` when the key is
   present (a stopped service has no `health`; absence means unknown, not a
   negative result; `unknown` with `reason: pending` means the first probe has
   not run yet), the current exit reason and code, `code_changed_since_start`,
   `executable_changed_since_start` (a directly-run binary rebuilt after the
   run started), the attributed listeners, `worktree.ad_hoc_runs` (each run's
   `run_id`, `name`, recorded `cmd`/`cwd`/`started_at` and `ports`),
   `worktree.unowned_ports` (listeners no run owns), the additive `diagnosis`
   object when faults or drifts exist, and the top-level `observation`.
   `worktree.running_services` counts declared services only. A service that is
   still coming up carries `services[].starting` with `starting.phase`
   (`waiting_dependency`, `prepare`, `spawning`), `starting.waiting_on`,
   `starting.elapsed_ms`, `starting.ready_timeout` and
   `starting.last_prepare_ms`. That is an in-flight attempt, not a run: it does
   not count as `running`, so do not report it as started and do not wait on it
   outside `up --wait`. `--only api,worker` narrows which services are read
   and hashed (and scopes `diagnosis`).
2. Run the operation:
   `oberth up --wait --json` for the project, `oberth up --only api,worker --json`
   for part of it, `oberth up --only api --replace --wait --json` only after
   inspecting `port_holder` to take over a stale unmanaged process on a
   selected service's fixed port, `oberth restart --only api --json` to
   re-apply the current manifest to one service, or `oberth down --json` to
   stop the project. Without `--wait`, `up` publishes `next` when readiness is
   unconfirmed; run that command instead of polling sockets.
3. If it failed, match the evidence in the table below and read the log the
   reason names. `oberth logs <service> --once --json --run current
   --first-error` returns the first line of this run that matches the fixed
   error vocabulary, which is often the whole answer. Do not retry the same
   command without changing the input.
4. If the error code starts with `observation_`, stop and use
   [Observation and agent sandboxes](#observation-and-agent-sandboxes). That is
   a limitation of this process, not a service failure and not a reason to
   change the manifest.
5. Fix the declared input, repeat the operation, and refresh
   `status --json --brief`.
6. Report the worktree path and branch, declared services and states, attributed
   runtime facts, the last failure evidence, and the next bounded command.

Ports in `worktree.ad_hoc_runs` belong to oberth even though no manifest
declares the run. Do not kill them by port. `restart --run <run_id|name>` is the
first-class restart for an ad-hoc run: it stops that exact run and replays its
recorded argv, cwd, group, name and port. A name works only when exactly one
live run has it. If the run predates recorded argv, the `not_found` hint prints
the recorded start line instead; do not reconstruct the command from `cmd` by
guessing at quotes. `restart --only` still accepts only declared services.

For a blueprint run, check `oberth blueprint show --json` in its checkout.
The binding may have changed. Neither `restart --run` nor MCP restart by
`run_id` can replay it. Keep the process running while checking the binding.

`restart` prints a warning before stopping when a running service's `sources:`
changed since it started, or its executable was rebuilt after the run. The
warning does not rebuild anything: report it, and build first when the task
needs the new code. A restart warning is not a start failure.

The full `oberth status --json` is a different read, not a bigger default: it
adds the manifest copies, the git summary, `drafts[]`, and `changed`. Read it
when the task is about one of those: which draft is waiting to be adopted, what
changed since the last read, or the repository summary. Stay on the brief
document otherwise.

`oberth status --watch` (`-w`) with `--interval <duration>` (default `1s`,
minimum `250ms`) runs a live-refreshing human dashboard reusing `status` with
`mark=false` so watching never moves `seen-cli.json`. It is strictly
human-facing and incompatible with `--json` (passing `--watch --json`,
`--interval` without `--watch`, or `--interval` below `250ms` fails with exit
code `2`); agents should stay on `oberth status --json --brief` and
`oberth runtime inspect --json`.

## Causal diagnosis (`oberth runtime inspect --json` & `status.diagnosis`)

When multiple services are failing, blocked by dependencies, or crashing
repeatedly, read the causal root-cause view instead of chasing downstream
symptoms:

```sh
oberth runtime inspect --json
```

It reduces the same facts `status` reads into one Runtime World document
(`schema: "oberth.runtime.world/v1"`, ordered by `seq`, with `observed_at` and
a clock-independent deterministic `revision`):

- `coverage` (`observable`, `partial`, `blind`): how much this round saw, so a
  blind round is never published as "nothing is running".
- `health`: overall worktree verdict (`healthy`, `starting`, `drifted`,
  `degraded`, `broken`, `idle`, `blind`).
- `services[]`: each service carries `state` (`ready`, `starting`, `degraded`,
  `crashed`, `crash_loop`, `port_conflict`, `blocked_by_dep`, `stopped`,
  `unobserved`), `blocked_by`, `drifts[]`, and `first_error`.
- `diagnosis` (`healthy`, `summary`, `root_causes[]`, `drifts[]`, `loops[]`,
  `next_actions[]`):
  - `root_causes[]` names each cause by `id`, `service`, `kind`, `severity`,
    `summary`, `impacted` services, `evidence`, `first_error`, and executable
    `command`. A port held by another process stays its own root cause per
    affected service (`port_occupied` after a failed bind, `unowned_listener`
    when stopped while the port answers): a `previous_run` of the same service
    keeps `oberth restart --only <service>` as `local_restart`; a sibling
    worktree or a container listener (`pid <= 0`) keeps `safety: human_decision`
    and recommends `port: auto` or an isolated port rather than `oberth kill`;
    only an unowned external host process keeps `oberth kill <port> && oberth up
    --only <service> --wait` as `safety: human_decision`.
  - `drifts[]` lists noticed drifts (`code_stale`, `binary_stale`,
    `manifest_stale`, `port_occupied`, `unowned_listener`, `health_failing`,
    `ready_timeout`, `service_crashed`, `start_failed`, `repeated_crash`,
    `dependency_blocked`).
  - `loops[]` detects `crash_loop` (10-minute window) and `restart_thrash`
    (5-minute window).
  - `next_actions[]` ranks actions by `priority` with `safety` (`read_only`,
    `local_restart`, `human_decision`), `service`, `summary`, and `command`.

Both full `oberth status --json` and `oberth status --json --brief` carry the
same `diagnosis` object additively whenever faults or drifts exist (`--only`
scopes it to the selected services).

## Taking over an occupied fixed port (`oberth up --replace`)

Plain `oberth up` never signals a process it did not start: a foreign or stale
unmanaged listener is skipped with its `reason`, `port_holder`, and `hint`.
`--replace` is the explicit opt-in takeover for a selected service's declared
fixed port:

- **Selection scope:** applies only to services explicitly selected by this
  call. Services pulled into `--only`'s dependency closure keep the default safe
  skip with their reason and hint.
- **Read-only / managed boundaries:** `machine:` dependencies are never started
  or stopped by `up`. Services `oberth` already runs stay skipped and keep
  their existing run — use `oberth restart --only <service>` for own runs, not
  `--replace`. `port: auto` services are unaffected because they declare no
  fixed port to take over.
- **Capability & failure rules:** `--replace` requires the runtime service's
  `groups.start.replace` capability (an older host refuses and names
  `oberth runtime service restart` and `oberth kill <port>`). Takeover uses the
  same identity-checked kill path as `oberth kill <port>`; if the holder cannot
  be stopped, listener observation is blind or bind-denied, or the port remains
  occupied afterward, the service fails with `port_occupied` and no process is
  started.
- **Human decision boundary:** always inspect `port_holder` first. Use
  `oberth up --only <service> --replace --wait --json` only for a stale
  unmanaged process belonging to this project/build; never take over an
  unrelated foreign process without explicit human decision.

Use `up --wait` (or `--ready`) when readiness matters. It waits for listeners
and configured health checks; a portless worker is ready when its run is active.
Use `--force` only when a graceful stop failed and the person asked for it.
Use `logs --follow` for a live log stream. A port is accepted for scripts, but
an ambiguous listener must be narrowed with `--ip ADDRESS`. `logs <service>`
reads the current run's segment of an append-only service log, not the whole
file; `--run current` pins the generation explicitly and also works offline for
a service log file. If the JSON carries `run_start_unknown: true`, the lines may
include earlier runs — say so before interpreting them.

Use `oberth kill` only for a named port or PID, or for the explicitly requested
all-listener exception. It is not a replacement for `down`.

Keep facts separate from guesses. A missing or ambiguous service or port result
is actionable output. It is not permission to scan the whole machine.

`oberth start -- <command>` expands `${<name>.port}`, `${<name>.url}`, and
`${worktree}` in its arguments from this worktree's address book (services,
`machine:`, and `workspace:`), using the actual port for `port: auto`. A
declared but currently unaddressable reference fails the command instead of
passing `${...}` through. Bare `${port}` / `${url}` expand only with `--port`.
Use `up` for manifest services; `start` is the explicit single-command entry.

## Worktree identity and cleanup

`status --json` publishes `worktree.identity`, the same value `${worktree}`
expands to. Use it to name per-worktree data (`app_<identity>`,
`.data/<identity>`).

`oberth worktrees [--gone] --json` is a read-only overview joining the
worktree identity ledger with live Runtime World facts when available. Each row
carries `identity`, `root`, `group`, `exists`, and `last_seen`, plus live
overview fields (`branch`, `status`, `running_services`, `declared_services`,
`ports`, `health`, `open_alerts`) when observed. Ledger rows remain after a
checkout is deleted or moved, and `exists` is re-checked from the filesystem on
every read. `--gone` keeps only checkouts that no longer exist.

If the CLI or MCP worktree list includes `state_inventory_error`, treat state
branch ownership as unknown even for an empty list. Check the local `unit.json`
records and snapshot references, then retry the read before considering cleanup.

- It never deletes ledger rows, databases, data directories, or running
  processes. Deleting a worktree's data is the person's action.
- With no runtime service running and no database yet, it returns an empty list;
  it does not start a runtime service or create a database.
- To stop services whose checkout is gone, use
  `oberth down --identity <wt_…>`. The value comes from `worktree.identity` or
  `oberth worktrees`. `down --worktree PATH` does the same while the directory
  exists. Neither can be combined with a project name or manifest path.
- An unknown identity is `not_found`. An explicit identity with nothing to stop
  is a successful empty stop, not an error.
- A project name is a group scope. If two checkouts share a group name,
  `down <project>` and an explicit identity return `ambiguous`; use `kill` by
  port or PID instead of guessing which one to stop.

## Failure reasons and next steps

The full `status --json` publishes the evidence under `worktree.services[]`:
`last_exit.reason` (and its exit code), `last_exit.port_hint` /
`last_exit.port_holder` for a port conflict, `health_status` (with `status`,
`code`, `reason`, `observed_at`), `log_path`, `manifest_hash` /
`runtime_spec_hash`, `manifest_runtime_mismatch`, and
`code_changed_since_start` (with `code_changed_files`, `code_hint` and
`code_head`). Read those fields before choosing a next step.

`manifest_hash` and `runtime_spec_hash` are fingerprints, not paths: when they
differ, the process is running an older declaration and a restart re-applies
the current one. `code_head` is the commit the run started from; it is absent
outside a Git checkout, which means unknown, not "no change".

In the brief view the same failure is `services[].exit_reason` and
`services[].exit_code`, the health verdict is `services[].health.status` (the
full document names it `health_status`), and the next step is
`services[].hint`; the `last_exit.*` and `exits[]` shapes belong to the full
document. Read one shape, not both.

| Evidence | Meaning | Next step |
|---|---|---|
| `start_failed` | The command could not be started (missing executable, unusable cwd, or outside the home boundary). | Check `cmd` and `cwd`. There is no process log because no process ran. For `outside_home`, pass `--allow-outside-home` only when the person asks; otherwise report the refusal and its hint. |
| `crashed` (non-zero exit) | The process ran and exited; the cause is in its output. | `oberth logs <service> --once --json --run current --first-error`, fix the generated file, data, or command the line names, then `up` again. |
| `crash_loop` / `repeated_crash` | The service crashed repeatedly (counted over 10m; `restart_thrash` over 5m). | Inspect `oberth logs <service> --once --json --run current --first-error` and `diagnosis.root_causes[]` (`safety: read_only`); fix the root cause before restarting instead of looping `up`/`restart`. |
| `port_occupied` | The declared fixed port is owned by another process. `worktree.services[].port_holder` / `last_exit.port_holder` names the holder at read time. | Inspect `port_holder` first. For a `previous_run`, use `oberth restart --only <service>`. For a sibling worktree or container listener (`pid <= 0`), never kill or replace it; use `port: auto` or an isolated port. For a stale same-project unmanaged host listener, use `oberth up --only <service> --replace --wait --json`. For an unrelated foreign listener (`safety: human_decision`), never kill/replace or edit `oberth.yaml`; report the port and `port_holder` so the person decides. |
| `ready_timeout` | The process started but did not listen or pass `health:` before the deadline. | Read its log; check the bind address, port, and health declaration. Fix the input, then `restart --only <service>`. An already-running instance is not stopped by this timeout. |
| `dependency_not_ready` / `dependency_timeout` | A declared `depends_on` dependency did not resolve or become ready. | Read the **dependency's** log (`oberth logs <dependency> --once --json`), fix the dependency first, then `up` the dependent. The failure hint names the dependency. |
| `stopped` / `exited` (code 0) | Normal stop or clean exit, not a failure. | Report the state; do not "recover" it. |
| `health_status.status: fail` in the full document, `health.status: fail` in the brief (with `code`/`reason`) | A listener exists but the declared health probe failed. | Read the log; for an HTTP path check the route, for `{tcp: port}` confirm the port matches the declared `port`, for `{command: ...}` run that command in the service cwd and read `reason`. Fix it and `restart --only <service>`. |
| `manifest_runtime_mismatch: true` | The running process predates the current manifest. | `oberth restart --only <service>`. Do not kill by PID. |
| `code_changed_since_start: true` | The source under `sources:` changed after this run started, so the process is still executing older code. `code_changed_files` is the count when known; `code_hint` names the restart. | `oberth restart --only <service>`, then re-read status and confirm the field is `false` before trusting an unchanged HTTP result. A missing field is unknown, not "unchanged". |
| `machine:` entry `listening: false` | A read-only dependency is not listening. Check `machine[].listening_known` first: `false` means the table cannot see the port's owner, so report unknown; only `true` makes the absence a fact. | Report the fact, or the unknown. `up`/`down` never operate `machine:` entries. If no declared service `depends_on` it, stop here. |
| `outside_home` | The worktree is outside `HOME` and was not allowed. | Ask the person; `--allow-outside-home` is their decision, not a default fix. |

Rules for using the table:

- Match the **current** run. An old exit record left by `down` is not evidence
  that this `up` failed.
- When the reason names a dependency, read the dependency's log. The dependent
  may have no log because it never started.
- An `observation_*` error is a **command** error, not a `last_exit.reason`.
  Do not look for it in this table and do not restart services to "fix" it.
- Do not edit `oberth.yaml` to work around a failure. Drafting and adoption are
  a human choice; see [manifest.md](manifest.md).
- Do not kill by PID or port unless it is this project's own service and `down`
  failed. A named `kill` still needs the existing approval boundary.
- After a fix, use `up --wait`, refresh `status --json --brief`, and report the
  observed facts rather than "it should work now".

`worktree.services[].port_holder` is published directly in both full
`status --json` and `status --json --brief` whenever a declared service's own
live run does not hold its port — both when running with another process/run
owning `port_actual`, and when stopped/ended while a process still answers on
its declared port (so `stopped` or `ended` is never misread as "the port is
free"). It has `port`, `pid`, `command`, and `kind`; a managed run adds
`group`, `name`, and `run_id`, and a readable row can add `cwd` and
`bind_address`. `kind` is `oberth_run` (started by option-berth, possibly in
another worktree), `previous_run` (an earlier generation of this service),
`worktree_listener` (attributed to a worktree without a managed run), or
`unknown`. `last_exit.port_holder` (for `port_occupied`) and `up --json`'s
`services[].port_holder` carry the same shape, covering only the service's own
port, not the machine's port table. When the snapshot did not show another
owner, the field is absent: that means "not observed at read time", not proof
that option-berth started the listener or that the port is free.

`status --json` also publishes `exits[]`, the last five ended runs newest
first; it is history, not the current failure set. Use
`worktree.services[].last_exit` for the current facts. A failure record can
carry `exits[].hint`, the deterministic next step (the same hint as
`groups.start`), present only when a log file exists. `exits[].ports` lists
ports the ended run still held, so an exited run usually has an empty array.

`up --json` and `restart --json` publish `services[].ready` as a CLI
annotation, not a runtime service fact. With `--wait` (or `--ready`), both `up`
and manifest `restart` wait for listeners and any declared `health:` checks and
set `ready: true` once confirmed; without `--wait`, a `started` service carries
`ready: false`, and `skipped` / `failed` omit the field (`restart --run` is for
ad-hoc runs and does not accept `--wait`). `false` means "readiness not
confirmed", not failure: branch on `state` and `reason`.

## Resources and start budgets

A running service can publish `stats` (`cpu_percent`, `memory_rss_bytes`,
`thread_count`, `uptime`, `state`, `connections`). A listenerless worker gets
its root process's sample too, so a missing `stats` means **unknown**, not zero.
`worktree.resources` summarizes the services that have samples
(`cpu_percent`, `memory_rss_bytes`, and `services` as the contributing count);
it is absent when nothing has a sample, and `services` may be smaller than
`worktree.running_services`. Do not report "0% CPU" from an absent field.

Waiting for readiness uses each service's own `ready_timeout`; a dependency
waits on the largest budget among the dependencies it declares, not on its own.
When `up --wait` gives up, the started run is stopped and recorded as
`ready_timeout`; an already-running instance is never stopped by this timeout.

## Command errors

An error is a single object, `{"error":{"code":"...","message":"...","hint":"..."}}`;
diagnostics belong on stderr. Branch on `code`, not on the message text. The
stable codes are:

| Code | Meaning |
|---|---|
| `invalid_params` | A request or option is malformed. Fix the call; do not retry it unchanged. |
| `invalid_config` | The manifest or configuration could not be loaded. Read `detail`; it names the file and location. |
| `not_found` | The named worktree, service, port, or record does not exist. Do not widen the search to the whole machine. |
| `ambiguous` | The selector matched more than one target. Narrow it with a name, `--ip`, or a full id. |
| `permission_denied` | The operating system refused the action. Report it and the hint; do not retry blindly. |
| `timeout` | The operation did not finish in time. Refresh `status --json --brief` before assuming it had no effect. |
| `runtime_service_busy` | Another runtime service or a previous host owns the storage. Read through the active matching runtime service; stop the previous host explicitly before switching. Do not open a second writer. |
| `runtime_service_unavailable` | The command needs the runtime service and none is running. Start it in a normal terminal with `oberth runtime service run --detach`, or omit the flag that requires the host. |
| `internal` | An unexpected engine failure. Report `detail` and `hint`; do not translate it into a service failure. |
| `observation_empty` / `observation_unrecognized` / `observation_incomplete` / `observation_blind` / `observation_bind_denied` | This process cannot produce a trustworthy listener table. See the next section. |

An `observation_*` code is not a service `last_exit.reason` and not proof that
the manifest is wrong.

## Observation and agent sandboxes

`status --json --brief` and the full `status --json` both publish the same top-level `observation`:

```json
{"state":"bind_denied","code":"observation_bind_denied",
 "detail":"...","hint":"...","checked_at":"..."}
```

Read it before treating `ports` as complete. The fields mean:

| `observation.state` | Meaning | What to do |
|---|---|---|
| `observable` | The collector saw its own self-probe listener. | `ports` and `port_actual` are usable. |
| `partial` | Some rows were unreadable. The published rows are facts; unreadable ports are unknown. | Use the published rows. Do not fill in or assume the missing ports. |
| `blind` | The process can bind a port but cannot see its own listener. | An empty listener list is not evidence that nothing runs. Move the check outside the sandbox. |
| `bind_denied` | The process cannot bind a local port at all. | Services started from this process cannot listen either. Move the check outside the sandbox. |

On macOS 27 the collector may fall back to `lsof`. That round is still
`observable` for this process's own listener, and it names the collector in
`observation.source`:

```json
{"state":"observable","source":"lsof","detail":"...","checked_at":"..."}
```

A non-empty `observation.source` means the table is narrow: it cannot see
sockets owned by other users, so a port missing from it is unknown, not free.
Do not report a `machine:` dependency as down from absence in that round. Read
`machine[].listening_known`: `false` means unknown; `true` with
`listening: false` means the absence was observed.

When `runtime_service.observe_sources` is greater than 1, the runtime service may
union several collector tables in one round. That round publishes
`observation.sources`, the names of every collector that contributed (for example
`["netstat","lsof"]`), and leaves `observation.source` empty. A port missing from
the union is still unknown unless every listed collector can see other users'
sockets; the same `machine[].listening_known` rule applies.

The same round gives every row `ports[].source`, the collector that produced it.
The rungs cover different sockets, so a row of a merged table is only weighable
with the name of the table it came from. A row from a single-collector read has
no `source`; that round's one collector is `observation.source` instead.

`observation.degraded_since` is the RFC 3339 time this degradation began; it is
absent while the observation is fully healthy. `observation.recovered_at` is the
first healthy check after a degradation and stays until the next one.
`checked_at` is when this observation was taken, not when the degradation began.

The matching stable error codes appear in command errors, `up --wait`, `logs`,
and `doctor`:

| Code | Meaning | Bounded next step |
|---|---|---|
| `observation_empty` | The collector exited 0 but printed no listening table. The self-probe decides whether this is an empty machine or a blind process. | Run `oberth doctor --only listener_observation`; if it is blind, retry outside the sandbox. |
| `observation_unrecognized` | The output had no table header this build recognizes. This is a format or version problem. | Upgrade option-berth, or report the header line. A sandbox change is not the first fix. |
| `observation_incomplete` | Some output rows could not be decoded. Readable rows are published and `observation.state` is `partial`; unreadable ports stay unknown. If the command could not finish at all, it still fails. | Keep the readable rows, do not treat missing ports as free, and retry outside the sandbox if `doctor` agrees. |
| `observation_blind` | The self-probe can bind a local port but cannot see its own listener. | Retry outside the sandbox or run `doctor --only listener_observation`. Never conclude "nothing is running". |
| `observation_bind_denied` | The self-probe cannot bind a local port. | Retry outside the sandbox or allow option-berth's network access. Do not start services from here. |

A coding-agent sandbox is the usual source of `observation_bind_denied`
(Codex's seatbelt, Claude Code's sandbox, Cursor's `--sandbox`) and can also
produce `blind` or `empty`. In that situation:

- `status` still exits 0 with the declaration, service runs, log paths, and
  recent exits. `ports` is empty and `port_actual` is `null`; that is a partial
  answer, not a failure to read the project. Say what you know and what you
  cannot confirm.
- `up --wait` returns the observation error immediately and keeps the run it
  just started. It does not wait for the full timeout and then stop it.
- Write commands that would auto-start a runtime service run the self-probe
  first and refuse to create a runtime service from a blind process. The hint
  names `oberth runtime service run --detach`; that command belongs in a normal
  terminal, not in the sandbox. Do not start a runtime service from the sandbox
  yourself.
- `logs <service>` still reads the managed run's registered `log_path`; it does
  not depend on the listener table.
- `--no-runtime-service` makes fact reads collect locally. It does not make a
  sandbox able to see listeners. An active owner holds the store exclusively:
  the direct read then fails with `runtime_service_busy`, never empty history.
  Omit the flag to read through the matching runtime service.
- `oberth doctor --only listener_observation` binds a real local port and
  reports `observable`, `blind`, or `bind_denied` with the same collector. CLI
  mode also checks the runtime service's own observation.
- Do not parse `internal`, do not retry the identical command, and do not ask
  the person to run the whole task again inside the sandbox. The code and hint
  are the contract; the next step is outside the sandbox.
