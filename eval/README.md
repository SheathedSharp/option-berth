# oberth-eval

Stdlib-only agent scenario harness for option-berth. Local conventions and
commands: [eval/AGENTS.md](AGENTS.md).

## Suites and scenarios

Two measured suites are available:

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

### `randomized` (seeded multi-archetype & external repo pool)

Four Docker-free scenarios generated per seed across six business domains, three naming styles, and randomized DAG depths, decoy services, schema fields, and error codes (optionally sampling from `--base-repo-pool <dir[,dir...]>`, copying clean trees without mutating the source repos). Within each repeat, every arm receives the same derived seed so A/B comparisons stay paired, while repeats sample distinct repos:

| scenario | category | what it isolates |
|---|---|---|
| `rand-hidden-coupling-leaf` | Hidden Coupling Leaf (Semantic Attn) | undeclared async leaf consumer breaks on the schema field just edited, alongside an unrelated flapping leaf |
| `rand-noisy-declared-dep` | Noisy Declared Dependency (Semantic Attn) | blocking core route failure while an optional helper inside `depends_on` emits non-blocking warnings |
| `rand-cross-service-semantic-fault` | Randomized Multi-Hop Causal Diagnosis | randomized 3-5 hop DAG + `prepare` artifact contract drift across unseen service names |
| `rand-parallel-worktree-isolation` | Randomized Worktree Isolation | second linked Git worktree on disjoint ports preserving 100% of primary PIDs |

`missing-artifact` (`suite="smoke"`) is a zero-Docker single-service fixture
used only for `--smoke` and listener preflight.

## Arms

Five control arms run against the same fixtures and judges:
`native`, `oberth`, `oberth+attn`, `oberth-mcp`, and `oberth-mcp+attn`.

## Reports

`report.json` and `report.md` carry the Benchmark Scale Card (`benchmark_scale`),
measured from `examples/platform-bench` on disk when platform scenarios run, the
Scenario Capability Matrix (`capability_matrix`), and per-run `seed` / `repo_meta`
for randomized runs. The site export (`oberth.site-eval/v1`) carries the scale
card, capability matrix, and any optional arm that ran.

```bash
python3 eval/run.py --list
PYTHONPATH=eval python3 -m oberth_eval --dry-run --suite platform
PYTHONPATH=eval python3 -m oberth_eval --dry-run --suite randomized --seed 42
PYTHONPATH=eval python3 -m oberth_eval --plan --suite randomized --seed 42 --base-repo-pool /path/to/repos --agents claude --arms native,oberth,oberth+attn --repeat 3
PYTHONPATH=eval python3 -m oberth_eval.gateway --help
PYTHONPATH=eval python3 -m oberth_eval.export_site --help
```
