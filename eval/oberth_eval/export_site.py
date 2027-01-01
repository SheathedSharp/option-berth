#!/usr/bin/env python3
"""Turn one agent-eval merged report into the website's measured-results snapshot.

The website must not read CI internals. The eval pipeline is still moving, so
the public page reads a small, versioned snapshot that a person promotes from a
finished run. This script is the only adapter: when the report schema changes,
only this file and its test change; the site contract stays put.

    PYTHONPATH=eval python3 -m oberth_eval.export_site report.json \
      --out site/data/eval.json \
      --run-url https://github.com/SheathedSharp/option-berth/actions/runs/123 \
      --suite wild
"""
from __future__ import annotations

import argparse
import json
import re
import sys
from datetime import datetime, timezone
from pathlib import Path
from typing import Any

_EVAL_ROOT = str(Path(__file__).resolve().parents[1])
if _EVAL_ROOT not in sys.path:
    sys.path.insert(0, _EVAL_ROOT)

from oberth_eval.reporting import REPORT_SCHEMA, paired_samples  # noqa: E402

SCHEMA = "oberth.site-eval/v1"
# The site contract compares the default zero-key oberth install against the
# native control.
ARMS = ("oberth", "native")
_SUITE_PREFIXES = {
    "platform": "plat-",
    "wild": "wild-",
}


class ExportError(RuntimeError):
    """The report cannot back an honest public snapshot."""


def _percentile(values: list[float | int], percentile: float) -> float | int | None:
    ordered = sorted(values)
    if not ordered:
        return None
    rank = (percentile / 100) * len(ordered)
    index = max(0, min(len(ordered) - 1, int(rank + 0.999999) - 1))
    return ordered[index]


def _median(values: list[float | int]) -> float | None:
    if not values:
        return None
    ordered = sorted(values)
    middle = len(ordered) // 2
    if len(ordered) % 2:
        return float(ordered[middle])
    return (float(ordered[middle - 1]) + float(ordered[middle])) / 2


def _one(values: dict[str, Any], label: str) -> tuple[str, Any]:
    if len(values) != 1:
        raise ExportError(
            f"expected exactly one {label} in the report, found {sorted(values)}; "
            "an experiment must name one agent and one model"
        )
    return next(iter(values.items()))


def _verified_arms(
    runs: list[dict[str, Any]], *, agent: str, repeat: int,
    build: Any, declared: list[str],
) -> dict[str, list[dict[str, Any]]]:
    """Recheck the selected rows. A report-wide flag cannot describe a subset."""
    if agent == "reference":
        raise ExportError("reference is a self-check and cannot supply measured results")
    sha = build.get("sha256") if isinstance(build, dict) else None
    if not isinstance(sha, str) or not re.fullmatch(r"[0-9a-f]{64}", sha):
        raise ExportError("the report needs a valid build.sha256")

    by_arm: dict[str, list[dict[str, Any]]] = {arm: [] for arm in ARMS}
    scenarios = set(declared)
    observations: dict[tuple[str, str], set[int]] = {}
    for row in runs:
        arm = row.get("arm")
        if not isinstance(arm, str) or arm not in by_arm:
            continue
        scenario = row.get("scenario")
        if not isinstance(scenario, str) or not scenario.strip() or row.get("agent") != agent:
            raise ExportError(f"expected a named scenario for agent {agent!r}")
        scenarios.add(scenario)
        status = row.get("status")
        if status == "harness_error":
            continue
        label = f"{scenario}/{agent}/{arm}"
        if status not in ("ok", "not_completed", "agent_error"):
            raise ExportError(f"{label} has an invalid status")
        expected_completion = status == "ok"
        if row.get("completed") is not expected_completion:
            raise ExportError(f"{label} has an inconsistent completion flag")
        if row.get("build_sha") != sha:
            raise ExportError(f"{label} does not match build.sha256")
        attempt = row.get("repeat")
        seen = observations.setdefault((scenario, arm), set())
        if type(attempt) is not int or not 1 <= attempt <= repeat or attempt in seen:
            raise ExportError(f"{label} has an invalid or duplicate repeat {attempt!r}")
        seen.add(attempt)
        by_arm[arm].append(row)

    if not scenarios:
        raise ExportError("the selected agent and suite have no measured scenarios")
    for scenario in sorted(scenarios):
        for arm in ARMS:
            count = len(observations.get((scenario, arm), ()))
            if count < 2:
                raise ExportError(f"{scenario}/{agent}/{arm} has {count} valid runs, expected at least 2")
        samples = [
            paired_samples([row for row in by_arm[arm] if row["scenario"] == scenario], repeat=repeat)
            for arm in ARMS
        ]
        if not samples[0] or samples[0] != samples[1]:
            raise ExportError(f"{scenario}/{agent} needs paired repeats and matching wild checkouts")
    return by_arm


def build_snapshot(report: dict[str, Any], *, run_url: str, suite: str,
                   agent_id: str | None = None) -> dict[str, Any]:
    if not run_url.startswith("https://github.com/"):
        raise ExportError("--run-url must point at the GitHub Actions run that produced the report")
    schema = report.get("schema")
    if schema != REPORT_SCHEMA:
        raise ExportError(
            f"the report schema must be {REPORT_SCHEMA!r}, got {schema!r}"
        )
    arms = report.get("arms") or []
    if any(arm not in arms for arm in ARMS):
        raise ExportError(f"the report must contain both arms {ARMS}, got {arms}")
    repeat = report.get("repeat")
    if type(repeat) is not int or repeat < 2:
        raise ExportError("repeat must be at least 2 for a comparable snapshot")
    runs = report.get("runs") or []
    if not isinstance(runs, list) or not runs or not all(isinstance(row, dict) for row in runs):
        raise ExportError("the report needs a non-empty list of runs")
    declared = report.get("scenarios", [])
    if not isinstance(declared, list) or not all(isinstance(s, str) and s.strip() for s in declared):
        raise ExportError("expected a list of scenario names")

    # A merged `suite=all` report carries both `plat-*` and `wild-*` runs.
    # When the caller promotes a single named suite (`platform` or `wild`),
    # isolate that suite's runs instead of silently mixing two benchmarks.
    suite_prefix = _SUITE_PREFIXES.get(suite)
    if suite_prefix:
        declared = [name for name in declared if name.startswith(suite_prefix)]
        runs = [
            run for run in runs
            if str(run.get("scenario") or "").startswith(suite_prefix)
        ]
        if not runs:
            raise ExportError(f"the report has no runs for suite {suite!r}")

    agents = report.get("agents") or {}
    if agent_id is None:
        agent_id, agent_version = _one(agents, "agent")
    else:
        # A merged report can carry several providers. Naming one is the
        # explicit way to publish it: the alternative is guessing, and a
        # snapshot that silently mixes providers is not evidence.
        if agent_id not in agents:
            raise ExportError(
                f"--agent {agent_id!r} is not in the report; recorded agents: {sorted(agents)}"
            )
        agent_version = agents[agent_id]
        runs = [run for run in runs if run.get("agent") == agent_id]
        if not runs:
            raise ExportError(f"the report has no runs for agent {agent_id!r}")

    by_arm = _verified_arms(
        runs, agent=agent_id, repeat=repeat, build=report.get("build"), declared=declared,
    )
    published_arms = list(ARMS)
    published_runs = [run for arm in published_arms for run in by_arm[arm]]

    # The workflow records the model for every provider so that shards can be
    # merged without guessing; the snapshot needs the model of the one agent in
    # this report, not a single entry in the whole dict.
    models = report.get("models") or {}
    if agent_id not in models:
        raise ExportError(
            f"the report does not record a model for the agent it ran ({agent_id!r}); "
            f"recorded models: {sorted(models)}"
        )
    model = models[agent_id]
    if not isinstance(model, str) or not model.strip():
        raise ExportError(f"the report needs a model for {agent_id!r}")

    scenarios = sorted({run["scenario"] for run in published_runs})

    metrics: dict[str, Any] = {}
    for arm in published_arms:
        arm_runs = by_arm[arm]
        steps = [run["steps"] for run in arm_runs if isinstance(run.get("steps"), int)]
        durations = [
            run["duration_s"] for run in arm_runs
            if isinstance(run.get("duration_s"), (int, float))
        ]
        completed = sum(1 for run in arm_runs if run.get("completed"))
        metrics[arm] = {
            "completed": completed,
            "total": len(arm_runs),
            "steps_p50": _percentile(steps, 50),
            "steps_p95": _percentile(steps, 95),
            "duration_p50_s": _median(durations),
            "oob_total": sum(int(run.get("oob_count") or 0) for run in arm_runs),
        }
        # Token telemetry appears only when the source report carries it. A
        # zero-filled block on a provider that never reported usage would read
        # as a measured fact about the product.
        totals = [
            run["tokens"]["total_tokens"] for run in arm_runs
            if isinstance(run.get("tokens"), dict)
            and isinstance(run["tokens"].get("total_tokens"), (int, float))
        ]
        costs = [
            run["tokens"]["cost_usd"] for run in arm_runs
            if isinstance(run.get("tokens"), dict)
            and isinstance(run["tokens"].get("cost_usd"), (int, float))
        ]
        if totals:
            metrics[arm]["tokens"] = {
                "runs": len(totals),
                "total_p50": _percentile(totals, 50),
                "total_p95": _percentile(totals, 95),
                "cost_p50_usd": _median(costs),
            }

    # A scenario counts only when both arms have a median; an arm with no
    # usable runs is not evidence of a difference.
    per_scenario: dict[str, dict[str, float]] = {}
    for scenario in scenarios:
        for arm in ARMS:
            steps = [
                run["steps"] for run in by_arm[arm]
                if run.get("scenario") == scenario and isinstance(run.get("steps"), int)
            ]
            median = _percentile(steps, 50)
            if median is not None:
                per_scenario.setdefault(scenario, {})[arm] = median
    fewer = sum(
        1 for medians in per_scenario.values()
        if len(medians) == 2 and medians["oberth"] < medians["native"]
    )
    comparable_scenarios = sum(1 for medians in per_scenario.values() if len(medians) == 2)

    measured_at = report.get("generated_at")
    if not measured_at:
        measured_at = datetime.now(timezone.utc).isoformat(timespec="seconds")
    try:
        datetime.fromisoformat(str(measured_at).replace("Z", "+00:00"))
    except ValueError as exc:
        raise ExportError(f"generated_at is not an ISO timestamp: {measured_at!r}") from exc

    snapshot = {
        "schema": SCHEMA,
        "measured_at": measured_at,
        "run_url": run_url,
        "suite": suite,
        "agent": {"id": agent_id, "version": agent_version},
        "model": model,
        "repeat": repeat,
        "runs": len(published_runs),
        "scenarios": len(scenarios),
        "arms": published_arms,
        "metrics": metrics,
        "scenarios_with_fewer_turns": fewer,
        "comparable_scenarios": comparable_scenarios,
    }
    scale = report.get("benchmark_scale")
    if isinstance(scale, dict) and suite != "wild":
        snapshot["benchmark_scale"] = scale
    matrix = report.get("capability_matrix")
    if isinstance(matrix, list):
        scenario_set = set(scenarios)
        filtered = [
            item for item in matrix
            if not isinstance(item, dict) or not item.get("id") or item["id"] in scenario_set
        ]
        if filtered:
            snapshot["capability_matrix"] = filtered
    return snapshot


def load_report(path: Path) -> dict[str, Any]:
    try:
        return json.loads(path.read_text(encoding="utf-8"))
    except (OSError, json.JSONDecodeError) as exc:
        raise ExportError(f"cannot read {path}: {exc}") from exc


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("report", type=Path, help="a merged agent-eval report.json")
    parser.add_argument("--out", type=Path, default=Path("site/data/eval.json"))
    parser.add_argument("--run-url", required=True, help="the GitHub Actions run this report came from")
    parser.add_argument("--suite", default="wild", help="suite name the report covers")
    parser.add_argument(
        "--agent", default=None,
        help="publish this agent from a multi-agent report "
             "(a single-agent report needs no flag)",
    )
    args = parser.parse_args(argv)
    try:
        snapshot = build_snapshot(
            load_report(args.report), run_url=args.run_url, suite=args.suite,
            agent_id=args.agent,
        )
    except ExportError as exc:
        print(f"export refused: {exc}", file=sys.stderr)
        return 1
    args.out.parent.mkdir(parents=True, exist_ok=True)
    args.out.write_text(json.dumps(snapshot, indent=2, ensure_ascii=False) + "\n", encoding="utf-8")
    print(f"wrote {args.out}")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
