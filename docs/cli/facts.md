# Runtime facts

English | [中文](facts.zh.md)

What is true right now: declarations, runs, listeners, health and exit history. Every command on this page only reads; none of them starts or stops a service. The fields an agent branches on are listed in [agent-facing JSON fields](json.md).

## oberth status [path] [--json] [--no-mark] [--only services] [--brief]

`oberth status --json --brief` is the usual machine read: `--json` with `--brief` drops manifest
copies, git, drafts and the change ledger while keeping runtime facts agents branch on.

Reads a worktree's complete current state: the services the manifest declares, run records, listener
facts, the most recent exit reason and the git summary. When path is omitted the current directory is
used. The command only leaves a "last look" marker in its own state file, and a second run lists the
factual changes in changed; --no-mark reads without moving the marker.

`--only api,worker` keeps only those services and the transitive closure of their `depends_on`.
Service/port changes in `ports[]`, `exits[]`, and `changed` narrow along with it, while `machine:`,
`runs` (which names non-manifest runs), and the git summary stay unchanged. Names must already be
declared: an unknown name returns `not_found` listing available services, and an empty name is an
argument error. Filtering runs after the full snapshot and the "last look" marker are written, so
partial views never corrupt the next diff baseline. Code comparison runs only for the selected
services.

`--brief` keeps only runtime facts: the state of services and dependencies, `pid` and `run_id` for
running services, declared/actual ports,
health results, the current exit reason and next step, code changes (`code_changed_since_start`,
`code_changed_files`, `code_hint`), the executable facts (`executable_path`,
`executable_modified_at`, `executable_changed_since_start`), and listening ports plus `observation`.
It does not output `git`, `drafts`, `changed`, or the per-service manifest fields; use the full `status`
when you need those.

Per-service facts appear only when they exist: `health` when a health verdict was observed,
`port_actual` while a listener is known, and `code_changed_since_start` when the run has a readable
start snapshot. Absent means unknown or not applicable (a down service has no `health` or
`port_actual`), never a negative result; read `running` before those keys.

A service carries `port_holder` whenever its own live run does not hold its port, in both full and
`--brief` output. For a running service, it names the other run or unmanaged process listening on
`port_actual`. For a stopped service, it names the process still answering on the declared port
(after a crash, stop, unrecorded ending, or before start), preventing `stopped` or `ended` from
being misread as "port free". It uses the same `port`, `pid`, `command`, and `kind` shape as a
failure record (plus `group`, `name`, `run_id` when managed). Absence means the snapshot saw no
other owner, not proof that option-berth started the listener.

A service's `last_exit.reason` distinguishes an ordinary crash (`crashed`), a fixed port held by
another process (`port_occupied`), and a failure before command launch (`start_failed`).

A recorded run whose process disappears while no runtime service is watching (host stopped, or run
outlived a crash) receives terminal reason `ended_unobserved`. The ending is known while the exit
status is not, so `code` is `-1` and must not be read as a process status. `at` records when the
host noticed the ending (empty with no host). The ending marks the newest generation so older
crashes under that name do not resurface; the next runtime service start persists it and clears the
mirror entry.

Under `port_occupied`, `last_exit.port_hint` is the port this run was told to bind, and
`last_exit.port_holder` describes the process still holding that port at read time: `port`, `pid`,
`command`, `kind`, with `group`, `name`, `run_id` additionally for a managed run and `cwd` and
`bind_address` when readable. `kind` is `oberth_run` (a run started by option-berth, possibly from
another worktree), `previous_run` (an earlier generation of the same service), `worktree_listener`
(belonging to some worktree but with no managed run), or `unknown` (no worktree ownership). It checks
only the failing service's own port, not a machine-wide port table; when the holder has already
released it or is not currently observable the fields are absent, and absent means "not seen at read
time", not "the port is free".

Human output opens with a header showing the worktree name, branch, root path, and health verdict
(`healthy`, `drifted`, `broken`, or `idle`) paired with a one-cell status glyph (`●`, `▲`, `✗`,
`○`). Fixed-width English column labels (`link`, `help`, `services`, `depends on`, `listeners`,
`resources`, `code`, `failed`, `diagnosis`, `next`, `drafts`, `last look`) align by terminal display
width.

In the full human view only, two summary rows sit below the header: `link` renders
`Worktree ──●──▶ Runtime (...) ──●──▶ Agent (...)` (showing runtime scanner status and agent hook
delivery, plus `oberth runtime service run -d` when offline or
`oberth hooks install --agent detected --global` when unwired), and `help` summarizes declared running
services, failures, root causes, open/resolved notes, and hook deliveries. `--brief`,
`--json`, and `oberth runtime inspect` skip this bridge read completely.

Each declared service prints on its own line with a one-cell status glyph (`●` clean, `▲` starting /
stale / held port, `✗` failed, `○` idle), state word (legible under `NO_COLOR`), declared port (or
`no port` / `auto port unassigned`), and live facts. If another process holds its port, the row says
so inline (`port 8088 held by java -jar app.jar (pid 1234) · ownership unknown`). When listener
observation is narrow, ported services show `port check limited (lsof)` so absence is never misread
as free.

The `listeners` row covers every listener not owned by a running declared service: ad-hoc runs with
ports (`8082 (run finance-web)`), portless runs with PIDs (`worker (run, no port, pid 1234)` so
`kill` can target them), and unowned listeners (`9090 (unowned: node, pid 1234)`). The `resources`
row reports `N declared running`.

The `failed` section lists each failed service's most recent exit only while it remains `last_exit`
(older exits remain in `exits[]`; normal exits and stops never appear here, even after a forced
stop). Port-conflict failures print holder details inline, and `oberth logs <service> --once`
appears as the next step (and JSON `exits[].hint`) only when a real log file exists.

`worktree.services[]` carries `health_status` (`status`, `code`, `reason`, `observed_at`). When a
running service declares `health:` before its first probe completes, `health_status` is
`{status: unknown, reason: pending}` with no `observed_at`; stopped services carry no verdict.
`health` is the canonical declaration (HTTP path, `tcp:<port>`, or `command:<cmd>`), and
`prepare_inputs` is the declared file list (empty array when omitted).

While a start is in flight, `worktree.services[].starting` exposes instantaneous phase facts
(`phase`: `waiting_dependency`, `prepare`, or `spawning`; `started_at`; `ready_timeout`;
`elapsed_ms`; `waiting_on`; and `last_prepare_ms`). It is ephemeral (not persisted, does not count
as `running`, disappears once the run registers or the host restarts) and is copied into `--brief
--json`. Human output renders
`starting · <phase> · for <elapsed> · budget <ready_timeout> · waiting on <dependencies…>` (showing
`for <1s` under one second and omitting `waiting on` when empty).

Running services carry `stats` (`cpu_percent`, `memory_rss_bytes`, `thread_count`, `uptime`, `state`,
`connections`). A service with a listener samples from the listener row; a portless worker samples
from its running root process, so a worker no longer lacks resource data just because it holds no
port. When there is no sample the fields are absent, meaning **unknown**, not 0.
`worktree.running_services` is the number of declared services that are running; it does not count
runs the manifest does not declare. Read `worktree.ad_hoc_runs` and `worktree.unowned_ports` for the
listeners those runs and processes hold. `worktree.resources` is the worktree aggregate of the
declared services' samples (`cpu_percent`, `memory_rss_bytes`, `services` being the number of
contributing samples). The aggregate appears only when at least one service has a sample and makes
the difference between `services` and `running_services` explicit; with no samples it is absent and
never uses 0 to impersonate a measurement.

Running services also carry `manifest_hash` and `runtime_spec_hash`; when they differ,
`manifest_runtime_mismatch` is `true`, meaning the process came from an older manifest and should
be restarted with `oberth restart --only <service>`. The hash covers executable declarations
(command, cwd, ports, health, dependencies) and excludes environment values and `sources:`.

`status` compares the files under `sources:` with the startup snapshot.
`code_changed_since_start` is `false` for matching contents and `true` for differences.
For differences, read `code_hint` and, when available, the exact `code_changed_files` count.
`code_head` records the startup commit inside Git. Both `status` and `groups.code` report
**unknown** (absent or null) when the sources are unreadable, the snapshot lacks directory
identity or the service working directory was replaced at the same path. A new run can
record a baseline on a filesystem that provides directory identity.

`executable_path` names the program started by the engine. For a regular file,
`executable_modified_at` gives its current modification time. `executable_changed_since_start`
is true when that time exceeds the reported start time by more than one second.
A missing or non-regular file leaves the comparison unknown. Source contents and timestamps
alone cannot tell which build a process loaded or whether a hot reload succeeded.

When the listener table cannot be trusted (for example an agent sandbox refuses system introspection),
`status` still returns the manifest, services, run records, log paths and recent exits; the top level
carries `observation` (`state`, `code`, `source`, `sources`, `detail`, `hint`, `checked_at`,
`degraded_since`, `recovered_at`). When fully blind, `ports` is
empty and `port_actual` is null; when some lines are unreadable, `ports` contains only the readable
lines, ports that were not read are not in it, and `observation.state` is partial. `up --wait` returns
an observation-class error immediately when a selected service needs listener/health observation and it is not observable, and keeps the run it
just started, instead of waiting out the full timeout and then stopping it; `logs <service>` still
uses the log path registered by the run for managed services and does not depend on the listener
table. Write commands that need to auto-start the runtime service ask the installed user-level service
unit first; without one they run the self-proof probe, and when
blind they refuse to create a runtime service from the current process, suggesting that
`oberth runtime service run --detach` be run in an ordinary terminal.

While system observation is busy, known run/worker state may be published independently. If the last listener batch has expired, `observation.state` is `partial`, code is `observation_incomplete`, and source is `runtime_registry`; missing ports and `machine` availability remain unknown, not free or stopped. A no-port worker without a health check may become ready from its exact run identity alone. Other readiness and forced control paths do not treat this fallback as a fresh listener observation.

The JSON top level always contains:

~~~json
{
  "scope": {"kind": "worktree", "name": "demo", "root": "/work/demo"},
  "worktree": {"name": "demo", "identity": "wt_0123456789ab", "services": []},
  "ports": [],
  "git": {"snapshot": {}},
  "drafts": [],
  "exits": [],
  "changed": {"at": "..."}
}
~~~

The full document's `git.files` holds at most 100 entries; `files_total` is the total before
truncation, and `files_truncated` being true means the list is only a prefix. Use native `git status`
or `git diff` for full file lists or line-by-line patches.

`--brief --json` is a separate, brief document:

~~~json
{
  "scope": {"kind": "worktree", "name": "demo", "root": "/work/demo"},
  "worktree": {"name": "demo", "identity": "wt_0123456789ab", "branch": "main",
    "running_services": 1,
    "resources": {"cpu_percent": 1.2, "memory_rss_bytes": 104857600, "services": 1},
    "services": [
      {"name": "api", "running": true, "pid": 64530, "run_id": "api-run-1",
       "port": 3000, "port_actual": 3001,
       "health": {"status": "ok", "code": 200},
       "code_changed_since_start": true, "code_changed_files": 2,
       "code_hint": "oberth restart --only api",
       "executable_path": "/work/demo/bin/api",
       "executable_modified_at": "2026-10-31T10:00:30Z",
       "executable_changed_since_start": false,
       "stats": {"cpu_percent": 1.2, "memory_rss_bytes": 104857600}},
      {"name": "worker", "running": false, "exit_reason": "crashed", "exit_code": 1,
       "hint": "oberth logs worker --once"},
      {"name": "cache", "running": false,
       "starting": {"phase": "waiting_dependency", "started_at": "2026-10-31T10:00:00Z",
                    "elapsed_ms": 130000, "ready_timeout": "3m0s",
                    "waiting_on": ["db"], "last_prepare_ms": null}}
    ],
    "ad_hoc_runs": [
      {"name": "finance-web", "run_id": "run-7", "group": "demo", "pid": 64530,
       "cmd": "yarn dev", "cwd": "/work/demo/web",
       "started_at": "2026-10-31T09:00:00Z", "ports": [8082]}
    ],
    "unowned_ports": [
      {"port": 9090, "pid": 55120, "command": "python3 -m http.server 9090"}
    ]},
  "ports": [3000, 3001],
  "machine": [{"name": "redis", "port": 6379, "listening": true, "listening_known": true}],
  "exits": [{"run_id": "...", "name": "worker", "reason": "crashed", "code": 1,
             "exited_at": "2026-10-31T09:00:00Z", "hint": "oberth logs worker --once"}]
}
~~~

`worktree.manifest_missing` is present and `true` only when no `oberth.yaml` declares this worktree, so
an empty `services` means "nothing to read" rather than "nothing declared". The full document says the
same thing as a null `config_path`; the brief drops the path, and without the flag a brief reader
cannot tell a checkout waiting for `oberth init` from a configured, idle one. The key is absent when a
manifest exists.

`worktree.ad_hoc_runs` attributes every listener not already named by a running declared service,
plus every live portless run started in this worktree. Identity is `run_id`, not name: ad-hoc
`oberth start` runs, stale generations sharing a service name, extra ports on declared services,
and portless runs owned by option-berth all appear here with `name`, `run_id`, `group`, `pid`,
optional `cmd`/`cwd`/`started_at`, and sorted `ports` (empty array when portless).

`worktree.unowned_ports` holds the remaining listeners with no option-berth run (`port`, plus `pid`
and `command` when readable). Together, declared `port_actual`, `ad_hoc_runs`, and `unowned_ports`
account for every entry in flat `ports`. A declared service's port held by an unmanaged process
appears in both `port_holder` (what it means for that service) and `unowned_ports` (who holds it);
owned runs are never duplicated in `unowned_ports`.

`worktree.identity` is exactly the value `${worktree}` expands to in the manifest. It is derived from
the checkout's canonicalized root path, so the same checkout reads the same value every time; when a
human or an agent wants to connect to this worktree's database with `psql`, they read this field
directly to compose the database name instead of computing a hash themselves.

`changed` is absent on the first run. `ports` is the raw listener array for script checks, not a
whole-machine port radar. `runs` lists every live run this worktree owns (manifest or ad-hoc,
ported or portless, projected into `ad_hoc_runs` in `--brief`): `null` means unreadable, while `[]`
means zero live runs.

`exits` is the newest-to-oldest history of the last 5 finished runs (current failures live in
`worktree.services[].last_exit`). Exited runs keep `exits[].ports` empty; conflicting ports appear
in `port_hint` and `port_holder`, with a deterministic `hint` when a log file exists. Live declared
services also include `pid`, `run_id`, `started_at`, and `log_path`.

When faults or drifts exist, full `status` and `--brief` add a `diagnosis` object (`healthy`,
`summary`, `root_causes[]`, `drifts[]`, `loops[]`, `next_actions[]`) matching the Runtime World
shape, scoped by `--only` when passed. Even when a checkout has no `oberth.yaml`, `status --json`
returns live reality instead of failing with `not_found` (unless `--only` requests named services).
When the checkout (or its primary repository) contains a root or shallow nested Docker Compose
file, full `status --json` and `--brief` also attach read-only `external_containers[]` (running and
exited containers attributed to this worktree or a `sibling_worktree`), `port_conflicts[]` (declared
ports occupied by `external_host`, `sibling_worktree`, or foreign containers), and
`compose_hazards[]` (fixed `container_name` or fixed host port conflicts in a linked worktree)
without taking ownership of those containers.

### `--watch` (`-w`) and `--interval <duration>`

`oberth status --watch` (`-w`) runs a live-refreshing human dashboard at `--interval <duration>`
(default `1s`, minimum `250ms`), reusing the same `status` read with `mark=false` so watching never
moves `seen-cli.json`. The top bar displays the worktree, branch, health verdict, local clock, and
key hints (`q quit · r refresh`). Below it, a carrier-pigeon communication track spans `WORKTREE`,
`OBERTH`, and `AGENT` with a one-line status packet: the pigeon flies while the link is active or
within `4s` of an observed transition, perches when calm, and switches to `alert` whenever a root
cause, current failure, or critical open note exists. The dashboard then shows the `help` strip
(including hook session count when non-zero), aligned service rows (capped at 10, plus `depends on`
when `machine:` is declared), active root causes, current failures, open notes, and a `recent` feed
displaying up to 4 newest-first transitions from a bounded 5-event session ring.

On an interactive TTY, `--watch` enters the alternate screen with a hidden cursor and restores both
on exit; `q`, `Esc`, and `Ctrl-C` exit cleanly, and `r` refreshes immediately. When stdout is not a
terminal, it emits one plain frame per interval without alternate-screen or raw keyboard control
until interrupted. Combining `--watch` with `--json`, passing `--interval` without `--watch`, or
setting `--interval` below `250ms` fails with an argument error (exit code `2`).

## oberth runtime inspect [path] [--json]

Reduces the same facts `status` reads (declarations, runs, listeners, health, and code identity)
into one Runtime World document (`oberth.runtime.world/v1`). `seq` orders reductions, `observed_at`
is clock time, and `revision` is a deterministic SHA-256 prefix excluding the clock, so unchanged
facts keep the same revision. It reads through the runtime service when available and locally
otherwise. `coverage` (`observable`, `partial`, or `blind`) prevents blind rounds from appearing as
idle, and `health` summarizes the worktree (`healthy`, `starting`, `drifted`, `degraded`, `broken`,
`idle`, or `blind`).

Each row in `services[]` carries `state` (`ready`, `starting`, `degraded`, `crashed`, `crash_loop`,
`port_conflict`, `blocked_by_dep`, `stopped`, `unobserved`), `blocked_by`, `drifts`, and
`first_error`. Drift kinds are `code_stale`, `binary_stale`, `manifest_stale`, `port_occupied`,
`unowned_listener`, `health_failing`, `ready_timeout`, `service_crashed`, `start_failed`,
`repeated_crash`, `dependency_blocked`, `state_branch_broken`, and `state_branch_budget`.

`diagnosis` turns those observations into causes:

- `healthy` and `summary` answer "is anything wrong" in one line.
- `root_causes[]` names each cause by `id`, `service`, `kind`, and `severity`, with `summary`, `impacted` services, `evidence`, `first_error`, and executable `command`, plus layered blast-radius metadata (`optional`, `dependents`, `isolated_leaf`, `focus_relation`). Cascading, focused, or port-serving failures remain `critical` (`health: broken`), whereas an isolated portless or `optional: true` leaf with zero dependents degrades to `warning` (`health: degraded`) and sorts behind primary or focused causes.
- Each service blocked by a port holder gets its own root cause (`port_occupied` after a failed bind, `unowned_listener` when stopped while its port answers). A previous generation of the same service recommends `oberth restart --only <service>`. A sibling worktree or a container listener (`pid <= 0`) keeps `safety: human_decision` and recommends `port: auto` or an isolated port instead of `oberth kill`. Only an unowned external host process keeps `command: oberth kill <port> && oberth up --only <service> --wait`.
- When the manifest declares `state:` resources (or a worktree state unit exists on disk), `state_branches[]` carries their read-only runtime observations (`state`, `driver`, `mode`, `compute`, `port`, `pid`, `budget_status`, `detail`). A broken or unexpectedly stopped state branch required by active or failing services becomes the root cause (`service: "state:<name>"`, `kind: state_branch_broken`) with affected downstream services collapsed into `impacted`; suspended/stopped branches on a quiet idle worktree emit no fault, and `budget_status: exceeded` surfaces as a non-fatal `state_branch_budget` warning drift.
- `impacted` includes active direct and transitive consumers even when they still serve requests. Only `blocked_by` indicates that a dependency explains a service failure. If the manifest or branch metadata cannot be verified, referenced branches report `state: unknown`. Check `oberth state status --json` before changing a running service.
- `drifts[]` and `loops[]` record anomalies (`crash_loop` over a 10-minute window; `restart_thrash` over a 5-minute window).
- `next_actions[]` ranks next steps with `priority`, `safety` (`read_only`, `local_restart`, or `human_decision`), `service`, `summary`, and `command`.

~~~json
{
  "schema": "oberth.runtime.world/v1",
  "seq": 42,
  "observed_at": "2026-10-31T10:00:00Z",
  "revision": "9f2c1a7d4b0e112233445566",
  "worktree": {"identity": "wt_0123456789ab", "group": "demo", "root": "/work/demo",
               "branch": "main", "config_path": "/work/demo/oberth.yaml",
               "manifest_present": true},
  "coverage": "observable",
  "health": "broken",
  "services": [
    {"name": "api", "state": "ready", "ready": true, "running": true},
    {"name": "worker", "state": "crash_loop", "ready": false, "running": false,
     "drifts": [{"kind": "repeated_crash", "severity": "critical",
                 "summary": "worker crashed 3 times in 10m",
                 "command": "oberth logs worker --once"}],
     "first_error": "Traceback (most recent call last): ..."}
  ],
  "machine": [{"name": "redis", "port": 6379, "listening": true, "listening_known": true}],
  "diagnosis": {
    "healthy": false,
    "summary": "worker crashed 3 times in 10m",
    "root_causes": [
      {"id": "rc_9a0b1c2d3e4f5a6b", "service": "worker", "kind": "repeated_crash",
       "severity": "critical", "summary": "worker crashed 3 times in 10m",
       "evidence": ["exit status 1 at 10:00:12"],
       "first_error": "Traceback (most recent call last): ...",
       "command": "oberth logs worker --once"}
    ],
    "drifts": [{"kind": "repeated_crash", "severity": "critical",
                "summary": "worker crashed 3 times in 10m",
                "command": "oberth logs worker --once"}],
    "loops": [{"kind": "crash_loop", "service": "worker", "count": 3,
               "window_sec": 600, "summary": "3 crashes in 10m"}],
    "next_actions": [
      {"priority": 1, "safety": "read_only", "service": "worker",
       "summary": "inspect worker logs before restarting",
       "command": "oberth logs worker --once"}
    ]
  }
}
~~~

`oberth status` and `status --brief` carry the same `diagnosis` as an additive field, so one read
gives both the per-service facts and the reduced cause. The runtime service answers the same document
over RPC as `runtime.world.read` under the `runtime.world` capability (introduced in protocol `3.1.0`,
current protocol `4.1.0`); the [infrastructure reference](infrastructure.md#runtime-service-protocol-switch)
owns the version rules.

## oberth logs <service|port> [--once] [--lines N] [--follow] [--ip address] [--json] [--run current|<id>] [--first-error]

Views logs by manifest service name or port. Non-manifest names also resolve when a recorded run
carries that name (such as an `oberth start -d --name X` run listed in `ad_hoc_runs`), with
declared service names winning on collision. Ported services read that process's logs; portless
workers read their service log file.

By default `logs` prints recent lines from the current run and follows while active; `--once` reads
once and exits. Whenever a generation's start offset was recorded (online or offline), reading
stays scoped to that run so appended log files do not mix older runs in; otherwise it reads the
whole file and marks `run_start_unknown: true`. `--ip` disambiguates multi-address port bindings.
`--json --once` outputs one document:

~~~json
{"source":"/path/to/service.log","lines":["..."],"truncated":false,"service":"api","run_id":"...","pid":1234,"status":"running"}
~~~

When color is off (`--no-color`, `NO_COLOR`, `color: false`, or non-TTY stdout), the service's SGR
color codes are stripped from printed `lines` and `first_error.text` while the log file keeps raw
bytes. With color on, lines print as written; non-SGR escape sequences are never modified.

`--run current --first-error`'s document:

~~~json
{"source":"/path/to/service.log","lines":[],"truncated":false,"service":"api",
 "run_id":"...","log_offset":1234,"first_error":{"line":42,"text":"ERROR could not connect"}}
~~~

Service log files append across runs. `--run` reads only one run's slice (from its `log_offset` to
the next generation's start, or to EOF for the latest finished run) so later runs' errors never
bleed into this run. `--run current` picks a live run first and falls back to the most recently
finished one; any other value is an exact `run_id` from `status --json`. Following a finished run
prints its slice and exits. `--run` accepts service names only and cannot combine with `--ip`.

Because per-run log offsets are recorded on disk (live mirror or exit row), `--run` works without
a runtime service for service log files (listener-only logs still require a host, returning
`runtime_service_unavailable` when unreachable). Legacy records without offsets return `not_found`
suggesting a restart.

Runs that failed before starting a process behave by reason: `dependency_not_ready`,
`dependency_timeout`, and `port_occupied` have no log slice, so `--run` returns `not_found` naming
the reason and `oberth status --json`; `start_failed` reads any failed `prepare` output for that
attempt or returns the same `not_found` pointing to `oberth status --json` (and
`oberth logs <service> --once` when no offset exists). If log rotation dropped the recorded slice,
reading falls back to the file start with `run_start_unknown: true`.

`--first-error` is used together with `--run`: it locates the first matching line of that run from a
fixed vocabulary (case-insensitive error, exception, fatal, panic, traceback) and returns the line
number and the original text. It is a position, not a root-cause judgment; with no match the JSON
carries `no_first_error: true`. `--first-error` implies `--once`.

The `--run` JSON document adds `log_offset`, an optional `run_start_unknown`, and `first_error`
(`line`, `text`) or `no_first_error` on top of the original fields. Line numbers are counted from the
start of that run; when reading falls back to the beginning of the file, line numbers are counted
against the fallen-back content too, and `run_start_unknown` is the precondition for reading those
line numbers.

Follow mode uses NDJSON, each line carrying `source`, `line` and the available service and run
metadata; a one-shot read also gives `exit_code` and `reason` when the service has exited. A port that
cannot be found returns not_found; several bindings without --ip return ambiguous.

## oberth events [--json] [--once] [--worktree PATH_OR_ID]… [--repository REPO_ID]… [--workspace NAME]

Subscribes to this machine's runtime service state changes as NDJSON (one JSON object per line;
`--json` is accepted for script compatibility and leaves output unchanged). The first line is
`{"type":"state.snapshot",...}` and subsequent lines are `{"type":"state.changed",...}`.

During parallel integration work, agents subscribe along the relationships named in the task:
`--worktree PATH_OR_ID` adds sibling worktrees in the same repository, `--repository REPO_ID` is
repeatable and additive, and `--workspace NAME` joins a temporary integration scope (the first live
workspace subscriber must also pass a worktree or repository; `--once` reads one snapshot without
registering membership). Over RPC, `state.subscribe` takes
`filter: {worktrees, repositories, workspace}` with `events: true`, while `state.snapshot` takes a
single snapshot.

Snapshots and changes contain runtime fact summaries only (no commands, working directories, logs,
or env vars); run `oberth status --json` in the relevant worktree for details. Clients track `seq`
and pass `after_seq` on reconnect to replay increments when covered, falling back to a full
snapshot on expired windows or workspace membership changes (`changed: ["workspace_changed"]`).
`oberth events` reconnects automatically with the last `seq`. Older runtime services need
`oberth runtime service restart` to advertise `state.scope`.

## oberth worktrees [--all] [--gone] [--no-tui] [--json]

Lists, read-only, the `${worktree}` identities this machine's runtime service has seen, the checkout root path
each was derived from, the most recently published group name, and whether that path still exists now.
It is an identity ledger, not runtime fact: rows remain after a checkout is deleted or moved, `exists`
is re-determined against the filesystem on every read, so an identity exists again when the same path
reappears; `last_seen` is only the time of the most recent ledger write (runtime service start or group-name
change), not a heartbeat from every scan.

`--gone` keeps only identities whose checkout no longer exists, so a human or an agent can find the
databases and data directories left behind under an old identity (`app_${worktree}`,
`.data/${worktree}`). Deletion is still done by a human: the command does not delete ledger rows,
databases, data directories or running processes; to stop a service that is still running use
`oberth down --identity <wt_…>`.

When a runtime service answers, each row is joined at read time with live group facts and carries
`running_services`, `declared_services`, `status` (`running`, `partial`, or `stopped`), `branch`,
and active listening `ports` (omitted when empty). When persisted Attention notes exist for a live
or still-running worktree, the row also carries `health` and `open_alerts`. When the worktree owns
state branches under `$BERTH_HOME/branches/`, the row also joins `state_branches` and
`state_delta_bytes` at read time (reclaim gone worktrees' clones with `oberth state prune`). None of these fields are
written back to the identity ledger; when no runtime service answers (or no notes have been persisted),
the corresponding fields are absent rather than reporting `0`, so absent always means **not observed**.

If the state branch inventory cannot be read or verified, `--json`, MCP `oberth_inspect(scope="worktrees")`
and `oberth://worktrees` include a top-level `state_inventory_error` even when the list is empty.
The CLI keeps the known identities, omits branch counts and sizes, and shows gone checkouts by
default. Check the `unit.json` records and their referenced snapshots before cleanup. Retry the
read after correcting the problem. The warning disappears on a successful scan.

In human terminal output, `oberth worktrees` opens a read-only interactive TUI on a TTY with
`Active` / `All` / `Gone` tabs (defaulting to `Active` so idle deleted checkouts never bury live
worktrees, while still surfacing any gone checkout that holds running services or state branches),
incremental `/` filtering, a live detail inspector, and `Enter` drill-down into services, open
alerts, and state branches (always with `Mark: false`). Pass `--no-tui` (or pipe stdout) for the
aligned static table with width-bounded columns and middle-clipped paths, `--all` (`-a`) to include
idle gone checkouts in static output or open the TUI on the `All` tab, and `--gone` to focus on
deleted checkouts. Actionable next steps (`oberth down --identity`, `oberth state prune`,
`oberth status`) stay visible whenever live processes, orphaned state branches, or open alerts
need attention.

~~~json
{"worktrees":[
  {"identity":"wt_0123456789ab","root":"/work/demo","group":"demo","branch":"main","exists":true,"last_seen":"2026-10-30T09:00:00Z","status":"running","running_services":2,"declared_services":2,"ports":[3000,5432],"health":"healthy","open_alerts":0},
  {"identity":"wt_abcdef012345","root":"/work/old","group":"demo@old","exists":false,"last_seen":"2026-10-28T18:00:00Z"}
]}
~~~

With no runtime service, or no ledger yet, it returns an empty list; it does not start a runtime service or create a
database just to read this fact. The runtime service is the ledger's only writer: it records identities when it
scans manifests and backfills by recorded root path after a restart; read commands such as `status`
and `down` do not write the ledger.

## oberth stats [--explain] [--json] [--reset [--yes]]

Shows verified local assistance counts since installation alongside transparent, evidence-driven
estimates of saved tokens, steps, and time. Measured counts and modeled estimates are kept
strictly separate:

- **Measured facts** come only from real MCP tool calls (`oberth_inspect`, `oberth_logs`,
  `oberth_up`, `oberth_restart`, `oberth_down`), delivered agent hooks (`post-tool` and `stop`),
  and CLI `--json` calls executed on this machine, stored append-only in
  `BERTH_HOME/impact/events.ndjson` with no day or worktree cap and an open action schema. Human
  interactive CLI commands are counted separately under `human_ops` so they never inflate
  `agent_assists`.
- **Estimated savings** scale with real recorded evidence (payload bytes avoided, services
  orchestrated, root causes and downstream services collapsed, inline alerts delivered) plus
  transparent baseline weights. `--explain` prints the active baseline table and evidence rules;
  `impact:` in `config.yaml` lets you override weights for any action name or set
  `usd_per_million_tokens` to compute an optional estimated cost.
- Worktree roots are hashed before writing (never raw paths, commands, or secrets). Set
  `impact.enabled: false` or `BERTH_NO_IMPACT=1` to disable recording, or run `oberth stats --reset`
  (pass `--yes` non-interactively) to clear the ledger.
