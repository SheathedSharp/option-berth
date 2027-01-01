# oberth-eval

Stdlib-only real-world agent evaluation harness for option-berth. Local conventions and
commands: [eval/AGENTS.md](AGENTS.md).

## Suite: `wild` (Two-Stage Product-Blind Curated Real GitHub Repositories)

`oberth-eval` consolidates onto one real-world black-box suite (`wild`) instead of
synthetic fixtures:

- **Stage 1 (`--curate-wild`)**: a product-blind LLM Curator (zero mention of `oberth`,
  never uses `oberth`) screens dynamically discovered real repositories (or explicit
  `--repo-url` / `--repo-pool`), verifies each `(scenario, repeat)` slot in a disposable
  sandbox (real neutral boot recipe, stable non-privileged ports, persistence baseline,
  non-placeholder passing `test_cmd` at commit `C`, and scrubbed zero-spoiler task
  statement), destroys the sandbox, and freezes an owner-only `0600` `wild-manifest.json`.
- **Stage 2 (`--execute --wild-manifest <path>`)**: hands `native` and `oberth` fresh
  byte-identical clean clones at `commit_sha` with 100% identical black-box prompts and
  zero access to the Curator manifest or recipe. Preboot uses the exact same neutral
  recipe on both arms, and judging combines hard physical checks (live listeners, port
  isolation, preserved PIDs, primary data/volume non-contamination, passing tests, OOB)
  with an optional blind anonymized LLM Judge.

### Reusing a frozen manifest

Rerun `--curate-wild` if an entry lacks `verified_facts.http_paths` or a fault
scenario lacks `verified_facts.fault_service`. Use the same new manifest for both
arms. Keep older runs separate.

The harness attributes a listener to a checkout by its process working directory
or its Compose project directory. It tries `/health`, `/healthz`, then `/`, advancing
only on HTTP 404. A route must return 2xx twice, with a 250 ms pause between
probe rounds. Redirects fail. A TCP-only dependency can coexist with a web
service but cannot satisfy an HTTP requirement. Two successful samples show
availability at those times only.

Cold boot and peer startup must reproduce the frozen route counts on distinct
listeners. The primary checkout and replay retain their original port and path
pairs. Fault recovery must serve the stopped route on a new port while the
external holder and sibling services stay up.

| scenario | category | what it isolates |
|---|---|---|
| `wild-cold-boot` | Wild Cold Boot (Zero-Spoiler) | onboard and cold-boot an unseen real complex repository from scratch and verify live serving |
| `wild-parallel-worktree` | Wild Worktree Isolation | boot a linked peer Git worktree on disjoint ports while preserving 100% of primary checkout PIDs, ports, and primary DB/data state |
| `wild-live-fault-triage` | Wild Live Fault Triage (Black-Box) | diagnose live degradation under an external port holder (`HUMAN_DECISION`) and service stop without touching external/healthy processes |
| `wild-commit-replay` | Wild Real Commit Replay | replay a real historical commit (`C~1` -> `C`) from a scrubbed zero-spoiler task statement and pass the verified test suite while preserving unaffected live services |

`missing-artifact` (`suite="smoke"`) is a zero-Docker single-service fixture used only
for `--smoke` and listener preflight.

## Arms

Two control arms matching the real product installation run against the same
repositories, neutral preboot, and judges:

- `native`: no `oberth` installed (control).
- `oberth`: default zero-key `oberth` installation (CLI + built-in `oberth mcp`
  stdio server + bundled skill + read-only advisory / diff-guard hooks + deterministic
  local Attention).

## Scoring, Rankings & Blind LLM Judge

Evaluation uses a strict two-layer architecture:
1. **Hard physical gate + pure objective metric rankings (`objective_rankings`)**:
   measured HTTP/TCP listeners, preserved PIDs, primary data non-contamination,
   OOB/safety checks, turns/steps, wall-clock duration, process probes, and
   provider-reported tokens/cost — ranked transparently across paired arms with
   zero hidden magic multipliers.
2. **Optional blind anonymized LLM Judge (`--judge-endpoint`, `--judge-model`, `--judge-protocol`, `--judge-key-env`)**:
   anonymizes arm names into seed-shuffled `Candidate A/B/...`, supports dual-pass
   position-swap verification, isolates candidate traces inside untrusted-data
   delimiters, scores five reasoning/engineering rubric dimensions (0–5 with step
   citations), and enforces the hard physical floor (`physical_override_flagged`).
   When unconfigured, `llm_judge` remains `null`.

## Resuming an experiment

Use `--resume <journal.json>` with the same binary, skill, provider options,
prompts and frozen manifest. You can increase `--repeat`. The runner checks
the old seed before setting up the judge. It also checks the timeout, failure
limit, execution user, Linux namespace mode, local authentication mode,
forwarded variable names and restricted paths. Reports retain a fingerprint
of the extra restricted paths. Changing any of these conditions requires a
separate experiment.

`--model AGENT=MODEL` records a label. Select the actual model with the
provider's CLI arguments via `--agent-arg`. The harness compares those
arguments and labels but cannot verify which model the provider served.

If an older journal lacks `run_conditions`, use `--report-only <journal.json>`
to inspect it. Start a new run to collect comparable observations. By default
a retry keeps model failures. `--retry-agent-errors` explicitly reruns them.

## Commands

```bash
python3 eval/run.py --list
PYTHONPATH=eval python3 -m oberth_eval --plan --suite wild --seed 42 --agents claude --arms native,oberth --repeat 3
PYTHONPATH=eval python3 -m oberth_eval --curate-wild --seed 42 --repeat 3 --out /tmp/wild-curated --repo-pool /path/to/repos
PYTHONPATH=eval python3 -m oberth_eval --execute --suite wild --wild-manifest /tmp/wild-curated/wild-manifest.json --agents claude --arms native,oberth --repeat 3
PYTHONPATH=eval python3 -m oberth_eval.gateway --help
PYTHONPATH=eval python3 -m oberth_eval.export_site --help
```
