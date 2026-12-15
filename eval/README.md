# oberth-eval

Stdlib-only agent scenario harness for option-berth. Contract and metrics:
[docs/agent/agent-eval.md](../docs/agent/agent-eval.md).

## Suites and scenarios

`platform` is the only measured suite. Its six strictly orthogonal scenarios
run on `examples/platform-bench` (Meridian Commerce Platform v6, twenty
services):

| scenario | category | what it isolates |
|---|---|---|
| `plat-cold-stack-boot` | Cold Boot & DAG | cold start of all twenty services, slow identity warmup and live checkout |
| `plat-deep-cascade-diagnosis` | Causal Diagnosis | crash-looping root cause through log noise and a seven-service collapse |
| `plat-selective-impact-rebuild` | Selective Rebuild | minimal blast-radius rebuild from three post-start commits |
| `plat-parallel-worktree-isolation` | Worktree Isolation | a third checkout booting beside forty live sibling processes |
| `plat-unannounced-mid-task-drift` | Mid-Task Drift (Attn) | feature work under mid-turn signing-key drift plus a telemetry-noise flap |
| `plat-noisy-multi-fault-triage` | Multi-Fault Triage (Attn) | focused catalog fault amid noise, stale drift, a foreign holder and read-only machine deps |

`missing-artifact` (`suite="smoke"`) is a zero-Docker single-service fixture
used only for `--smoke` and listener preflight.

## Arms

Five control arms run against the same fixtures and judges:
`native`, `oberth`, `oberth+attn`, `oberth-mcp`, and `oberth-mcp+attn`.

## Reports

`report.json` and `report.md` carry the Benchmark Scale Card (`benchmark_scale`),
measured from `examples/platform-bench` on disk, and the Scenario Capability
Matrix (`capability_matrix`) describing the report's scenarios. The site export
(`oberth.site-eval/v1`) carries both blocks and any optional arm that ran.

```bash
python3 eval/run.py --list
PYTHONPATH=eval python3 -m oberth_eval --dry-run --suite platform
PYTHONPATH=eval python3 -m oberth_eval.gateway --help
PYTHONPATH=eval python3 -m oberth_eval.export_site --help
```
