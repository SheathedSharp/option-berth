# Attention adapter

For a person deciding whether to configure or enable models, start with [Attention](../attention.md). This page is the engineering reference for typed requests, eligibility, cancellation, privacy and quality evidence. Example model calls below require separate authorization and are not part of ordinary service control.

`oberth attn` has a deterministic half that is always on and an optional assessment on top of it.

The deterministic half reduces every `runtimecore.World` into notes (`DeriveNotes`) and persists them through `NoteStore` at `$BERTH_HOME/attention/notes/<worktree_id>.json` (`schema: oberth.attn.notes/v1`): owner-only `0600`, atomic rename, one cross-process file lock, and at most ten resolved notes kept per worktree. It opens no network connection and reads no key.

The optional half is a read-only assessment of the agent attention handoff. Its `assess` runner reads `oberth status --json --no-mark`, validates the exact published artifact, asks the selected provider whether the event affects the current development task and needs the user's choice, then stores only the validated typed assessment in the same artifact. It never reads service logs, starts or stops a process, edits a manifest, or invents a command.

It is one `oberth` binary, not a second executable. The verbs split by audience:

| `oberth attn` | Who | What |
|---|---|---|
| `notes` | person/agent | read the persisted notes, or derive them live from `runtime inspect` |
| `status` | person | resolved state, fixed reason, local quality summary, `notes` summary |
| `config` | person | choose provider/model with the arrow keys, then store endpoint/model/key after a synthetic probe |
| `on` / `off [--forget]` | person | flip the single consent boolean |
| `test` | person | probe the effective configuration once |
| `assess` | agent | one status read, one assessment, one handoff |
| `assess --follow` | agent | the same loop as NDJSON for a task's lifetime |
| `assess --dry-run` | agent/person | the exact redacted request, not sent |
| `preflight` | agent | derive and optionally assess a bounded action |
| `feedback` | agent | label what a person actually decided |

The adapter speaks three wire protocols, selected by `--protocol` or `BERTH_ATTN_PROTOCOL`:

- `decisions` (default): a structured `state`, `model` and typed `questions` request, answered with typed `answers`. TypeSafe's endpoint and OpenRouter's Decisions API both implement it, and it carries two `noul` questions (`task_relevant`, `needs_human`) plus a `choice` question for the authorized fixed options.
- `openai_chat`: an OpenAI-compatible chat-completions request whose reply is parsed into the same typed decision.
- `anthropic`: an Anthropic messages request parsed into the same typed decision.

Endpoint, model and key are independent fields — a preset only fills the first two while you configure and is never consulted at runtime. Five presets ship: `openrouter` and `typesafe` (`decisions`), `openai` (`openai_chat`), `anthropic` (`anthropic`) and `ollama` (`openai_chat` at the loopback endpoint `http://127.0.0.1:11434/v1/chat/completions`). A remote endpoint needs a key and reports `no_key` without one; the loopback preset does not, and reports `key_source: "loopback"`. See the [OpenRouter Jev guide](https://openrouter.ai/blog/insights/what-is-jev/) and [TypeSafe API reference](https://docs.typesafe.ai/api/) for two upstream `decisions` contracts.

## Autonomy modes

`--mode` (or `BERTH_ATTN_MODE`) decides how far an assessment may go; the default is `assist`.

| Mode | What the typed result may contain |
|---|---|
| `strict` | Facts and evidence only; no action recommendation |
| `assist` | `urgency`, `needs_human`, `task_relevant`, a bounded summary and one recommended fixed `next_option` |
| `reconcile` | The same, plus `auto_reconcile_eligible: true` when every gate holds |

`auto_reconcile_eligible` — the JSON form of `TriageResult.AutoReconcileEligible`, computed by `reconcileEligible` — requires all of `SafetyLocalRestart`, `needs_human <= 0.25`, `confidence >= 0.80`, no crash loop on the service and no foreign port holder. The flag marks a local restart as eligible and nothing more: the adapter still kills no foreign process, writes no manifest and executes nothing, and the agent maps a chosen option to a documented command.

<a id="turning-it-on"></a>

## Configuration admission

User setup and consent are explained in [Attention](../attention.md#configure-and-consent-separately). `config` proves a synthetic request before committing owner-only settings; a failed proof leaves the old file unchanged. `on` is a separate consent write.

Hidden input uses the existing `internal/terminal` and `golang.org/x/sys` adapters; prompts go to stderr so JSON stdout stays clean.

Windows interactive entry remains outside full acceptance; flags are the supported input path there.

## Run it

For a task that keeps services running, prefer the task-scoped follow form:

```sh
oberth attn assess --follow --project "$PWD" --task-context "${TMPDIR:-/tmp}/oberth-task-$$.json"
```

The path is the agent's to choose: nothing on the machine creates this file, so
give each task its own — a fixed `/tmp` name lets two parallel agents overwrite
each other's allow-list.

`--follow` is the long-lived form of `assess`. The agent starts it after the
initial status read and stops it with the task. It refreshes facts on scoped changes and bounded reconciliation, but
calls the model only for a new event/revision or an uncached assessment.

The agent-side runner performs the status read and exact artifact lookup in one
operation. Do not scan the `BERTH_HOME/attention` directory:

```sh
oberth attn assess --project "$PWD" --task-context "${TMPDIR:-/tmp}/oberth-task-$$.json"
```

Create a short task context outside the repository. The option list is an
explicit allow-list supplied by the development agent, not a model decision.
A short task can skip the file entirely with `--task "<summary>"` and
`--authorize <comma-separated ids>`; those override the same fields when both
forms are given, and the runner refuses to guess when neither is present:

```json
{
  "task": "Fix the API startup failure so the integration test can run",
  "authorized_options": ["inspect_logs", "restart_service", "continue_without_action"]
}
```

The command prints one JSON value. `clear`, `continue`, `human_required`,
`unavailable`, and `stale` are the runner statuses. It refreshes status before
returning and includes a bounded `request` only for the current event. Successful
runner output also exposes the stable `worktree_id`, the opaque `context_id`
for this task/allow-list, and the local `telemetry_path` used for quality
observations. The agent must map a user's explicit choice to an existing documented CLI command.
The runner never executes the selected option.

For a task that remains active while services run, use the follow mode:

```sh
oberth attn assess --follow --project "$PWD" --interval 2s \
  --task-context "${TMPDIR:-/tmp}/oberth-task-$$.json"
```

It emits NDJSON: one `subscribed` record, then only changed event/revision/
assessment handoffs, and `stopped` when the agent cancels the process. It reads
`oberth status --json --no-mark` when needed, so the runtime service and core CLI remain model free
and no hook or MCP registration is needed. A task-owning skill may attach this
runner automatically when existing local consent enables assessment for that
relevant runtime task. It must bind a redacted task and explicit evaluation
options, reuse only its own worktree/task handle, and cancel/join it at task end.
No global watcher is installed. Before every poll, consent and the original
endpoint/model/credential identity are checked again; revocation or a changed
configuration terminates the old task session without another provider call.

The runner's `OpenChanges` adapter only dials an existing Runtime Service.

It reuses scoped redacted summaries, filters their source to the task worktree and ignores resource-only changes.

Sequence cursors are relative to the runtime service identity, not the attention artifact revision; disconnect/drop/restart causes a reconnect snapshot wake. `Trigger` retains low-frequency full reconciliation and local configuration checks while connected, and safely falls back to the original polling path when capability or connectivity is absent.

The public timing behavior belongs to [the CLI contract](../cli/handoff.md).

Do not add a second events process for the same follow session.

The feed only schedules fact reads. `Auto` still validates the exact artifact and authorized task context, calls a provider only for an eligible uncached assessment, and re-reads facts after model/cache return. The native engine uses the same decisions vocabulary through `Client.EvaluateWorld` (whole-world, backward compatible) and `Client.EvaluateNote` (one targeted finding with focused service names and manifest `depends_on` edges only — never raw paths).

The optional model packages must remain outside the dependency closure of runtime service/scanner/control packages.

Cancellation closes only the task's own socket and joins its reconnect worker; no broad process cleanup or global listener is installed.

For CI and one-off runs the same three fields come from the environment:
`BERTH_ATTN_ENDPOINT`, `BERTH_ATTN_MODEL` and `BERTH_ATTN_KEY`. They override
the stored fields for that process only. Never put a key in a repository file or
a task-context JSON file.

### An environment key is a secret, not consent

A key in a shell profile does not mean the person asked for their runtime events
to be sent to a provider. Only two things turn the assessment on:

| Declaration | Scope |
|---|---|
| `"enabled": true` in the owner-only `attn.json` | every process that shares this `BERTH_HOME` |
| `BERTH_ATTN=1` (`true`, `yes` or `on`) | this process only, for CI and one-off runs |

Everything else only supplies settings: `BERTH_ATTN_ENDPOINT`,
`BERTH_ATTN_MODEL` and `BERTH_ATTN_KEY` change the field they name and never
grant consent. An `attn.json` that says `"enabled": false` is a decision the
person already made, so an environment key does not override it. One resolution
function decides all of this.

### Fixed reasons instead of provider text

Every "the model was not used" answer carries one of these codes, in the JSON output,
the quality ledger and `oberth attn test`:

`no_key`, `disabled`, `invalid_config`, `unauthorized`, `rate_limited`,
`timeout`, `network`, `provider_error`, `bad_response`, `stale`.

The code is what a caller branches on, so a person gets a next step written for
that code rather than a provider's error body. A failure this client does not
recognise is `provider_error`; it is never left blank.

`oberth attn config` writes the settings; `oberth attn on` is the consent flip. It writes an owner-only file
at `~/.option-berth/attn.json` (or `$BERTH_HOME/attn.json` in an isolated run):

```json
{
  "schema": "oberth.attn-settings/v1",
  "enabled": true,
  "preset": "openrouter",
  "protocol": "decisions",
  "mode": "assist",
  "endpoint": "https://openrouter.ai/api/alpha/decisions",
  "model": "typesafe/jev-1.14",
  "api_key": "…",
  "timeout_ms": 10000,
  "include_error_line": true
}
```

The adapter reads this file automatically, so an agent does not need to
re-export a shell variable for every task. This file is the only persistent
consent: an environment key supplies the secret but does not enable the model,
and `enabled: false` keeps it off even when a key is present in the environment.
The key never
appears in attention artifacts, quality telemetry, or runtime service output.

For one-off use, `--task` and `--authorize inspect_logs,restart_service` can
replace `--task-context`. `--authorize` (or `authorized_options` in the JSON)
is required by `--auto` and `--subscribe`; artifact options are candidates,
not implicit authorization. A long-running agent may provide a broad subset of
the fixed option vocabulary; the runner validates every ID and sends only its
intersection with the current event's candidates. An empty intersection is an
error. `--endpoint`, `--model`, and `--timeout` override
the selected provider's endpoint/model and the ten-second default timeout.
For persistent local use, prefer the settings file; `--api-key` is provided
for test harnesses and can expose a secret in process listings. None of these
flags is consent: they change a resolved field, they do not enable the model.

## Failure and privacy behavior

Missing keys, timeouts, HTTP errors (including 401, 429, 524, and 529), and malformed
responses produce `unavailable`; expired or changed artifacts produce `stale`.
Both leave the fact-only artifact unchanged.

Assessment runs on a small asynchronous, fail-open pool: two workers, per-worktree coalescing so a worktree has at most one request in flight, a compare-and-swap that refuses a result computed from an older revision, and a circuit breaker that opens for 60 seconds after three consecutive transport failures. While open it skips the provider; after the cooldown only one half-open probe runs at a time, a failed probe reopens with bounded exponential backoff (60s → 120s → 240s → 480s, capped at eight minutes), and a successful probe closes the breaker immediately. Malformed or stale outcomes do not trip the transport breaker. The quality ledger's `unavailable_reasons` map counts assessment rows with status `unavailable` by fixed reason code. An open breaker never turns a missing answer into a fact.
The core `oberth` CLI remains usable and the agent can ask the user directly.
The adapter re-reads the artifact before writing and refuses to attach a result
if its event ID or state revision changed while the request was in flight.

Only a hashed worktree identity, a length-limited branch label, the event
kind/service/reason summaries (for all entries in `events`), state revision,
fixed evidence references, task summary, and fixed option IDs are sent to
the selected provider. Task text is length-limited
and obvious credentials and local paths are redacted. Full logs, environment
variables, API keys, and unrelated worktrees are never sent or copied into the
artifact. Model output is accepted only when its option IDs and probabilities
match the fixed artifact options; free-form text cannot enter the handoff.

The world-based packet is built by `EvaluateWorld` and sends: the hashed worktree identity, bounded branch and task text, the diagnosis' `root_causes`, `drifts` and `loops`, and the port holder's `kind` only — never its PID or command line. While `include_error_line` is true (the default, and the value when the field is absent) it adds one bounded `first_error` line with obvious secrets and local paths redacted; setting `include_error_line: false` in `attn.json` suppresses error lines entirely.

The runner does not claim calibrated the model probabilities. Its fixed policy asks
the user for every side effect, incomplete or low-confidence result, close
option ranking, and relevant `continue_without_action`; only a clearly
separated, confident read-only inspection may return `continue`. A stale result
always requires a fresh status read.

## Local quality telemetry

The adapter keeps a local, owner-readable quality ledger at
`$BERTH_HOME/quality/events.ndjson`, or `~/.option-berth/quality/events.ndjson`
when `BERTH_HOME` is unset. `assess` records its outcome, including early
status failures. `assess --follow` records every poll independently of NDJSON
change suppression; a clear/no-event poll is an `observation`, not an assessment. The record contains the
event/revision, fixed options, the model typed values, the conservative HIL decision,
and timestamps; it does not contain task text, log contents, absolute paths,
commands, environment variables, or API keys. The file is mode `0600` and is
rotated at 8 MiB, with one `.1` backup.

The observation alone cannot tell whether a person was actually needed. After
the agent has shown the request and, if applicable, executed the person's
choice, it should write a short feedback document without putting the task or
logs into it:

```json
{
  "schema": "oberth.attn.feedback/v1",
  "event_id": "…",
  "state_revision": "…",
  "context_id": "…",
  "human_needed": true,
  "task_relevant": true,
  "user_decision": "selected",
  "chosen_option": "restart_service",
  "action_status": "succeeded",
  "resolved": true
}
```

Append it with:

```sh
oberth attn feedback --file /tmp/oberth-attention-feedback.json --project "$PWD"
```

`human_needed` is the ground-truth label for the event: set it to `false` when
the runner asked for a person unnecessarily, and to `true` when the agent later
found that a choice was required even if the runner had returned `continue`.
`user_decision`, `chosen_option`, and `action_status` may be written in a later
feedback record for the same event/revision; the report merges the latest
values. Copy `event_id`, `attn_revision` (as `state_revision`),
`context_id`, and `worktree_id` from the latest runner record rather than from
an older status poll. Feedback never changes the attention artifact or grants
permission.

A task-entry read wants one fact: whether a runner is observing this task and
whether anything is happening. `oberth attn status --json` therefore returns the
decision document — consent and configuration plus a `quality` summary of the
ledger counts. Keep reading `quality.activity` from that default document: the
automatic-attachment safety rule depends on it, and the summary keeps it beside
the record, case and session counts. A zero count stays in the document; this
CLI does not say "nothing recorded yet" by leaving a field out.

The full report is one flag away. `--quality` puts it under `quality`; `--since`
and `--quality-project` narrow that report, so they imply `--quality`:

```sh
oberth attn status --json --quality
oberth attn status --json --since 0
oberth attn status --json --since 168h --quality-project example-worker
oberth attn status --json --since 168h --quality-project example-api
```

In the full report, the `quality.model_calls` and `quality.cache_hits` counters
include single calls and active subscriptions; per-poll records do not get added
a second time from a stopped lifecycle summary. Legacy aggregates are allocated
only to all-time or fully covered session windows; `legacy_counts_unallocated`
identifies partial windows with only lower-bound counts. Exact root-path filters
use the hashed worktree identity, not the potentially shared basename.

`quality.activity` is recent-observation evidence, not a PID check: only a valid
15–60 second per-poll lease establishes `observing`; historical subscriptions
remain `recent`. No ledger gives `no_session`; observation failures give `failed`.
It is present in both documents, because it is the one metric a task-entry read
acts on. The CLI contract in `docs/cli/handoff.md` owns the field meanings. The ledger
never contains raw errors or credentials, and a missing record does not prove no
external request happened.

With `--quality`, the `quality` object also includes session lifecycle and
polling counts, observation/status counts, labelled/unlabelled-case coverage,
assessment availability, routing-reason and model/option breakdowns, user
decisions, the conservative human-routing precision/recall/F1, the model's
`needs_human` and `task_relevant` Brier scores and mean absolute errors,
recommendation matches, action success rate, resolution rate, and
event-to-observation latency. A metric is `null` until enough feedback labels
exist; the synthetic policy tests do not populate these production metrics.
Ledger write failures are diagnostic only and do not change the runner result.

## Action preflight

When an agent is preparing a side effect that is not itself a runtime fact, a
preflight request can be derived from a freshly saved `oberth status --json`
response. The request is an external adapter artifact under
`BERTH_HOME/attention/preflight/`; it never enters the runtime service or replaces the
runtime attention artifact:

```sh
oberth status --json > /tmp/oberth-status.json
oberth attn preflight --status /tmp/oberth-status.json \
  --action restart_service --service api \
  --permission 'show this choice to the user before restarting' \
  --task 'Get the API ready for the integration test'
```

The supported action intents are `start_service`, `restart_service`,
`stop_service`, and `adopt_manifest`. A start/restart target must name a
service present in that status snapshot. `stop_service` is deliberately
project-wide because the CLI has no service-scoped `down`; the request lists
all declared project services. `adopt_manifest` requires a `--draft-group`
that is present in the same snapshot, belongs to the current worktree, and
resolves to a regular file under `BERTH_HOME/drafts`; the request records its
SHA-256 so a changed draft becomes stale.

The command writes the bounded request before contacting the endpoint. Without a
key or when the assessment is disabled it returns `status: "unavailable"` while
leaving the preflight request available for the agent to present directly. With
consent, only `needs_human`, task relevance, and the ranking of the bounded follow-up options
are written as an assessment; the action target and user-permission context are
included in the redacted task context so the model cannot assess a generic action
detached from the proposed target. The adapter never invokes `up`, `restart`,
`down`, or `init adopt`; after the person chooses, the development agent maps
the fixed ID to the documented CLI command, runs it, and refreshes status.

To assess an already written request, pass `--preflight <path>` together with
a newly captured `--status <status-json>`; this rechecks the worktree revision,
target service or draft, freshness, and draft hash before the agent uses it.
Status files older than 30 seconds are rejected, and preflight requests expire
after two minutes. Passing only `--preflight` checks the request's own expiry;
the agent should prefer the status-backed check immediately before acting.

## Fixed option vocabulary

The adapter and skill share one closed option vocabulary. An artifact can
publish a smaller event-specific subset, but neither the model nor the agent may
invent an ID or a command:

| ID | Current mapping | Permission boundary |
| --- | --- | --- |
| `inspect_logs` | `oberth logs <service> --once --json` | Read-only |
| `inspect_port` | Refresh `oberth status --json` | Read-only |
| `inspect_dependency` | Refresh `oberth status --json` | Read-only; never changes `machine:` |
| `inspect_manifest` | Read `oberth.yaml` and refreshed draft metadata | Read-only |
| `restart_service` | `oberth restart --only <service> --json` | Person must choose |
| `start_service` | `oberth up --only <service> --json` | Person must choose |
| `stop_service` | Project-wide `oberth down --json` | Person must choose; stops all option-berth services |
| `adopt_manifest` | `oberth init adopt` for a person-selected draft | Person must review and explicitly approve the write |
| `continue_without_action` | No control command | Leaves runtime unchanged |
| `ask_user_for_context` | Ask a follow-up question | No command |

`stop_service` is project-wide because the current CLI has no service-scoped
`down`; it must never be used to touch a machine dependency. `adopt_manifest`
is included in the shared vocabulary for a manifest-related handoff but is not
an automatic fallback: the adapter does not create, select, or write a draft.
The current deterministic service-failure artifacts expose only options that
match their facts; adding an option to `authorized_options` cannot make it
appear. `inspect_dependency` stays in the vocabulary for artifacts that already
carry it, but no current event offers it: a declared `machine:` entry that is
not listening is a fact the person declared and `status` already shows, not an
anomaly to hand off.

## Isolated acceptance

After `mage build`, run `scripts/verify-attention-handoff.py` from the
repository root. Without arguments it pauses at the same fixed-option choice
that the development agent presents to a person; `--choice` accepts one of the
four offered IDs (`inspect_logs`, `inspect_manifest`, `restart_service`, or
`continue_without_action`) for a repeatable check. The harness creates a temporary worktree and
`BERTH_HOME`, verifies the first failed start, the no-key adapter fallback,
the selected CLI mapping, the refreshed status, and cleanup. It never uses the
user's project ledger or services.

This script is a protocol and isolation harness, not an agent runtime. It does
not claim that a coding agent discovered the file or rendered the question to a
person; the agent-facing read/refresh/choice contract is covered by the
distributed skill, while the real fact and command transitions are exercised
against the built CLI here. the model's remote behavior is tested with an injectable
HTTP server, and a live the model call remains optional.
