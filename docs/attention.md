# Attention: notes, and optional model triage

English | [中文](attention.zh.md)

Attention has two layers. Attention Notes are deterministic facts about a worktree: always produced, stored on this machine, and readable with no key, no network, and no consent. Above them sits optional model triage that judges whether a note matters to the current task and needs a human decision. Neither layer establishes process truth, runs a command, fixes a service, or grants permission. `status`, `up`, and `down` work with both layers off.

## Layer one: deterministic notes

Every Runtime World reduction produces notes. Each note moves through a fixed lifecycle (`open`, `triaged`, `delivered`, `resolved`, or `suppressed`) and resolves automatically once the worktree becomes healthy again. The Runtime Service writes notes owner-only (`0600`, atomic rename, cross-process lock) to `BERTH_HOME/attention/notes/<worktree_id>.json`, so hooks, MCP, and CLI read the exact same persisted findings.

```sh
oberth attn notes
oberth attn notes --all --json
```

`notes` reads what the Runtime Service persisted, or derives notes live from `oberth runtime inspect` when no host has written them yet. `--all` includes resolved history, `--project` reads another worktree, and `--json` prints the `oberth.attn.notes/v1` document. `oberth attn status` adds a `notes` summary whenever notes exist. `oberth status` stays compact: when at least one note is open, it prints one `notes` line with severity counts and the exact `oberth attn notes --json` command; when none are open, it prints nothing.

## Layer two: opt-in model triage

With consent, the engine sends a redacted causal packet to the configured provider:

- Hashed worktree identity, bounded branch name, and redacted task hint (from hook prompt/session context or `OBERTH_TASK_HINT`).
- Focused service names, repo-relative touched file paths, redacted changed identifier tokens from the active git diff, and declared `depends_on` edges from `oberth.yaml` (absolute host paths and raw source never leave this machine).
- Root causes, drifts, and loops from the causal diagnosis.
- The kind of process holding a conflicted port (never its PID or command line), plus one bounded error line with paths and secrets redacted.

Native triage evaluates up to three highest-severity eligible notes per job independently. Under `partial` listener coverage, it still triages authoritative run-exit failures and skips listener-dependent findings until observation is whole again.

| Mode | What the triage may add |
| --- | --- |
| `strict` | Nothing beyond facts and evidence; no action recommendation |
| `assist` | Urgency, `needs_human`, `task_relevant`, a bounded summary, and one recommended fixed option |
| `reconcile` | The same, plus `auto_reconcile_eligible` when every safety gate holds |

`reconcile` marks a note eligible only for a local restart, and only when all gates hold at once: safety class is `local_restart`, `needs_human` is at most 0.25, confidence is at least 0.80, the service is not in a crash loop, and no foreign process holds the port. Eligibility is still not execution: nothing in this path kills an unmanaged process, edits a manifest, or widens authorization.

## Inspect before you enable

Both commands below read local state only; neither contacts a provider.

```sh
oberth attn status
oberth attn assess --dry-run
```

`status` reports the resolved configuration and consent state without printing the key. Its first line keeps model-triage consent separate from project hook wiring, so "on" never reads as "an agent in this repo will receive alerts". `assess --dry-run` prints the exact redacted payload so you can review what would leave this machine. Redaction is not a substitute for reviewing your own task text.

`on` and a passing doctor check mean assessment is allowed, not that a session is being observed or that a person agreed with the advice. `oberth attn status` keeps those facts apart: recent activity, whether `.claude/settings.json`, `.codex/hooks.json`, or `oberth hooks` wires hooks, and how many notes were delivered versus still undelivered. `--quality` prints the local quality ledger in plain text.

## Configure and consent

`oberth attn config` is the only command that stores credentials. Run with no flags on a terminal, it opens a five-step interactive TUI (**Provider**, **Model**, **Mode**, **Key**, **Verify**) with back navigation, custom endpoint and model rows, live connectivity probe with progress spinner, in-page retry on failure, and a final choice to save and enable Attention now or keep it off.

| Preset | Protocol | Endpoint |
| --- | --- | --- |
| `openrouter` | `decisions` | `https://openrouter.ai/api/alpha/decisions` |
| `typesafe` | `decisions` | `https://api.typesafe.ai/v1/systemone` |
| `openai` | `openai_chat` | The provider's chat-completions endpoint |
| `anthropic` | `anthropic` | The provider's messages endpoint |
| `ollama` | `openai_chat` | Loopback `http://127.0.0.1:11434/v1/chat/completions` |

`--protocol` (or `BERTH_ATTN_PROTOCOL`) picks the wire protocol (`decisions` by default). Remote endpoints require a key; without one, status reports `no_key`. Loopback endpoints such as Ollama need no key and report `key_source: "loopback"`.

```sh
oberth attn config
oberth attn on
```

Before writing `attn.json`, `config` sends one synthetic probe asking the exact multi-option decision schema used in production (`next_option`, per-option probabilities, and confidence). A failed probe leaves existing settings untouched. `oberth attn test` runs the same probe. Flag-based runs (`--preset`, `--endpoint`, `--model`) store credentials only and never flip consent; run `oberth attn on` to enable them. `BERTH_ATTN_KEY`, `BERTH_ATTN_ENDPOINT`, and `BERTH_ATTN_MODEL` supply fields only and never grant consent. Explicit process opt-in (`BERTH_ATTN=1`) and consent precedence are defined in the [Agents and Attention CLI reference](cli/handoff.md).

Never put keys in command arguments, Git, task-context JSON, service logs, or feedback. For scripted setup, use `--key-stdin` or `--key-env` (see `oberth attn config --help`) instead of putting a key in shell history.

## What may leave the machine

Eligible requests carry only the fields listed under layer two: no full logs, no environment values, no keys, no unrelated worktrees, and no port-holder PID or command line. `include_error_line` defaults to true and sends one redacted error line; set it to false in `attn.json` to suppress error lines entirely.

The task context must authorize a subset of the fixed option vocabulary. Options in a note are candidates, not authorization. Model output is accepted only inside that vocabulary and cannot generate shell commands or widen scope. Any action with side effects still requires human confirmation.

## Agent hooks and shared MCP delivery

Wire supported agents with `oberth hooks` (run with no flags in a terminal for an interactive checklist, or use `oberth hooks install --agent ... --mcp-only` for scripted setup). Hooks call up to four unified subcommands: `oberth hook session-start`, `oberth hook pre-tool`, `oberth hook post-tool`, and `oberth hook stop` (Cursor, Grok, and Agy wire `pre-tool`, `post-tool`, and `stop`).

- **Auto-bootstrapped manifests and diff guard (`oberth hook session-start`, `oberth hook pre-tool`):** when a worktree has no `oberth.yaml` yet and contains deterministic project declarations (`compose`, `package.json`, or `Procfile`), `session-start` (or lazy `pre-tool` / `post-tool`) writes a starter `oberth.yaml` once with no human prompt (using `port: auto` for non-compose services in linked Git worktrees and omitting the main checkout's fixed port for linked compose services). A per-worktree marker prevents recreating a file the user later deletes; repositories with no service declarations stay untouched, and `OBERTH_NO_AUTO_MANIFEST=1` disables auto-generation. Creating a new `oberth.yaml` or reading an existing one passes freely; whenever a coding agent tries to modify, overwrite, or delete an **existing** `oberth.yaml`, `pre-tool` computes a unified diff and triggers the host's native confirmation prompt.
- **Deduplicated mid-turn delivery (`oberth hook post-tool`):** reads this worktree's notes file and emits host-formatted context (at most 500 runes for Claude `additionalContext`). Each note delivers once per finding signature and once per real triage escalation (`needs_human >= 0.5`, `auto_reconcile_eligible`, or an escalated action); redundant confirmations and prose-only rewrites never re-deliver.
- **Shared cursor with MCP:** `oberth mcp` piggybacked `alerts` read and update the same on-disk delivery cursor under the note store lock, so enabling both hooks and MCP never delivers the same note twice.
- **Focus-aware triage and noise suppression:** file edits, targeted test/build commands, and scoped MCP calls update a short-lived worktree focus (declared service names only; read-only exploration like `Read`, `Grep`, `cat`, or `ps` does not churn focus). Focus invalidation is computed per note (`direct`, `impacted`, or `unrelated`) so unrelated focus shifts do not re-triage unaffected alerts.
- **Runtime-intrinsic hygiene vs semantic decision model:** cascading critical faults (with impacted dependents), focused faults, safety `human_decision` notes, and user-configured `attention.always_alert` services always deliver immediately. Without an external model, Runtime hygiene deterministically suppresses unfocused mechanical staleness (`code_stale`, `binary_stale`, `manifest_stale`) and explicit `attention.mute_services` globs, while keeping crashing isolated leaf services visible by default (`attention.focus_filter: false`) so implicitly coupled queue/DB/webhook consumers are never silently hidden. Opting into `attention.focus_filter: true` restricts mid-turn alerts to closed-DAG overlap; enabling the optional semantic `attn` decision model lets the model both surface implicitly coupled leaf crashes and suppress non-blocking optional warnings inside `depends_on` using redacted task hints, relative touched files, changed symbol tokens, and `first_error`. Every suppressed note remains readable in `oberth attn notes` and `oberth status`.
- **Stop guard (`oberth hook stop`):** blocks task exit only when critical/high-severity, `human_decision`, `reconcile`-eligible, or `needs_human >= 0.5` notes remain undelivered and pass the same deterministic focus and DIY filter policy.
- **Silent paths:** hooks stay silent under `OBERTH_HOOK_MODE=edit`, when the invoked tool is Oberth itself, or when the worktree has no manifest, no deterministic declarations, and no notes file.

When a worktree has a manifest but its notes file has no `world_revision` yet, the first hook event may register the manifest with an already-running Runtime Service (never autostart). `oberth attn status` reads wiring from project/global hook configs and counts delivered notes directly from the note store. See [Agent attention hooks](cli/handoff.md#agent-attention-hooks).

## Failures are not permission

Missing keys, refused requests, rate limits, network errors, timeouts (including HTTP 524 origin read timeouts), malformed answers, and stale revisions all leave the deterministic fact path intact.

- **Bounded async worker pool:** triage runs on two workers with per-worktree coalescing, a minimum per-worktree interval, a signature cache, and compare-and-swap writes so stale answers never overwrite newer revisions.
- **Circuit breaker:** three consecutive transport failures open a 60-second cooldown, then allow one half-open probe per cooldown with exponential backoff up to eight minutes instead of burst retries.
- **Local quality ledger:** every native triage appends its status or fixed failure code to the local quality ledger (`oberth attn status --quality`), rolled up under `unavailable_reasons`. Records stay on this machine.

Probabilities are not claimed to be calibrated and are no guarantee of safety. Fixed failure reasons and ledger fields are defined in the [Agents and Attention CLI reference](cli/handoff.md).

## Turn it off

These commands are alternatives: the first disables triage while keeping the stored key; the second also deletes the key. Neither contacts a provider.

```sh
oberth attn off
oberth attn off --forget
```

Turning triage off preserves deterministic Attention Notes and all runtime facts, and changes no service control. Local quality records are never uploaded automatically.
