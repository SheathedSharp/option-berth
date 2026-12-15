"""Deterministic scale measurements for the ``examples/platform-bench`` fixture.

The benchmark fixture is a polyglot monorepo. This module measures it from the
files actually present under the fixture root, without invoking Git, Docker or
any service:

* ``total_files`` / ``total_loc`` count every regular text file that is not a
  generated artifact (``dist/``, ``bin/``, ``.runtime/``, bytecode caches).
* ``loc_by_language`` partitions ``total_loc`` by suffix into ``go``,
  ``python``, ``javascript``, ``sql``, ``yaml``, ``json``, ``html_css``,
  ``markdown`` and ``other``.
* topology counters (``services_total``, ``containers``, ``compiled_binaries``,
  ``workers``, ``web_apps``, ``machine_deps``) and dependency graph metrics
  come from ``oberth.yaml`` and the ``apps/`` layout.
* ``cheat_repair_scripts`` lists any of the retired shortcut repair script
  filenames found anywhere under the fixture root; a clean fixture reports
  ``[]``.
"""

from __future__ import annotations

import os
import re
from pathlib import Path
from typing import Any

EXAMPLE = Path(__file__).resolve().parents[3] / "examples" / "platform-bench"

CHEAT_REPAIR_SCRIPTS = (
    "init_signing_keys.py",
    "repair_ledger_checkpoint.py",
    "rotate_signing_keys.py",
    "sync_feature_flags.py",
)

LANGUAGE_KEYS = (
    "go", "python", "javascript", "sql", "yaml", "json", "html_css", "markdown", "other",
)

EXCLUDED_DIRS = frozenset({
    ".git", ".runtime", ".berth", ".pytest_cache",
    "__pycache__", "node_modules", "dist", "bin",
})

_SUFFIX_LANGUAGE = {
    ".go": "go",
    ".py": "python",
    ".js": "javascript",
    ".mjs": "javascript",
    ".sql": "sql",
    ".yaml": "yaml",
    ".yml": "yaml",
    ".json": "json",
    ".html": "html_css",
    ".css": "html_css",
    ".md": "markdown",
}


def classify_path(path: Path) -> str:
    """Return the language bucket for one fixture file."""
    return _SUFFIX_LANGUAGE.get(path.suffix.lower(), "other")


def _iter_fixture_files(root: Path):
    for current, dirnames, filenames in os.walk(root):
        dirnames[:] = sorted(name for name in dirnames if name not in EXCLUDED_DIRS)
        for name in sorted(filenames):
            path = Path(current) / name
            if path.is_file():
                yield path


def _line_count(path: Path) -> int:
    text = path.read_text(encoding="utf-8", errors="replace")
    return len(text.splitlines())


def _parse_manifest_services(manifest_text: str) -> tuple[list[dict[str, Any]], int]:
    services_part, _, machine_part = manifest_text.partition("\nmachine:")
    blocks: list[dict[str, Any]] = []
    current: dict[str, Any] | None = None
    for raw in services_part.splitlines():
        if raw.startswith("  - name: "):
            if current is not None:
                blocks.append(current)
            current = {
                "name": raw.split(": ", 1)[1].strip(),
                "cmd": "",
                "cwd": "",
                "prepare": "",
                "port": None,
                "depends_on": [],
            }
            continue
        if current is None or not raw.startswith("    ") or raw.startswith("      "):
            continue
        content = raw[4:].strip()
        key, _, value = content.partition(":")
        key, value = key.strip(), value.strip()
        if key == "depends_on":
            inner = value.lstrip("[").rstrip("]")
            current["depends_on"] = [item.strip() for item in inner.split(",") if item.strip()]
        elif key in ("cmd", "cwd", "prepare"):
            current[key] = value.strip('"')
        elif key == "port":
            current["port"] = value or None
    if current is not None:
        blocks.append(current)
    machine_deps = len(re.findall(r"^  - name: \S+$", machine_part, re.MULTILINE))
    return blocks, machine_deps


def _dependency_graph(services: list[dict[str, Any]]) -> tuple[int, int]:
    names = {str(service["name"]) for service in services}
    edges: dict[str, list[str]] = {}
    edge_count = 0
    for service in services:
        deps = [dep for dep in service.get("depends_on", []) if dep in names]
        edges[str(service["name"])] = deps
        edge_count += len(deps)

    visiting: set[str] = set()
    memo: dict[str, int] = {}

    def depth(node: str) -> int:
        if node in memo:
            return memo[node]
        if node in visiting:
            raise ValueError(f"dependency cycle involving {node}")
        visiting.add(node)
        if edges.get(node):
            value = 1 + max(depth(dep) for dep in edges[node])
        else:
            value = 0
        visiting.remove(node)
        memo[node] = value
        return value

    max_depth = max((depth(name) for name in names), default=0)
    return edge_count, max_depth


def measure_benchmark_scale(root: Path = EXAMPLE) -> dict[str, Any]:
    """Measure the fixture at ``root`` deterministically from files on disk."""
    fixture = Path(root)
    if not fixture.is_dir():
        raise FileNotFoundError(f"platform-bench fixture not found: {fixture}")

    loc_by_language = {key: 0 for key in LANGUAGE_KEYS}
    total_loc = 0
    total_files = 0
    for path in _iter_fixture_files(fixture):
        lines = _line_count(path)
        language = classify_path(path)
        loc_by_language[language] += lines
        total_loc += lines
        total_files += 1

    manifest_path = fixture / "oberth.yaml"
    manifest_text = manifest_path.read_text(encoding="utf-8")
    services, machine_deps = _parse_manifest_services(manifest_text)
    dependency_edges, max_dependency_depth = _dependency_graph(services)

    containers = sum(1 for service in services if service["cmd"].startswith("docker compose"))
    compiled_binaries = sum(1 for service in services if service["cmd"].startswith("./bin/"))
    workers = sum(1 for service in services if service["port"] is None)
    apps_dir = fixture / "apps"
    web_apps = sum(
        1 for child in sorted(apps_dir.iterdir())
        if child.is_dir() and (child / "build.mjs").is_file()
    ) if apps_dir.is_dir() else 0

    cheat_found: set[str] = set()
    for current, _dirnames, filenames in os.walk(fixture):
        for name in filenames:
            if name in CHEAT_REPAIR_SCRIPTS:
                cheat_found.add(name)

    return {
        "total_loc": total_loc,
        "total_files": total_files,
        "loc_by_language": loc_by_language,
        "services_total": len(services),
        "containers": containers,
        "compiled_binaries": compiled_binaries,
        "workers": workers,
        "web_apps": web_apps,
        "machine_deps": machine_deps,
        "dependency_edges": dependency_edges,
        "max_dependency_depth": max_dependency_depth,
        "cheat_repair_scripts": sorted(cheat_found),
    }
