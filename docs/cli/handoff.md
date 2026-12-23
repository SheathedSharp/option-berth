# Agents and Attention

English | [中文](handoff.zh.md)

Optional model assessment, agent hooks, and the MCP server. These commands wire coding agents or assess anomalies; they do not start or stop services.

## oberth attn

The optional assessment is the `oberth attn` command; the consent model, the deterministic notes layer
and what may leave the machine are in [Attention](../attention.md). Notes are always available and
need no configuration:

~~~sh
oberth attn notes [--all] [--project <path>] [--json]
~~~

`notes` reads what the Runtime Service persisted for a worktree, and derives the notes live from
`oberth runtime inspect` when no host has persisted any yet. `--all` adds resolved history, and
`oberth attn status` reports a `notes` summary whenever notes exist. `oberth status` prints the same
fact at the top of its human output while a note is open, ending in the exact
`oberth attn notes --json` read. With the model layer on, an agent
should complete status reading, abnormality verification, assessment and HIL output in a single
invocation:

~~~sh
# for short tasks pass arguments directly, no need to write a file
oberth attn assess --project "$PWD" \
  --task "keep the API healthy while the integration test runs" \
  --authorize inspect_logs,inspect_port,restart_service,continue_without_action,ask_user_for_context
~~~

`oberth attn config` is the only verb that writes credentials. Run with no flags on a terminal, it
opens a five-step interactive TUI (Provider, Model, Mode, Key, Verify) with back navigation, custom
endpoint and model rows, a live probe spinner, in-page retry on failure, and a final choice to save
and enable Attention now or keep it off. A preset fills a convention, never a restriction:

| Preset | Protocol | Endpoint |
| --- | --- | --- |
| `openrouter` | `decisions` | `https://openrouter.ai/api/alpha/decisions` |
| `typesafe` | `decisions` | `https://api.typesafe.ai/v1/systemone` |
| `openai` | `openai_chat` | The provider's chat-completions endpoint |
| `anthropic` | `anthropic` | The provider's messages endpoint |
| `ollama` | `openai_chat` | Loopback `http://127.0.0.1:11434/v1/chat/completions` |

`--protocol` (or `BERTH_ATTN_PROTOCOL`) selects the wire protocol (`decisions` by default). Remote
endpoints require a key, and without one the fixed reason is `no_key`. The `ollama` preset is the
exception: a loopback endpoint needs no key and reports `key_source: "loopback"`.

Scripts and CI use the flag form: an endpoint and model directly, or `--preset NAME`, with the key
from `--key-stdin`, `--key-env NAME`, hidden terminal input, or the already stored key. Both forms
send one synthetic redacted probe and write `attn.json` only if the probe succeeds; a failed probe
leaves existing settings untouched. Flag-based runs change credentials only and never flip consent.

`oberth attn on` and `oberth attn off [--forget]` flip the single `enabled` boolean without
contacting the network. `--mode strict|assist|reconcile` (or `BERTH_ATTN_MODE`) sets how far triage
may go and defaults to `assist`. `oberth attn test` probes the effective configuration once with the
same multi-option schema used in native triage (`next_option`, per-option probabilities, and
confidence), so a provider that cannot answer that schema fails before credentials are stored.

`oberth attn status` reports the resolved state, the fixed reason when it cannot be used, and a
summary of the local quality ledger. In human output, a `loop` summary line
(`Notes ──▶ Triage ──▶ Hooks`) sits directly under `Attention:` to show hook wiring and note
delivery counts from the worktree's notes store.

With `--json`, `status` prints the decision document: consent and configuration fields plus a compact
`quality` summary (`activity`, `records_read`, `assessment_records`, `model_calls`, `cache_hits`,
`feedback_records`, `unique_cases`, `labeled_cases`, `unlabeled_cases`, and `sessions`). `--quality`
replaces that summary with the full quality report; `--since` and `--quality-project` imply
`--quality`. Zero counts stay explicit in the JSON rather than being omitted. `oberth doctor` adds
one offline row for the same state.

`oberth attn assess` is the one-shot runner. `--dry-run` prints the exact redacted
request for the current event without sending it, and `--follow` keeps the same
loop alive for a task, emitting NDJSON (`subscribed`, only changed handoffs, and
`stopped` on cancellation). `oberth attn feedback` labels what a person actually
decided, and `oberth attn preflight` derives a bounded action request from a fresh
status snapshot. There is one `oberth` binary; none of these is a separate
executable.

The context file contains `task` and the required `authorized_options`, and is **written by the agent
itself**: nothing on the machine generates it for you, and the agent chooses the path (parallel tasks
each use their own file; do not share one `/tmp` path). `--task` and `--authorize` override those
fields; when neither is given, the runner errors out directly and never guesses an authorization set.

The adapter sends only a redacted fact summary to the selected provider and never reads logs or
starts/stops services. The runner outputs `clear`, `continue`, `human_required`, `unavailable`, or
`stale`. On success it atomically writes the validated `assessment` back to the same file and
re-reads the state before returning. On missing config, network failure, invalid response, expired
file, or changed state revision, the fact file stays untouched.

`~/.option-berth/attn.json` (`$BERTH_HOME/attn.json` for isolated runs) is written by
`oberth attn config` and is the only persistent consent: `enabled: true` turns triage on, and
`enabled: false` keeps it off even when a key is present. The file also stores `mode`, `protocol`,
and `include_error_line` (default true, sending one redacted error line; false suppresses error
lines). `BERTH_ATTN_ENDPOINT`, `BERTH_ATTN_MODEL`, and `BERTH_ATTN_KEY` supply fields only and never
grant consent; `BERTH_ATTN=1` enables triage for one process.

Each unavailable answer carries one fixed reason (`no_key`, `disabled`, `invalid_config`,
`unauthorized`, `rate_limited`, `timeout`, `network`, `provider_error`, `bad_response`, `stale`)
rather than raw provider error text. `assess` and `assess --follow` always require explicit
`authorized_options`; an artifact's `options` are candidates only, never automatic authorization.
User setup and privacy boundaries are in [Attention](../attention.md).

`oberth attn assess` and `assess --follow` record redacted local quality observations in
`$BERTH_HOME/quality/events.ndjson`. Native runtime triage appends the same assessment records
(status, or fixed reason when unavailable). After a real interaction, a coding agent can write back
human labels and outcomes with `oberth attn feedback --file <json>`, then inspect the full report via
`oberth attn status --json --quality [--since 168h] [--quality-project <name>]`.

That report covers label coverage, assessment availability, routing reasons, model/option
distribution, human-escalation precision/recall/F1, `needs_human` and `task_relevant` probability
error, recommendation hit rate, action success rate, resolution rate, and detection latency under
`quality`. Quality records are not `status` facts and change no execution permission. The `sessions`
object summarizes sessions, polls, events, model calls, cache hits, and no-event polls (also present
in the default summary); without real feedback, those metrics stay `null`.

`on` means permission to assess, not that a task session is running. A development skill may attach
one existing runner to a relevant runtime task after binding its canonical worktree, redacted task
summary and fixed evaluation options. It must reuse its own task handle, close it on task exit, and
never create global monitoring or grant permission for side effects. The runner checks consent and
the configured provider identity before every poll; disabling assessment or changing the endpoint,
model or credential ends that task session before another request (`disabled` or
`configuration_changed`). No eligible anomaly means no provider request.

`assess --follow` reuses an existing scoped change stream when available, filters to the exact task worktree and deduplicates its cursor. Relevant changes trigger a status/artifact refresh, not an automatic model request. Reconnection requests a fresh snapshot; connected sessions also reconcile at `max(10s, --interval)`. `--interval` controls local consent checks and fallback polling, not guaranteed model cadence. Absent/older/disconnected services use bounded status polling without starting a runtime.service. No separate events watcher is needed for the same task. Normal state still makes no provider request, and post-assessment freshness checks remain mandatory.

`quality.model_calls` and `quality.cache_hits` count recorded transport attempts and cache reuse,
including one-shot assessments and sessions that have not ended; lifecycle summaries are not added
twice. Validation and status-read failures do not count as model calls. Local errors are recorded
without their private error text. Old cumulative session totals are reused only for an all-time or
fully covered session window; `legacy_counts_unallocated: true` flags older totals that cannot be
located inside a partial window, so displayed counts are lower bounds. `--quality-project` accepts
a label (which may aggregate names) or an exact worktree root/identity.

`quality.activity` separates consent from observation. Its `state` is `no_session` (no observation
record in this home/window/filter), `observing` (a completed task poll has an unexpired lease),
`failed` (the last observation failed), or `recent` (history only, no fresh lease). It includes
`observing_sessions`, `last_observed_at`, `last_status`, `reason`, and `no_event`. Observation leases
last between 15 and 60 seconds depending on the polling interval; they are evidence of a recent
completed poll, not proof of process liveness. A historical `subscribed` record is never an active
session. Each poll leaves a local `observation` or `assessment` record even when NDJSON output is
unchanged; no-event observations do not inflate `assessment_records`. Rotation remains bounded,
so an absent record is not a provider billing statement or proof that a request never occurred.

Task-context JSON accepts `services` and `run_ids` evaluation filters. A service selector follows only the declared service; an ad-hoc event marked `run_only` needs an exact run ID. Filters enter the assessment cache identity. Omitting both keeps the existing declared-service scope, not arbitrary ad-hoc runs.

## Agent attention hooks

Supported coding agents (`claude`, `codex`, `cursor`, `grok`, `pi`, `omp`, `agy`) wire Oberth through `oberth hooks`, which idempotently writes Oberth's unified hook entries (`oberth hook session-start`, `oberth hook pre-tool`, `oberth hook post-tool`, and `oberth hook stop` for Claude/Codex; `pre-tool`, `post-tool`, and `stop` for Cursor/Grok/Agy; or the bundled extension for Pi/OMP), registers the stdio MCP server, and syncs the bundled `option-berth` skill. Running bare `oberth hooks` on an interactive terminal opens a multi-select TUI checklist; scripts use explicit subcommands (`install`, `status`, `remove`, with `--dir <repo>`, `--global`, `--no-mcp`, `--mcp-only`, `--no-skill`, `--dry-run`, `--binary <cmd>`, and `--json`). Live symlinks at a skill directory are preserved, dangling symlinks are replaced, `hooks remove` removes only directories carrying its managed marker, and unrelated user keys, hooks, and TOML comments stay intact. Use `timeout: 5` on each hook entry; do not pass `--lease`.

The JSON hook entries written into `.claude/settings.json` (or `~/.claude/settings.json`) and `.codex/hooks.json` (or `~/.codex/hooks.json`) follow the same structure:

```json
{
  "hooks": {
    "SessionStart": [
      {
        "hooks": [
          {
            "type": "command",
            "command": "oberth hook session-start",
            "timeout": 5
          }
        ]
      }
    ],
    "PreToolUse": [
      {
        "hooks": [
          {
            "type": "command",
            "command": "oberth hook pre-tool",
            "timeout": 5
          }
        ]
      }
    ],
    "PostToolUse": [
      {
        "hooks": [
          {
            "type": "command",
            "command": "oberth hook post-tool",
            "timeout": 5
          }
        ]
      }
    ],
    "Stop": [
      {
        "hooks": [
          {
            "type": "command",
            "command": "oberth hook stop",
            "timeout": 5
          }
        ]
      }
    ]
  }
}
```

```sh
oberth hooks install --agent detected --global
oberth hooks install --agent claude --dir <worktree>
oberth hooks install --agent codex --dir <worktree> --binary oberth
oberth hooks status
oberth hooks remove --agent claude --global
```

`oberth hook session-start` checks the worktree when a session opens: when no `oberth.yaml` exists and deterministic project declarations (`compose`, `package.json`, or `Procfile`) are found, it writes a starter `oberth.yaml` once with no prompt (non-compose services in linked Git worktrees use `port: auto`; linked compose services omit the main checkout's fixed port) and records a per-worktree marker so deleting the file later is respected. `oberth hook pre-tool` allows reads and creating a new `oberth.yaml`, lazily auto-bootstraps when `session-start` did not run, and prompts the human with a unified diff (`permissionDecision: "ask"`, `permission: "ask"`, or `decision: "ask"` / `ctx.ui.confirm`) whenever an agent tries to modify or delete an **existing** `oberth.yaml`. Set `OBERTH_NO_AUTO_MANIFEST=1` to disable hook auto-generation.

`oberth hook post-tool` reads the host PostToolUse JSON from stdin, resolves the worktree from `--project` or the event cwd, and may inject mid-turn Attention context. `oberth hook stop` reads the Stop JSON; it stays silent when `stop_hook_active` is true or `loop_count > 0`, and may return `decision: "block"` with a bounded reason when critical or high-severity notes, or notes with `needs_human >= 0.5`, remain undelivered.

Set `OBERTH_HOOK_MODE=edit` (or the legacy per-host edit env vars) for pure-edit sessions. None of the hooks autostart the Runtime Service. The first hook event for a worktree that has a manifest but no notes file may register the manifest with an already-running service within a 200ms dial.

`oberth doctor --only claude_hooks` and `codex_hooks` check committed project hook files (and global `~/.claude/settings.json` / `~/.codex/hooks.json`) for the core `oberth hook post-tool` and `oberth hook stop` delivery entries. Remediation always points to `oberth hooks install`.

For Codex linked git worktrees, run `oberth hooks install` on the primary checkout and keep an empty `<linked>/.codex/` directory so Codex discovers primary hooks. `oberth attn status` reports hook wiring and note delivery counts, not lease sessions.

## oberth mcp

The stdio MCP server, tools, resources, worktree resolution, client setup, and doctor checks live in the [MCP contract](../mcp.md). This page covers `oberth attn` and passive `oberth hooks` alongside it.
