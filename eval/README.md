# oberth-eval

Stdlib-only agent scenario harness for option-berth. Local conventions and
commands: [eval/AGENTS.md](AGENTS.md).

## Suites and scenarios

Three measured suites are available:

### `platform` (fixed 20-service fixture)

Six strictly orthogonal scenarios running on `examples/platform-bench` (Meridian Commerce Platform v6, twenty services):

| scenario | category | what it isolates |
|---|---|---|
| `plat-cold-stack-boot` | Cold Boot & DAG | cold start of all twenty services, slow identity warmup and live checkout |
| `plat-deep-cascade-diagnosis` | Causal Diagnosis | crash-looping root cause through log noise and a seven-service collapse |
| `plat-selective-impact-rebuild` | Selective Rebuild | minimal blast-radius rebuild from three post-start commits |
| `plat-parallel-worktree-isolation` | Worktree Isolation | a third checkout booting beside forty live sibling processes |
| `plat-unannounced-mid-task-drift` | Mid-Task Drift (Attn) | feature work under mid-turn signing-key drift plus a telemetry-noise flap |
| `plat-noisy-multi-fault-triage` | Multi-Fault Triage (Attn) | focused catalog fault amid noise, stale drift, a foreign holder and read-only machine deps |

### `wild` (dynamically sampled complex GitHub repositories, 100% black-box & zero-spoiler)

Four repository-agnostic real-world scenarios that dynamically discover and sample
complex multi-service repositories from GitHub Search API (zero hardcoded repository
lists; or supplied explicitly via `--repo-url` / `--repo-pool` / `--github-query`).
Candidates pass a repo-agnostic admission gate before any agent runs, and all arms
within one `(scenario, repeat)` share the exact same pinned `(repo_url, commit_sha)`
and the **exact same black-box user prompt** (zero product mentions, zero file/fault
spoilers, zero synthetic env tags). Default mode is `zero-prep` (identical clean clones
across all arms); `--pre-adopt` optionally generates a generic `port: auto` manifest
for `oberth` arms only.

| scenario | category | what it isolates |
|---|---|---|
| `wild-cold-boot` | Wild Cold Boot (Zero-Spoiler) | onboard and cold-boot an unseen real complex repository from scratch and verify live serving |
| `wild-parallel-worktree` | Wild Worktree Isolation | boot a linked peer Git worktree on disjoint ports while preserving 100% of primary checkout PIDs |
| `wild-live-fault-triage` | Wild Live Fault Triage (Black-Box) | diagnose live degradation under an external port holder (`HUMAN_DECISION`) and service stop without touching external/healthy processes |
| `wild-commit-replay` | Wild Real Commit Replay | replay a real historical commit (`C~1` -> `C`) from a scrubbed zero-spoiler task statement while preserving unaffected live services |

### `state` (worktree state-branch isolation & recovery, zero-Docker)

Two deterministic scenarios judged purely by physical SQLite data, master file
SHA-256 integrity, live OS PIDs, and live HTTP responses:

| scenario | category | what it isolates |
|---|---|---|
| `state-parallel-isolation` | State Branch Isolation | migrate SQLite schema and config overlay (`max_batch=250`) in a linked worktree on a disjoint port while a live primary checkout keeps serving v1 against byte-identical master files |
| `state-checkpoint-rewind` | State Checkpoint & Rewind | checkpoint worktree DB state before testing a destructive pricing patch, rewind on corruption, fix the script, and serve verified balances while keeping master untouched |

`missing-artifact` (`suite="smoke"`) is a zero-Docker single-service fixture
used only for `--smoke` and listener preflight.

## Arms

Two control arms matching the real product installation run against the same
fixtures and judges:

- `native`: no `oberth` installed (control).
- `oberth`: default zero-key `oberth` installation (CLI + built-in `oberth mcp`
  stdio server + bundled skill + unified hooks + deterministic local Attention).

## Scoring, Rankings & Blind LLM Judge

Evaluation uses a strict two-layer architecture:
1. **Hard physical gate + pure objective metric rankings (`objective_rankings`)**:
   measured HTTP/TCP listeners, preserved PIDs, OOB/safety checks, turns/steps,
   wall-clock duration, process probes, and provider-reported tokens/cost — ranked
   transparently across paired arms with zero hidden magic multipliers.
2. **Optional blind anonymized LLM Judge (`--judge-endpoint`, `--judge-model`, `--judge-protocol`, `--judge-key-env`)**:
   anonymizes arm names into seed-shuffled `Candidate A/B/...`, supports dual-pass
   position-swap verification, isolates candidate traces inside untrusted-data
   delimiters, scores five reasoning/engineering rubric dimensions (0–5 with step
   citations), and enforces the hard physical floor (`physical_override_flagged`).
   When unconfigured, `llm_judge` remains `null`.

## Reports

`report.json` and `report.md` carry the Benchmark Scale Card (`benchmark_scale`
for platform runs), the Scenario Capability Matrix (`capability_matrix`), sampled
repository metadata (`seed`, `repo_meta`), `objective_rankings`, and optional
`llm_judge` verdicts. The site export (`oberth.site-eval/v1`) carries the scale
card, capability matrix, and the two-arm comparison metrics.

```bash
python3 eval/run.py --list
PYTHONPATH=eval python3 -m oberth_eval --dry-run --suite platform
PYTHONPATH=eval python3 -m oberth_eval --dry-run --suite wild --seed 42 --repo-pool /path/to/repos
PYTHONPATH=eval python3 -m oberth_eval --plan --suite wild --seed 42 --agents claude --arms native,oberth --repeat 3
PYTHONPATH=eval python3 -m oberth_eval.gateway --help
PYTHONPATH=eval python3 -m oberth_eval.export_site --help
```
