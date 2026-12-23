# Attention handoff (optional)

Use this guide when entering an oberth-related runtime task, when a deterministic
anomaly needs assessment, or when explaining local quality data. It does not
turn an unrelated coding task into a background monitoring job.

At task entry read `oberth attn status --json` once. The default document is the
decision plus a quality summary and still carries `quality.activity`; add
`--quality` only when the full ledger is needed (`--since` and
`--quality-project` imply it). `enabled` means permission to assess this task's
bounded runtime events, not that a runner is already observing. Do not ask the person to repeat a special “continuous attention”
phrase when this permission is already enabled. If off, missing configuration,
or unavailable, continue the ordinary fact-only service loop and explain the
fixed reason once; do not enable, reconfigure, or probe credentials.

Capture `scope.root` from the current runtime status as the canonical project.
Use a one-sentence task summary with no source code, raw logs, paths, secrets,
or copied conversation. Start with read-only evaluation options:
`inspect_logs`, `inspect_port`, `inspect_dependency`, `inspect_manifest`,
`continue_without_action`, and `ask_user_for_context`. Add mutating candidate
options only when relevant to this task; they remain suggestions and still
require the person's explicit choice before execution.

Do not assess a normally stopped service, an unrelated listener, an unreferenced
`machine:` dependency, or an unrelated task. When a routine failure has a clear
deterministic next step, perform the already-authorized inspection and refresh
facts instead of buying an assessment merely to increase call counts.

User setup and consent rules are in
[`docs/attention.md`](https://github.com/SheathedSharp/option-berth/blob/main/docs/attention.md).

## Deterministic notes (`oberth attn notes`)

Attention Notes are deterministic facts derived from Runtime World reductions.
They are always available with zero provider configuration, no key, no network,
and no consent:

```sh
oberth attn notes [--all] [--project <path>] [--json]
```

`notes` reads what the Runtime Service persisted to
`BERTH_HOME/attention/notes/<worktree_id>.json` (lifecycle: `open`, `triaged`,
`delivered`, `resolved`, `suppressed`), or derives notes live from
`oberth runtime inspect` when no host has persisted any yet
(`oberth.attn.notes/v1`). `--all` includes resolved history and `--project`
selects another worktree. `oberth attn status` surfaces a `notes` summary whenever notes exist (human
view adds `loop` `Notes ──▶ Triage ──▶ Hooks` directly under `Attention:` and
reports hook wiring and note delivery counts, not lease sessions), and human
`oberth status` shows a `notes` line under its header ending in
`oberth attn notes` while any note is open.

## Provider presets and triage modes (`oberth attn config`)

`oberth attn config` is the only verb that writes credentials (and does not grant
consent). Presets fill common conventions without restricting custom endpoints:

- `openrouter` (`decisions`), `typesafe` (`decisions`), `openai` (`openai_chat`),
  `anthropic` (`anthropic`), and `ollama` (`openai_chat` loopback
  `http://127.0.0.1:11434/v1/chat/completions`, reporting
  `key_source: "loopback"` with no key required).

`--mode strict|assist|reconcile` (or `BERTH_ATTN_MODE`, defaulting to `assist`)
controls how far triage may go: `strict` adds no recommendation; `assist` adds a
bounded summary and one recommended option; `reconcile` adds
`auto_reconcile_eligible` only when all local-restart safety gates pass (still
not an automatic action). Native runtime triage appends its assessment records
(status and fixed reason when unavailable) to `$BERTH_HOME/quality/events.ndjson`.

## Verify before acting

Read the exact path from the current status. Do not scan `BERTH_HOME`. Refresh
status before acting and verify that the artifact's worktree, state revision,
and freshness marker still match. A missing, malformed, stale, or mismatched
artifact is not actionable.

`event` and `evidence` are code-produced facts. `assessment` is an optional
model recommendation. It is never a fact, diagnosis, command, permission, or new
option. Map recommendations only to the fixed option IDs present in the
artifact's `options` and preserve the existing human approval boundary for
`up`, `restart`, `down`, and manifest adoption.

If an option is needed, present one short choice with the event, evidence, and
bounded next steps. After the person chooses, run only the documented command,
report its result, and read status again. A low-confidence, stale, conflicting,
or context-only handoff goes back to the person.

## Native project hooks (`oberth hooks`)

Project enablement is explicit: `oberth hooks` (`oberth hooks install`) reversibly
installs Oberth's unified `oberth hook session-start`, `oberth hook pre-tool`,
`oberth hook post-tool`, and `oberth hook stop` entries (`pre-tool`, `post-tool`,
and `stop` on Cursor/Grok/Agy), `oberth mcp` registration, and the bundled
option-berth skill for supported agents, and `oberth hooks remove` removes only
Oberth's own entries. An installed skill or `attn on` is not proof that a
native session attached. Do not install hooks or modify the person's settings
on your own. The
[CLI contract](https://github.com/SheathedSharp/option-berth/blob/main/docs/cli/handoff.md#agent-attention-hooks)
owns flags, configuration examples, support boundaries, and output details.

`oberth hook session-start` auto-bootstraps a starter `oberth.yaml` once per
worktree with no prompt when no manifest exists and deterministic project
declarations (`compose`, `package.json`, or `Procfile`) are present (non-compose
services in linked Git worktrees use `port: auto`; a per-worktree marker
respects deletion; set `OBERTH_NO_AUTO_MANIFEST=1` to disable). `oberth hook
pre-tool` allows reads and creating a new `oberth.yaml`, lazily auto-bootstraps
when needed, and prompts the human with a unified diff whenever a coding agent
attempts to modify, overwrite, or delete an existing `oberth.yaml`.

`oberth hook post-tool` reads the host `PostToolUse` JSON from stdin, resolves
the worktree from `--project` or the event cwd, and may inject mid-turn context
in the host's own shape (for Claude, `hookSpecificOutput` with
`additionalContext` capped at 500 runes). It takes no delivery lease; it reads
this worktree's notes file under lock and delivers each finding once per fact
signature. `oberth hook stop` reads the Stop JSON; it stays silent when
`stop_hook_active` is true or `loop_count > 0`, and may return
`decision: "block"` with a bounded reason when critical or high-severity notes,
human-decision notes, reconcile-eligible notes, or notes with `needs_human >= 0.5`
remain undelivered. `OBERTH_HOOK_MODE=edit` (or the legacy per-host edit env
vars) keeps pure-edit sessions silent. None of the hooks autostart the Runtime
Service; the first hook event for a worktree with a manifest and no notes file
may register the manifest with an already-running service within a short dial.
`oberth doctor --only claude_hooks` and `--only codex_hooks` check committed
project hook files and global hooks for the core `post-tool` and `stop`
commands without editing them, and `--only agent_skill` compares installed
skill copies against the bundled skill version.

Stop delivery is bounded; evidence does not grant tool permissions, approve side
effects, or prove that the agent fixed a fault. Never start or stop services
because the model suggested it. For Codex linked git worktrees, run
`oberth hooks install --agent codex --dir <primary>` on the primary checkout and
keep an empty `<linked>/.codex/` directory so Codex discovers primary hooks.

## Task-scoped runner and ownership

When no lifecycle adapter already owns it, for a relevant task that continues
while services run, attach one task-owned
`assess --follow` session after the local consent check. For a short task or a
single decision, use one-shot `assess` with the same explicit scope and options;
there is no need to leave a poller behind. The runner itself does not call the
provider when no eligible anomaly is present.

Compatibility: automatic long-lived attachment requires the engine's
`quality.activity` field in the local attn status (the default summary keeps it). If it is absent, use bounded
one-shot assessment with a fresh consent check before each attempt; do not
assume an older runner stops when settings change. Report that limitation once.
No new command is required on the older engine.

Record the task's own background tool handle, canonical worktree, task context,
allow-list, and state directory. Reuse it only for this same task and scope; do
not start another after each status read. A historical `subscribed` row or a
fresh observation from another task is not ownership or permission to reuse it.
Do not share a context file across tasks or worktrees. Never copy credentials
into an isolated state directory to make it look enabled.

When the task finishes, is cancelled, changes scope, or the user disables
attention, cancel/join the owned tool session and remove only this task's
context file. The current runner also rechecks consent while idle and before each fact read, and exits
when it is revoked. Do not use broad process-name kills, port kills, or touch
another task's runner. If the agent cannot own and reliably close a background
handle, use one-shot assessment at meaningful boundaries instead.

The session owns its observation feed and is stopped when the task ends. For this manual runner, you supply the task context; the native project
hooks instead use their explicitly reviewed scope and conservative label. It is your own statement of what this
task is and which of the fixed options it may present. For a short task, pass it
inline:

```sh
oberth attn assess --follow --project "$PWD" \
  --task "keep the API healthy while the integration test runs" \
  --authorize inspect_logs,inspect_port,inspect_dependency,inspect_manifest,continue_without_action,ask_user_for_context
```

For the complete fixed vocabulary, write a file and pass it. Choose a path
unique to this task. Two parallel agents that share one path overwrite each
other.

```sh
cat > "${TMPDIR:-/tmp}/oberth-task-$$.json" <<'JSON'
{
  "task": "keep the API and worker healthy while running the integration test",
  "authorized_options": [
    "inspect_logs", "inspect_port", "inspect_dependency", "inspect_manifest",
    "continue_without_action", "ask_user_for_context"
  ]
}
JSON
oberth attn assess --follow --project "$PWD" --task-context "${TMPDIR:-/tmp}/oberth-task-$$.json"
```

`--task` and `--authorize` override the same fields from the file. With neither
a task nor an allow-list, the runner stops with `--task or --task-context is
required` or `--authorize (or authorized_options) is required`. It does not
guess an allow-list.

`authorized_options` is an allow-list for the current task, not user approval.
Side effects still require an explicit user choice. `oberth attn assess --follow`
is the long-lived form of the one-shot `oberth attn assess`. The runner reads
`$BERTH_HOME/attn.json` (default `~/.option-berth/attn.json`). A copy there with
`enabled: false` keeps the session fact-only and prevents a remote call. Under an
isolated `BERTH_HOME`, the default home file is not the one being read.

For a task that remains active while services run, use the agent-side
subscription instead of rebuilding the request repeatedly:

```sh
oberth attn assess --follow --project "$PWD" --interval 2s \
  --task-context "${TMPDIR:-/tmp}/oberth-task-$$.json"
```

The current runner reuses scoped runtime changes from an existing local Runtime
Service, filters to this exact task worktree, and deduplicates its sequence.
Do not start a second `oberth events` watcher for the same follow session.
An existing broader integration stream may remain only when the task genuinely
needs its other authorized worktrees; it does not grant assessment scope.

Changes wake a bounded status/artifact read, not a model call. Resource samples
alone do not wake the task. Reconnect/drop/restart refreshes a snapshot; a
connected task also performs low-frequency reconciliation. `--interval` controls
consent checks and offline fallback polling, not model frequency. A missing,
older or disconnected Runtime Service safely uses the existing polling path;
do not restart or start a runtime service merely to enable event delivery. The
engine owns feature detection; do not invent a new CLI flag or infer support
from the skill version. Engines without the earlier `quality.activity` safety
contract still use the bounded one-shot recipe above.

This runner introduces no global watcher, global hook, MCP server, model call in
the Runtime Service, or automatic action path. Consent revocation and task exit close
only the owned session/feed. The provider runs only for an eligible uncached
assessment; a fresh exact-artifact check after model/cache return still binds
any suggestion to the current run facts. Normal observations are not model
calls. NDJSON emits changes only; local freshness and counters update on
completed fact observations, not on idle configuration checks.

## Quality feedback

The runner may write its redacted ledger to
`$BERTH_HOME/quality/events.ndjson`. Keep it local. Do not copy it into the
repository or send it to a provider. When recording feedback, include only the
event identity, revision, fixed enums, and outcome. Never include task text,
logs, commands, absolute paths, credentials, or free-form model output.

Use `oberth attn status --json --since 0` to inspect local results (the filter
implies `--quality`). A `null`
metric means there are too few labeled cases. Read `labeled_cases`,
`unlabeled_cases`, and `label_coverage` before interpreting a score. The
`sessions` object explains whether a quiet ledger came from an armed session
with no events, or from no session at all.

The runner's CLI contract, fixed reasons, settings, and feedback interface are
documented in `docs/cli/handoff.md`.

## Reading quiet status correctly

`on` means assessment is permitted. Read `quality.activity` separately:
`no_session` means no observation is recorded in this home/window/filter;
`observing` means a completed poll has a short, unexpired observation lease;
`failed` means the last observation failed; `recent` means history exists but
there is no fresh lease. A lease is bounded evidence, not proof that a PID is
alive. Never infer active monitoring from a historical `subscribed` row.

`quality.model_calls` and `quality.cache_hits` include one-shot and active-task
observations without waiting for session exit. Lifecycle totals are not added
twice. Older session aggregates that cannot be allocated to a partial time
window are flagged with `legacy_counts_unallocated`; the displayed counters
are then lower bounds, not evidence of zero historical requests. Root-path
quality filters select the exact worktree identity; project labels intentionally
aggregate same-named directories. These are local observations, not a provider
billing statement or an API connectivity test.
