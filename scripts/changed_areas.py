#!/usr/bin/env python3
"""Map changed paths and optional PR labels to the CI areas they require.

One place decides which check runs for a change. `ci.yml` reads this script's
outputs; the workflow files carry no path filter of their own, because a
skipped required workflow never reports and blocks the pull request.

Three tiers keep PR feedback fast without dropping release-grade verification:
- Tier 1 (fast Linux per-PR): docs_skill, engine, statebranch, git, examples,
  readiness, eval, scripts, packaging, site, ci.
- Tier 2 (targeted cross-OS): macos and windows run on PRs only when
  OS-specific code/scripts change or when explicitly requested via PR labels
  (`ci:macos`, `ci:windows`, `ci:full`). Linux `engine` still cross-compiles
  Darwin and Windows targets on every engine PR.
- Tier 3 (milestone): manual `workflow_dispatch` (`--all`) and annotated `v*`
  release tags (`release.yml`) run the full cross-OS matrix, race suite, and
  real service scenarios.
"""
from __future__ import annotations

import argparse
from collections.abc import Iterable
import os
from pathlib import Path
import subprocess
import sys

# Rule syntax:
# - "dir/"       matches any path starting with "dir/".
# - "dir/*tail"  matches any path starting with "dir/" and ending with "tail".
# - "!rule"      excludes paths matching "rule" from this area.
# - "exact/path" matches that exact path only.
AREAS: dict[str, tuple[str, ...]] = {
    "docs_skill": (
        "docs/",
        "README.md",
        "README.zh.md",
        "CONTRIBUTING.md",
        "CONTRIBUTING.zh.md",
        "skills/",
        "engine/internal/skill/bundle/",
        ".claude-plugin/",
        "engine/docs/schema/",
        "engine/internal/state/observation.go",
    ),
    "engine": (
        "engine/",
        "!engine/internal/skill/bundle/",
    ),
    "statebranch": (
        "engine/internal/statebranch/",
        "engine/internal/groups/state_resource.go",
        "engine/internal/groups/state_resource_test.go",
    ),
    "git": (
        "engine/internal/git/",
        "engine/internal/groups/",
        "engine/internal/scanner/",
        "engine/go.mod",
        "engine/go.sum",
    ),
    "examples": (
        "examples/",
        "engine/",
        "!engine/internal/skill/bundle/",
        "scripts/smoke.py",
    ),
    "readiness": (
        "engine/",
        "!engine/internal/skill/bundle/",
        "scripts/verify-reused-readiness.py",
    ),
    "eval": (
        "eval/",
        "examples/platform-bench/",
    ),
    "scripts": (
        "scripts/",
        "magefiles/",
        "examples/platform-bench/",
        "install.sh",
        "install.ps1",
        "uninstall.sh",
        "uninstall.ps1",
        "LICENSE",
        "third_party/",
        "VERSION",
    ),
    "packaging": (
        "scripts/package_linux.py",
        "scripts/package_linux_test.py",
        "scripts/package_release.py",
        "scripts/package_release_test.py",
        "scripts/publish_release.py",
        "scripts/publish_release_test.py",
        "scripts/release.py",
        "scripts/release_test.py",
        "VERSION",
        "LICENSE",
        "third_party/",
    ),
    "macos": (
        "engine/*_darwin.go",
        "engine/*_darwin_test.go",
        "install.sh",
        "uninstall.sh",
    ),
    "windows": (
        "engine/*_windows.go",
        "engine/*_windows_test.go",
        "install.ps1",
        "uninstall.ps1",
        "scripts/verify_service_lifecycle.py",
        ".github/workflows/windows.yml",
    ),
    "site": (
        "site/",
        ".github/actions/setup-site/",
    ),
    "ci": (
        ".github/workflows/",
        ".github/actions/",
        ".github/quality-gate-checks.json",
        "scripts/check_ci_gate.py",
        "scripts/check_ci_gate_test.py",
        "scripts/changed_areas.py",
        "scripts/changed_areas_test.py",
        "scripts/race-packages.txt",
        "scripts/release.py",
    ),
}

PLATFORM_AREAS: frozenset[str] = frozenset({"macos", "windows"})
TIER1_AREAS: tuple[str, ...] = tuple(name for name in AREAS if name not in PLATFORM_AREAS)


def matches(path: str, rule: str) -> bool:
    if "/*" in rule:
        prefix, suffix = rule.split("/*", 1)
        return path.startswith(prefix + "/") and path.endswith(suffix)
    return path.startswith(rule) if rule.endswith("/") else path == rule


def path_matches_area(path: str, rules: tuple[str, ...]) -> bool:
    excludes = [rule[1:] for rule in rules if rule.startswith("!")]
    if any(matches(path, rule) for rule in excludes):
        return False
    includes = [rule for rule in rules if not rule.startswith("!")]
    return any(matches(path, rule) for rule in includes)


def parse_labels(raw: str | None) -> tuple[str, ...]:
    if not raw:
        return ()
    return tuple(item.strip() for item in raw.split(",") if item.strip())


def areas_for(paths: Iterable[str], labels: Iterable[str] = ()) -> dict[str, bool]:
    path_list = list(paths)
    label_set = {label.strip() for label in labels if label.strip()}
    if "ci:full" in label_set:
        return dict.fromkeys(AREAS, True)

    result = {
        name: any(path_matches_area(path, rules) for path in path_list)
        for name, rules in AREAS.items()
    }
    if result["ci"]:
        # A pipeline change is proved by running every Tier 1 Linux check without
        # queueing on macOS/Windows hosted pools unless platform files or labels
        # explicitly request them.
        for name in TIER1_AREAS:
            result[name] = True
    if "ci:macos" in label_set:
        result["macos"] = True
    if "ci:windows" in label_set:
        result["windows"] = True
    return result


def changed_paths(base: str, head: str) -> list[str]:
    output = subprocess.run(
        ["git", "diff", "--name-only", "--no-renames", f"{base}...{head}"],
        text=True,
        stdout=subprocess.PIPE,
        check=True,
    ).stdout
    return [line for line in output.splitlines() if line]


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--base", help="diff from the merge base with this commit")
    parser.add_argument("--head", help="diff to this commit")
    parser.add_argument("--paths-file", type=Path, help="read changed paths from a file, one per line")
    parser.add_argument("--labels", default="", help="comma-separated PR label names")
    parser.add_argument("--all", action="store_true", help="mark every area as needed")
    parser.add_argument("--output", type=Path, help="append the outputs here; defaults to $GITHUB_OUTPUT")
    args = parser.parse_args(argv)

    labels = parse_labels(args.labels)
    if args.all:
        result = dict.fromkeys(AREAS, True)
    elif args.paths_file:
        result = areas_for(
            [line.strip() for line in args.paths_file.read_text().splitlines() if line.strip()],
            labels=labels,
        )
    elif args.base and args.head:
        result = areas_for(changed_paths(args.base, args.head), labels=labels)
    else:
        parser.error("choose --all, --paths-file, or --base with --head")

    needed = [name for name, required in result.items() if required]
    print("needed areas: " + (", ".join(needed) or "none"))
    text = "".join(f"{name}={'true' if required else 'false'}\n" for name, required in result.items())
    target = args.output or os.environ.get("GITHUB_OUTPUT")
    if target:
        with open(target, "a", encoding="utf-8") as handle:
            handle.write(text)
    else:
        sys.stdout.write(text)
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
