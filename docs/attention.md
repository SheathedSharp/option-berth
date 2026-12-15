# Attention: notes, and optional model triage

English | [中文](attention.zh.md)

Attention comes in two layers. Attention Notes are deterministic facts about a worktree: they are always produced, stored on this machine, and readable with no key, no network and no consent. Above them sits an optional model triage that judges whether a note affects the current task and needs a person's choice. Neither layer establishes process truth, runs a command, fixes a service or grants permission. `status`, `up` and `down` work with both layers off.

## Layer one: deterministic notes

Every Runtime World reduction produces notes. They follow a small lifecycle — `open`, `triaged`, `delivered`, `resolved` or `suppressed` — and resolve themselves once the worktree becomes healthy again. The Runtime Service writes them owner-only (`0600`, atomic rename, cross-process lock) to `BERTH_HOME/attention/notes/<worktree_id>.json`, so another process reads exactly what was derived, not a second opinion.

```sh
oberth attn notes
oberth attn notes --all --json
```

`notes` reads what the Runtime Service persisted, and when no host has persisted anything yet it derives the notes live from `oberth runtime inspect`. `--all` adds resolved history, `--project` reads another worktree, `--json` prints the note document (`oberth.attn.notes/v1`). `oberth attn status` adds a `notes` summary whenever notes exist. `oberth status` is the cheaper entry point: directly under its header it prints one `notes` line while at least one note is open, names the severity counts, and ends in the exact `oberth attn notes --json` read; with nothing open it prints no line at all.

## Layer two: opt-in model triage

With consent, a redacted causal packet is sent to the configured provider: hashed worktree identity, bounded branch and task text, optional focused service names and declared `depends_on` edges from the manifest, the root causes, drifts and loops from the diagnosis, the kind of process holding a port — never its PID or command line — and one bounded error line with secrets and paths redacted. Native triage evaluates up to three highest-severity eligible notes per job independently; `partial` listener coverage still triages authoritative run-exit failures but skips listener-dependent findings until observation is whole again.

| Mode | What the triage may add |
| --- | --- |
| `strict` | Nothing beyond facts and evidence; no action recommendation |
| `assist` | Urgency, `needs_human`, `task_relevant`, a bounded summary and one recommended fixed option |
| `reconcile` | The same, plus `auto_reconcile_eligible` when every safety gate holds |

`reconcile` marks a note eligible only for a local restart, and only when all gates hold at once: the recommended safety class is `local_restart`, `needs_human` is at most 0.25, confidence is at least 0.80, the service is not in a crash loop, and no foreign process holds the port. Eligibility is still not an action: nothing in this path kills a process oberth did not start, writes a manifest or widens an authorization.

## Inspect before you enable

Both commands below read local state only; neither calls a provider.

```sh
oberth attn status
oberth attn assess --dry-run
```

`status` reports the effective configuration and consent state and never the key. Its first line names model-triage consent separately from a project's committed hook wiring, so "on" does not read as "an agent in this project will receive findings". `assess --dry-run` prints the exact redacted request, so you can decide whether runtime information should leave this machine at all. Redaction is not a substitute for reading your own task text.

`on` and a passing doctor row mean assessment is allowed — not that a session is being observed, that a finding reached your coding agent, or that a person agreed with the advice. `oberth attn status` keeps those apart: it reports the last assessment state when there is recent activity, whether `.claude/settings.json`, `.codex/hooks.json`, or `oberth init-hooks` enables oberth's hooks, and how many notes for this worktree have been delivered versus remain undelivered. `--quality` prints the same ledger in ordinary text. Model calls and cache hits do not prove that Attention helped.

## Configure and consent separately

`oberth attn config` is the only verb that writes credentials, and it is not consent. Run with no flags on a terminal it asks three questions with the arrow keys — provider, model, key — and every list ends with a custom row, so an endpoint or model the build does not list can still be configured. A preset fills a convention, never a restriction.

| Preset | Protocol | Endpoint |
| --- | --- | --- |
| `openrouter` | `decisions` | `https://openrouter.ai/api/alpha/decisions` |
| `typesafe` | `decisions` | `https://api.typesafe.ai/v1/systemone` |
| `openai` | `openai_chat` | The provider's chat-completions endpoint |
| `anthropic` | `anthropic` | The provider's messages endpoint |
| `ollama` | `openai_chat` | Loopback `http://127.0.0.1:11434/v1/chat/completions` |

`--protocol` (or `BERTH_ATTN_PROTOCOL`) selects the wire protocol; `decisions` is the default. A remote endpoint still needs a key, and without one the answer is `no_key`. The Ollama preset is the exception: a loopback endpoint needs no key and reports `key_source: "loopback"`, so a local model works without a secret anywhere.

```sh
oberth attn config
oberth attn on
```

`config` sends one synthetic probe and writes `attn.json` only if the probe succeeds; a failed probe leaves the existing configuration untouched. The probe asks the same multi-option decision the native triage asks — `next_option`, a probability for each offered option and a confidence — so a provider that cannot answer that schema fails here, before the key is stored; `oberth attn test` sends the same request. The probe carries no worktree facts, but it does contact the provider and may incur its charges. `on` then flips the single consent boolean, and the mode comes from `--mode` on `config` and `on` (or `BERTH_ATTN_MODE`), defaulting to `assist`. `BERTH_ATTN_KEY`, `BERTH_ATTN_ENDPOINT` and `BERTH_ATTN_MODEL` only supply fields; they never grant consent. The explicit process opt-in `BERTH_ATTN=1` and the persisted `enabled` setting have the precedence documented in the [adapter reference](agent/attn-adapter.md#an-environment-key-is-a-secret-not-consent).

Never put keys in command arguments, Git, task-context JSON, service logs or feedback. For unattended setup, read `attn config --help` for the stdin and environment forms instead of copying a key into shell history. A model name or endpoint preset is convenience, not proof that your account has access.

## What may leave the machine

Eligible requests carry the fields listed under layer two and nothing else: no full logs, no environment values, no keys, no unrelated worktrees, no port holder identity. `include_error_line` defaults to true and sends one redacted error line; set it to false in `attn.json` to suppress error lines entirely. Check the actual dry-run output rather than a hypothetical example.

The task context must authorize a subset of the fixed option vocabulary. Options in a note are candidates, not authorization, and model output is accepted only against that vocabulary — it cannot create a shell command or enlarge the scope. A suggestion with side effects still needs the person's decision.

## Agent hooks (`oberth init-hooks` and `oberth hook`)

Install wiring with `oberth init-hooks` (per agent and scope). The host invokes only `oberth hook post-tool` and `oberth hook stop` — no legacy `agent claude-hook` / `codex-hook` verbs and no lease flags.

`PostToolUse` runs `oberth hook post-tool`: it reads this worktree's notes file, emits host-specific mid-turn context (for Claude, `hookSpecificOutput` with at most 500 runes of `additionalContext`), and delivers each finding once per fact signature and once per structured actionable triage change (`needs_human >= 0.5`, `auto_reconcile_eligible`, or `next_option`; prose-only summary rewrites never re-deliver). Mid-turn delivery defers low-relevance triaged notes (`task_relevant < 0.35`) that are not critical, not `human_decision`, not `needs_human >= 0.5`, and not `auto_reconcile_eligible`, and briefly holds back untriaged non-critical, non-`human_decision` notes while asynchronous triage is in flight (bounded to a short deadline that fails open automatically). Hook file paths, declared service `cwd` / `sources` / `prepare_inputs` (without turning a root `cwd: .` into a catch-all), and scoped MCP tool calls update a short-lived worktree focus (declared service names only) that native triage uses—re-triaging open notes when focus changes and triaging focus-scoped staleness notes in `assist` mode; raw file paths never leave this machine, and only the mapped service names may travel in the redacted triage packet when model triage is enabled. `Stop` runs `oberth hook stop` and may return a host-formatted block when critical or high-severity notes, human-decision findings, reconcile-eligible notes, or notes with `needs_human >= 0.5`, are still undelivered (never dropping an untriaged high-severity finding at `Stop`). Both commands stay silent in `OBERTH_HOOK_MODE=edit` (and the legacy `OBERTH_CLAUDE_TASK_MODE` / `OBERTH_CODEX_TASK_MODE` edit aliases), when the tool was Oberth itself, or when the worktree has no manifest and no notes file.

When the worktree has a manifest but the notes file has no `world_revision` yet, the first hook event may register the manifest with an already-running Runtime Service (never autostart). `oberth attn status` reports hook wiring from committed project files and `oberth init-hooks`, and counts delivered notes from the notes store — not lease directories. The install and hook contract is in [Agent attention hooks](cli/handoff.md#agent-attention-hooks).

## Failures are not permission

Missing keys, refused requests, rate limits, network failures, timeouts (including HTTP 524 origin read timeouts), malformed answers and stale revisions leave the fact-only path usable, and the agent can explain the missing advice or ask the person directly. Triage runs on a small asynchronous pool: two workers with per-worktree coalescing, a per-worktree minimum triage interval and bounded signature cache so rapid flaps reuse recent triage without burst calls, a compare-and-swap on stale revisions, and a circuit breaker that opens for 60 seconds after three consecutive transport failures, then admits at most one half-open probe per cooldown and lengthens the cooldown on each failed probe (up to eight minutes) instead of letting every worker retry in bursts. A note whose revision moved is not overwritten by an older answer. Each native triage also appends one assessment record to the local quality ledger — its status and, when it could not answer, the fixed reason — so `oberth attn status --quality` counts the built-in engine the same way it counts adapter assessments and rolls up `unavailable_reasons` by fixed code; the ledger stays on this machine.

Probabilities are not claimed to be calibrated and are no guarantee of safety. The event connection schedules eligible fact reads; it is not a global watcher and does not promise a model call for every event. Implementation, fixed reasons and quality telemetry live in the [adapter reference](agent/attn-adapter.md).

## Turn it off

These are alternatives: the first disables triage, the second also forgets the stored key. Neither calls a provider.

```sh
oberth attn off
oberth attn off --forget
```

Turning triage off keeps the deterministic notes and the runtime facts they come from, and changes no service control. Local quality records are not uploaded automatically; review the adapter reference before sharing them.
