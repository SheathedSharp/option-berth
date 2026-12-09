# Architecture and support boundaries

Use this page to locate ownership and package boundaries. For first use, see the [user index](../index.md); for extension/build steps, see [development](develop.md). Runtime facts mean observed process/listener/health/exit state, not model judgement.

Product definition: [product.md](../product.md). User interface: [cli.md](../cli.md).
This document explains the current production implementation; it does not treat past decisions,
temporary debugging or research tasks as standing requirements.

`runtimecore` owns the Oberth Runtime domain reducers and identities. `runtimesvc` owns the background host and its resources; `HostContext` is the borrowed handler/hook context (`Server.HostContext()` and `Request.HostContext`), not a second runtime domain or a second authority. Endpoint, producer, store and lease lifetimes remain owned by `Server`.

## Runtime responsibilities

**Oberth Runtime** is the worktree runtime engine; **Runtime Service** is its local background host (`internal/runtimesvc`). These are responsibility names, not a new product or Go runtime wrapper. Public host names follow the [protocol-3 switch](../cli/infrastructure.md#runtime-service-protocol-3-switch); the product name, public module, home, database schema and origin/license history are not renamed.

The internal Go layout follows these responsibilities: `internal/runtimecore` owns pure readiness/generation/projection policy, and `internal/runtimesvc` owns the background host with its `client`, `rpc`, `runsreg` and `groupstart` adapters.

Neither uses the name `runtime`, avoiding confusion with Go's standard library.

The public Go module path is unchanged; the wire/CLI contract is owned by [cli.md](../cli/infrastructure.md#runtime-service-protocol-3-switch).

`runsreg` is the live run authority. `servicefacts` reduces a captured registry/exit set; `groups.ApplyServiceFacts` adapts it and `runtimecore.Project` refreshes the same published declaration rows. `ports` is the system-observation adapter: it contributes listeners and ownership evidence, never a second service lifecycle. `groupstart`, `killer` and existing claims transactions retain execution authority.

`runtimecore.ReduceWorld` is the one reduction that turns a projected snapshot into the Runtime World (`oberth.runtime.world/v1`): per-service state, drift kinds, the sliding-window `LoopTracker` verdicts (`crash_loop` over ten minutes, `restart_thrash` over five) and the diagnosis with its safety-classed next actions. `Server.RegisterWorldObserver` hands each reduced world to in-process plugins, and `runtime.world.read` publishes the same value over RPC under the additive protocol `3.1.0`.

The deterministic notes engine is the one such plugin attached in production; the optional model client stays an agent-side consumer and never enters the host's control loop.

## Storage ownership and read routing

`Server.acquireSingleInstance` first owns the endpoint, then its `storageLease` and `store.OpenOwned` before listen or recovery.

SQLite retains one EXCLUSIVE/WAL connection across normal commits. `singleOwnerConnector` cannot reconnect after losing it.

Sidecar interlocks supplement this lease; they are not evidence that an arbitrary previous endpoint was enumerated.

The filesystem metadata gate runs before storage sidecars are created.

`Serve` installs only that claimed Store. Bad/future databases fail admission without reset. Producers and hooks finish before `closeStore`, storage leases release next, and the endpoint releases last. Early listen/recovery failure follows the same release boundary.

`runtime.storage.read` reads this same Store through context-aware queries. `cmd.storedRead` uses an existing owner online and the same read-only database offline, with no autostart, copied database or swallowed owner failure. Direct mode never secretly connects. Supported filesystems, cutover and direct-read errors belong to the [CLI contract](../cli/infrastructure.md#runtime-service-protocol-3-switch).

## Independent lifecycle publication

`scanner.RuntimeChanged` coalesces lifecycle wakeups.

Its owned worker captures registry facts without OS/process/store probes, and commits under the same publication mutex as scans.

It does not acquire the attribution or OS/health ordering gate.

A normal snapshot can therefore return known worker progress while a periodic or RPC-owned observation is busy.

An unchanged registry does not manufacture an observation failure merely because the listener cache expired.

A run projection never renews listener freshness.

When the last batch is stale, the projection explicitly marks observation partial, removes stale listener rows and marks machine dependencies unknown; absence is not port-free.

It does not generate port-down history from that loss of observation.

Readiness without a listener or health requirement may use the run fact; listener/health-dependent readiness and forced control observations retain their original observation requirements.

Snapshot callers requesting optional samples may receive only already-known samples during this fallback, not a promise of a newly collected batch.

Slow scans rebase service rows against the current registry under the commit mutex after attribution and configured health finish.

A newer run ID wins; an old generation's health/stats cannot migrate to it.

Captures and published snapshots are immutable.

The runtime worker is cancelled and joined with the existing scanner workers, not detached on timeout.

Coalesced notifications carry no persisted duplicate state.

The projection starts from declarations already published by the normal manifest index; it does not discover new roots, reload manifests or replace the initial observation/control admission path.

## One chain of facts

`worktree → manifest → service → run → runtime facts`

| Stage | Production responsibility | Boundary it must hold |
|---|---|---|
| Service facts | `servicefacts` pure reduction; `runsreg` supplies one capture; `groups` publishes the adaptation | No model judgement, no second persisted runtime truth; registering a run is not listener readiness. `port_holder` is a read-time join between an exit fact and the same listener batch; it covers only the failed service's own port, is never persisted and is not a second state source. Absence means not observed, not port-free. |
| Collection | `ports` calls the host's mature adapters, parses listeners and process identity | Failure, cancellation and incomplete scans with diagnostics cannot become "free"; a collector that cannot see every socket owner publishes its coverage, and absence from that table is unknown rather than a negative fact; a missing identity cannot widen a stop target. The runtime service's breaker for the primary collector is a policy over attempts, never evidence: a skipped attempt is published as skipped, yields exactly the table the alternatives would have yielded, and is never a reason to read absence as a fact. |
| Attribution | `groups` attributes by this round's path observation, manifest-content index and run identity | Two worktrees of the same repository never cross services; a missing path, an invalid manifest and unknown facts cannot pose as certain attribution. |
| Lifecycle | `groupstart` starts services in dependency order; `killer` verifies identity before signalling; the registry records exits | A failed prepare starts nothing; prepare is skipped only when the last attempt succeeded and `prepare_inputs` content is unchanged; cancellation reclaims only the work it created; a successful signal does not mean the process exited. A run judged dead leaves one terminal fact before its mirror entry is removed; when nobody observed the status, that fact is `ended_unobserved`, not a borrowed older exit. The exact argv is a launch fact carried through the mirror and the exit record, so a restart replays it instead of re-parsing the display command; a run without one is not guessed at. |
| Scheduling | `scanner` owns observation, invalidation, statistics and ordered publication | An older result never overwrites newer facts; cancellation is not success; snapshots are immutable and continuation is bounded; a failed or timed-out health check (HTTP, TCP or command) is not readiness. |
| Persistence | `store`'s SQLite transactions; `runs` compatibility mirror and recovery | A required recovery failure blocks the service; updates follow the run generation; write failures are not swallowed and the code never claims it can undo OS side effects. The mirror is recovery evidence: readers hide dead entries but do not rewrite the file, and the runtime service records the ending before removing the entry. |
| Reduction | `runtimecore.ReduceWorld`, `LoopTracker`, the diagnosis builder | One reduction of the rows above, carrying its `coverage` so a blind round is never a negative fact. A drift describes a fact, it is not a second state source; the `revision` excludes the clock, so equal facts and an equal revision mean the same reduction. An observer receives a value and cannot publish back into the world. |

Code identity rides this chain but not the scan hot path: before spawning, `groupstart` captures one
content fingerprint and HEAD for each path in `sources:`, writing them under `$BERTH_HOME/code` by run
id and deleting them when the run ends or start cleanup runs. `status` recomputes and compares only for
running services; the runtime service's `groups.code` read uses the same `internal/codefacts` implementation for
a client that already has the group rows, and publishes the same nullable fields. The snapshot is this
run's input evidence, not a second runtime fact: missing means unknown, not "unchanged".

The start attempt of `groups.start` is transient diagnostic fact on this chain, not a run.
`groupstart` keeps `start_id`, phase, `started_at`, the effective `ready_timeout`, `waiting_on` and the
previous `last_prepare_ms` in memory, keyed by group + service; `state.snapshot` / `groups.list` join it
into the service row's `starting` on the returned copy only. The cached snapshot stays attempt-free, so
deltas never publish it and later reads never mistake it for a run. Dependency polling maintains
`waiting_on`: each observation writes back the dependency names still not ready, and a failed
observation keeps the previous set. It is therefore always transient diagnostic fact, never a run and
never an input to any decision. Ownership and cleanup live inside the start call: already-running
creates no attempt; dependency failure, prepare failure, spawn failure, cancellation and success (once
the run is registered) all delete it. It never enters the run registry, never touches disk, never counts
as running, never affects group status, and disappears when the runtime service restarts. The prepare-duration
sidecar serves diagnostic reads only and never decides whether anything runs or is skipped.

The core is driven by this project's own requirements; databases, syscalls and platform adapters may
keep mature implementations, and nothing is rewritten for the sake of a "self-authored ratio". The
licenses and third-party notices carry the origins and copyright that apply.

The closing end of a worktree also rides this chain: `${worktree}` derives from the checkout root path,
and the runtime service records `identity → root path → most recent group name / claim key` in
`worktree_identities` (migration 010). That is an identity ledger, not a second runtime fact: rows
survive directory deletion and `exists` is decided by the reading side against the filesystem. `status`
publishes only the current identity, `worktrees` only reads and enumerates, and only
`down --worktree/--identity` uses the ledger's group name to stop services and hand reservations back.
Deleting data remains a person's job.

## Optional enrichment stays off the control path

`internal/attn` holds the deterministic fact-only handoff (event classification, derivation, atomic publication, expiry and reads) with no network or model imports. `internal/attn/model` holds the optional multi-protocol model client (`Client.Evaluate`, `Client.EvaluateWorld`), presets, consent resolution, secret/path redaction (`RedactLine`), settings and quality telemetry. `internal/attn/engine` coordinates native Attention notes: pure note derivation from `runtimecore.World` (`DeriveNotes`), the owner-only cross-process-locked `NoteStore` under `BERTH_HOME/attention/notes/` (including optional hook-maintained service focus and separate fact/triage delivery cursors), and the asynchronous fail-open triage worker pool (`Engine`, calling `internal/attn/model.Client.EvaluateNote` per eligible note — up to three per job — only with consent).

`internal/attn/engine` attaches to the host as a plugin strictly from the CLI entrypoint `cmd/runtime_service_run.go`: `Server.RegisterWorldObserver(attention.Observe)` hands each reduced `runtimecore.World` to it in process and `defer attention.Stop()` joins its workers on shutdown. Notes therefore ride the same reduction `runtime.world.read` publishes instead of a second scan or a second copy of runtime results, while `runtimesvc` and `runtimecore` themselves never import `internal/attn/engine` or `internal/attn/model`.

`internal/cmd/attention_boundary_test.go` checks the model boundary instead of leaving it as a comment:

- `go list -deps` asserts that the dependency closure of `runtime service`, `runtimesvc`, `runtimecore`,
  `scanner`, `groups`, `ports` and `servicefacts` contains no `internal/attn/model`;
- `go/parser` asserts that the imports of `status`, `up`, `down`, `restart`, `logs` and `start`
  contain none either.

So with no key, no `attn.json` and an unreachable provider, the control path still works: the host keeps deriving notes locally, nothing leaves the machine, and no service start, stop or readiness decision depends on the enrichment.

The artifact is not gated on consent: it is a local, code-derived fact, and publishing it sends
nothing anywhere. `attn_path` present means there is an anomaly; the adjacent `attn` block (consent,
fixed reason, assessment state) is what an agent reads to decide whether it may run `oberth attn
assess`. Turning the assessment off therefore keeps the fact-only handoff and changes only that
block — the person's refusal is never inferred from whether a local file exists.

## Read-only addresses and shared environment

`workspace:` references create no new runtime facts, exactly like `machine:`. Addresses resolve only
from the counterpart manifest's declaration and the runtime service's published runtime facts
(`state.snapshot` and the run registry); a resolution failure fails the service that uses it rather
than falling back to a literal or another cache. The targets of `up` / `down` / `restart` still come
only from this manifest's `services:`; a reference never widens them.

`oberth start`'s address expansion reuses the same manifest and the same runtime snapshot. It rewrites
command arguments only: it injects no environment on the command's behalf and writes no new state.
`env_file:` is read before every start (including `prepare:`); its contents never enter state, logs or
`spec_hash`, and a read failure blocks that service's start. Both follow "one chain of facts": no second
state source, and no cached second copy of runtime results to route around a failure path.

## Work records

`workplace` is the handoff layer's capability: an agent can read back "what happened on this worktree
and how did it turn out" to take over, and can write in attempts the engine could not see. It hangs off
the worktree, not the service chain, does not participate in service-fact reduction, and is never
treated by `status` as runtime truth. Implementation: `internal/workplace` (rules, selectors and RPC),
`internal/store/workplaces.go` (rows and migration 009) and `cmd/workplace*` (CLI and record wiring).
The command and field contract is [workplace.md](../workplace.md).

- **One owner writes.** The runtime service is the ledger's only writer; when the runtime service is absent the CLI's
  read path opens the same database read-only and write commands go through RPC. Work records never
  start a runtime service for themselves.
- **A block closes only on an observed end.** An attached `oberth start` is closed by the process that
  waits for it; a detached run is closed by the runtime service when it records that run's exit
  (`runtime.service.OnRunExit`, outside the registry lock). An entry with no end evidence stays `running` and never poses
  as success.
- **A second observation of the same id is an update, not a second entry.** A recorded result is never
  overwritten by a later `running`, and empty fields do not clear content already written, so a
  piece of work's start and end may arrive in any order; `seq` is fixed by the first observation.
- **Logs are not copied.** A block the engine records carries only `run_id` and `log_path`; only a
  front-end-reported block (`source: reported`) carries text output, explicitly marked as the
  reporter's words rather than the engine's evidence.
- **A record failure is diagnostic, not a command failure.** Recording lands asynchronously outside
  `start`, states itself once on stderr, and is dropped with a note when the queue is
  full, because a silently lost record reads exactly like a complete one.

## Agent hook delivery ownership

`oberth hook post-tool` and `oberth hook stop` hold no session lease and spawn no observer goroutine or process. Both read the worktree's `NoteStore` under the existing cross-process lock, track bounded per-note delivery cursors (`delivered_sig`, `delivered_triage_sig`, `delivered_rev`), record hook-derived service focus from manifest paths only, and never autostart the Runtime Service. On the first hook event for a worktree that has a manifest but no persisted `world_revision` yet, the hook may register the manifest with an already-running Runtime Service inside a bounded 200ms dial. The scanner loop may tick at idle `MaxInterval` while managed runs are active or a partial runtime refresh requested a follow-up full scan, without counting as a `state.subscribe` subscriber. Hook installation, limits, and host protocol are defined in the [CLI contract](../cli/handoff.md#agent-attention-hooks).

## Start, stop and port reservations

A start accepts only readiness evidence for the current service. The no-port run's ID/PID/StartedAt and
the stop receipt are fixed before the first signal and are not re-derived from the same PID in a later
stage. Operations are refused when reliable control identity is missing.

`runtimecore` owns the shared pure readiness, generation-confirmation and replacement rules used by CLI waiting and background dependency waiting.

An accepted request is not a registered start, a registered start is not ready, and a healthy replacement cannot satisfy the wait for its predecessor.

Unknown run identity cannot satisfy an identity-bound wait.

Existing capability checks and `expect_runs` selection stay fail-closed.

`runtimecore.Restart` sequences the existing stop and start adapters without widening either selector. A failed/partial stop or cancellation prevents the start half; per-item results and errors stay visible. These are two acts, not an atomic OS transaction. A failed start cannot resurrect the stopped process, and cancellation after a real spawn does not turn that spawn into a transaction rollback.

A readiness timeout's cleanup is one of those operations: it names the run this invocation started for
each service (`expect_runs` on `groups.kill`), and the runtime service selects only listeners and no-port runs
whose run id matches. A service another controller restarted during the wait is a different run and is
left alone; a target whose identity cannot be verified is not selected either. The CLI refuses to send
a name-only cleanup to a runtime service that does not announce the capability, because that runtime service would stop
whatever answers to the name.

`down` captures reservations before signalling, reuses a fresh scan after the actual stop, checks the
original registry (including compatibility stopping records), and deletes only after comparing the full
reservation set inside a short transaction. Failure, cancellation, partial stops, remaining runs or
listeners and changed reservations all keep the reservations and report plainly. The empty-target
branch is checked the same way; `not_found` and `envelope.OK` are not substituted for evidence.

A constant-size revision per Store invalidates stale release observations; the final transaction's
comparison prevents deleting a row that already changed. No per-historical-task state is kept. No
database transaction or claims lock is held across a stop; final writes order as
claimsMu → runtime.runsMu read lock → registry.mirrorMu → Store.wmu, and the metadata mu never spans IO.
A lock conflict keeps the reservation and prompts a fresh observation and retry. Callbacks must not
re-enter the scanner, the claims manager or registry writes.

## Recovery and compatibility

The in-memory registry is the live authority for one Runtime Service. `runs.json` is its compatible live-run recovery mirror, not a second owner; SQLite stores exit history, reservations and worktree identities.

A Command asks `worktreeRuns` (`internal/cmd/runledger.go`) which runs belong to a worktree; it does not read the registry, the mirror or `runs.list` itself. The host answers when it answers, the mirror plus the store answer when it does not, and the two are the same answer. Every projection — `statusDocument.Runs`, the brief's `ad_hoc_runs`, log and restart name resolution — derives from that one call, so two commands cannot disagree about whether a run exists or what its name means. `statusDocument` and the brief publish a run set that could not be read as null, never as an empty list: unknown is not "started nothing".

Startup acquires the existing single-writer lock, loads durable exits, then imports the mirror transactionally before admitting normal work or pruning.

A required read/commit failure blocks startup rather than replacing evidence with an empty store.

`runsreg.Restore` does not publish pending rows until the mirror transaction succeeds.

Existing memory generations win on retry.

Positive process-death or PID-reuse evidence rejects an obsolete imported run before it can appear active; missing birth evidence remains unknown and does not authorize control.

Survivors keep run identity, precise start time, log path/offset, executable, spec hash and port hint.

Read-only health/stat enrichment for a legacy row without an ID is retained only with an equal positive PID and known nonzero birth time; it never mints a control identity.

Restore does not start services, signal processes, reallocate claims or infer readiness.

Numerical PID identity still has the OS race window described below.

Lifecycle projection requires no database schema migration or parallel writer.

History-reader and typed live-mirror tests cover persisted record shapes, not host endpoint or wire compatibility.

Protocol 3 changes the public host identifiers and adds database ownership admission; its explicit cutover belongs to the [CLI contract](../cli/infrastructure.md#runtime-service-protocol-3-switch).

Never remove a live lock, reset the ledger or restart user services as a recovery shortcut.

## Scope of support

The maintenance target is local development services, with macOS as the primary environment and Linux
as the engine's verification environment. Windows verifies x64 native builds, CLI smoke tests and
fact/persistence tests on hosted runners, and cross-builds arm64; these checks are not equivalent to
full service start/stop or GUI acceptance on Windows.

Each BERTH_HOME uses a single writing instance governed by a runtime service lock; upgrades stop the old
instance first. The following are unsupported: old writers that ignore the lock protocol, multiple
runtime services forcibly sharing a ledger, and external direct database writes. Compatibility code must never
be advertised as "old writers may write concurrently".

Ordinary checkouts, regular linked worktrees and explicit manifest paths are supported. Bare
repositories, common-dir setups and isolated Git directories are not promised in this round; when
attribution cannot be confirmed, keep it unknown and refuse dangerous control rather than guessing.
Platform permissions decide how much process evidence is visible; this is not a whole-machine process
radar, and privileges are never raised to observe other users.

OS observation and database commit are not one atomic transaction: an external process may change
between them. Numeric-PID signalling keeps a system-level race window; in-flight IO in a synchronized
filesystem, platform call or database driver is not guaranteed to be hard-interruptible by a context.
These are stated boundaries, not guarantees manufactured by piling on workers, caches and locks.

## Verification principles

Evidence for the current input's compilation, tests and real start/stop runs is
[validation.md](validation.md). A wrong stop, a cross-worktree mix-up, ledger corruption or leftover
self-owned processes must be fixed and cannot be offset by performance gains. No claim of overall
speed-up or absence of leaks without repeated measurement on identical input. Long-running use,
attention-quality evaluation and research-grade performance comparisons belong to later iterations and
do not block the first source release behind a week of usage or an arbitrary initial-percentage
threshold.
