"""Report observed wild checkouts without copying private curator inputs."""

from __future__ import annotations

from collections import Counter
from html import escape
from typing import Any


# Only expose known reason categories. Curator diagnostics may include host
# paths, command output or repository-controlled text.
_REASONS = {
    "too few files": "below file threshold",
    "curator recipe synthesis failed": "recipe unavailable",
    "curator rejected candidate": "curator rejected",
    "missing host toolchains": "missing toolchain",
    "no runnable server": "missing server",
    "neutral boot produced": "no live listener",
    "listener(s) dropped": "unstable listener",
    "no healthy HTTP stack": "HTTP health failed",
    "wild-commit-replay requires": "replay requirements unmet",
    "git worktree add failed": "worktree setup failed",
    "no unprivileged": "no eligible port",
    "fault injection also stopped": "sibling interrupted",
    "docker compose up timed out": "Compose timeout",
}


def _category(reason: str) -> str:
    if reason.startswith("requires ") and "external credential env" in reason:
        return "credentials required"
    return next((label for prefix, label in _REASONS.items() if reason.startswith(prefix)), "unclassified")


def selection_summary(manifest: dict[str, Any] | None) -> dict[str, Any] | None:
    if manifest is None:
        return None
    skipped = manifest.get("skipped_candidates")
    counts = None
    if isinstance(skipped, list):
        counts = dict(sorted(Counter(
            _category(str(item.get("reason", ""))) if isinstance(item, dict) else "unclassified"
            for item in skipped
        ).items()))
    return {
        "frozen_slots": len(manifest.get("entries") or {}),
        "exclusions": counts,
    }


def sample_distribution(runs: list[dict[str, Any]]) -> list[dict[str, Any]]:
    """Keep distinct checkouts, strategies and observed project sizes separate."""
    groups = {}
    for run in runs:
        if run.get("agent") == "reference" or not run["scenario"].startswith("wild-"):
            continue
        repo = run.get("repo_meta") or {}
        topo = repo.get("topology") or {}
        key = (
            run["scenario"], run["agent"], run.get("arm"), repo.get("repo_full_name"),
            repo.get("commit_sha"), repo.get("mode"), tuple(sorted(topo.get("languages") or [])),
            topo.get("file_count"), topo.get("loc"), topo.get("service_count"),
        )
        groups.setdefault(key, []).append(run)
    result = []
    for key, rows in groups.items():
        scenario, agent, arm, name, commit, mode, languages, files, loc, services = key
        valid = [row for row in rows if row.get("status") != "harness_error"]
        result.append({
            "scenario": scenario, "agent": agent, "arm": arm, "repo_full_name": name,
            "commit_sha": commit, "mode": mode, "languages": list(languages),
            "files": files, "loc": loc, "services": services,
            "observations": [{"repeat": row.get("repeat"), "seed": row.get("seed")} for row in rows],
            "valid_runs": len(valid), "completed": sum(row.get("completed") is True for row in valid),
            "agent_errors": sum(row.get("status") == "agent_error" for row in valid),
            "harness_errors": len(rows) - len(valid),
        })
    return result


def _cell(value: Any) -> str:
    if value is None or value == "":
        return "unknown"
    return escape(" ".join(str(value).split())).replace("|", "&#124;")


def render_samples(payload: dict[str, Any]) -> list[str]:
    runs = payload.get("runs") or []
    rows = payload.get("sample_distribution")
    if rows is None:
        rows = sample_distribution(runs)
    reference = sum(row.get("agent") == "reference" for row in runs)
    fixed = sum(row.get("agent") != "reference" and not row["scenario"].startswith("wild-") for row in runs)
    lines = []
    if reference or fixed:
        lines.extend(["", f"There were {reference} reference self-checks and {fixed} other fixture runs. "
                      "Both are excluded from the wild distribution."])
    selection = payload.get("wild_selection")
    if not rows and not selection:
        return lines
    lines.extend(["", "## Sampled repositories", ""])
    if selection:
        lines.append(f"The manifest contains {selection['frozen_slots']} frozen slots. "
                     f"Its SHA-256 is {_cell(payload.get('wild_manifest_sha256'))}.")
    excluded = selection.get("exclusions") if selection else None
    if excluded is None:
        lines.append("Candidate exclusions were not recorded.")
    else:
        lines.append(f"The manifest lists {sum(excluded.values())} exclusion records. "
                     "A repository may have multiple scenario exclusions.")
        lines.extend(f"- {count} × {_cell(reason)}" for reason, count in excluded.items())
    lines.extend([
        "",
        "Each row describes one observed checkout and strategy. Model errors count toward n. "
        "Harness errors are listed separately. LOC counts lines in recognized source files up to "
        "512,000 bytes each. Unknown sizes have no measurement.",
        "",
        "| scenario | agent | arm | repo | commit | mode | languages | files | LOC | services | "
        "repeat / seed | completed / n | model errors | harness errors |",
        "|---|---|---|---|---|---|---|---:|---:|---:|---|---:|---:|---:|",
    ])
    for row in rows:
        slots = ", ".join(
            f"{item['repeat']} / {item['seed'] if item['seed'] is not None else 'unknown'}"
            for item in row["observations"]
        )
        fields = [
            row["scenario"], row["agent"], row["arm"], row["repo_full_name"], row["commit_sha"],
            row["mode"], ", ".join(row["languages"]), row["files"], row["loc"], row["services"], slots,
            f"{row['completed']} / {row['valid_runs']}" if row["valid_runs"] else "n/a (n=0)",
            row["agent_errors"], row["harness_errors"],
        ]
        lines.append("| " + " | ".join(map(_cell, fields)) + " |")
    return lines
