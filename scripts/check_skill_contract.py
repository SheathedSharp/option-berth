#!/usr/bin/env python3
"""Check that the agent skill covers the v5 Berth contract within tight byte budgets.

The skill lives at `skills/option-berth/` and teaches the v5 MCP primitives,
v5 CLI entrypoints, observation states, and optional manifest references without
bloating agent context windows or leaking retired v4 flags.
"""
from __future__ import annotations

import argparse
import json
import os
import re
import sys
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent
DEFAULT_CLI = ROOT / "docs" / "cli.md"
DEFAULT_MCP_SCHEMA = ROOT / "engine" / "docs" / "schema" / "mcp.schema.json"
DEFAULT_OBSERVATION = ROOT / "engine" / "internal" / "state" / "observation.go"
DEFAULT_SKILL = ROOT / "skills" / "option-berth"

MAX_SKILL_MD_BYTES = 1500
MAX_TOTAL_SKILL_BYTES = 4500

# Core v5 capabilities and CLI commands that must stay documented in the skill.
V5_ANCHORS = (
    ("cli command", "oberth sense"),
    ("cli command", "oberth up"),
    ("cli command", "oberth verify"),
    ("cli command", "oberth logs"),
    ("cli command", "oberth worktrees"),
    ("cli command", "oberth kernel"),
    ("cli command", "oberth doctor --only listener_observation"),
    ("v5 capability", "docker-compose.override.yml"),
    ("v5 capability", "first_error"),
    ("v5 capability", "port_conflicts"),
    ("v5 capability", "remapped_ports"),
    ("v5 capability", "remapped_subnets"),
)

# Retired v4 flags/subcommands that must never re-enter agent skill text.
FORBIDDEN_V4_TOKENS = (
    "--brief",
    "--once",
    "oberth feedback",
    "oberth runtime service",
)


def read_contract(path: Path) -> str:
    """Read the English CLI hub plus topic pages beside it."""
    pages = path.with_suffix("")
    texts = [path.read_text(encoding="utf-8")]
    if pages.is_dir():
        texts.extend(
            page.read_text(encoding="utf-8")
            for page in sorted(pages.glob("*.md"))
            if not page.name.endswith(".zh.md")
        )
    return "\n".join(texts)


def _section(text: str, heading: str) -> str:
    match = re.search(r"^#{1,6} " + re.escape(heading) + r"[ \t]*$", text, re.M)
    if match is None:
        raise ValueError(f"the CLI contract has no section {heading!r}")
    rest = text[match.end():]
    end = re.search(r"\n#{1,3} ", rest)
    return rest[: end.start()] if end else rest


def reference_tokens(cli_text: str) -> list[str]:
    """Read the manifest reference table from docs/cli."""
    tokens: list[str] = []
    for line in _section(cli_text, "Manifest references").splitlines():
        if not line.startswith("|") or "${" not in line:
            continue
        tokens.extend(re.findall(r"`(\$\{[^`]+\})`", line))
    if not tokens:
        raise ValueError("the CLI contract: the manifest reference table names no references")
    return tokens


def mcp_anchors(mcp_schema: dict) -> list[tuple[str, str]]:
    """Extract v5 MCP tool names and berth_apply action enums from mcp.schema.json."""
    out: list[tuple[str, str]] = []
    for tool in mcp_schema.get("tools") or []:
        name = str(tool.get("name") or "").strip()
        if name:
            out.append(("mcp tool", name))
        props = (tool.get("inputSchema") or {}).get("properties") or {}
        actions = (props.get("action") or {}).get("enum") or []
        for action in actions:
            out.append(("berth_apply action", str(action)))
    if not out:
        raise ValueError("mcp.schema.json declares no MCP tools")
    return out


def observation_states(go_text: str) -> list[str]:
    """The observation.state values published by observation.go."""
    return sorted(set(re.findall(r'Observation\w+\s*=\s*"([a-z_]+)"', go_text)))


def build_anchors(cli_text: str, mcp_schema: dict, observation_go: str) -> list[tuple[str, str]]:
    anchors: list[tuple[str, str]] = []
    anchors.extend(mcp_anchors(mcp_schema))
    anchors.extend(("observation state", state) for state in observation_states(observation_go))
    anchors.extend(("reference", token) for token in reference_tokens(cli_text))
    anchors.extend(V5_ANCHORS)
    return list(dict.fromkeys(anchors))


def read_skill(skill_dir: Path) -> tuple[str, list[Path]]:
    skill = skill_dir / "SKILL.md"
    references = sorted((skill_dir / "references").glob("*.md"))
    if not skill.is_file():
        raise ValueError(f"{skill_dir}: no SKILL.md (pass --skill-dir or set OPTION_BERTH_SKILL_DIR)")
    if not references:
        raise ValueError(f"{skill_dir}: no references/*.md files")
    files = [skill, *references]
    return "\n".join(path.read_text(encoding="utf-8") for path in files), files


def missing_anchors(anchors: list[tuple[str, str]], skill_text: str) -> list[tuple[str, str]]:
    return [(kind, anchor) for kind, anchor in anchors if anchor not in skill_text]


def forbidden_tokens_found(skill_text: str) -> list[str]:
    return [tok for tok in FORBIDDEN_V4_TOKENS if tok in skill_text]


def check_size_budget(skill_dir: Path, files: list[Path]) -> list[str]:
    errors: list[str] = []
    skill_bytes = (skill_dir / "SKILL.md").stat().st_size
    if skill_bytes > MAX_SKILL_MD_BYTES:
        errors.append(f"SKILL.md is {skill_bytes} bytes (max {MAX_SKILL_MD_BYTES})")
    total_bytes = sum(f.stat().st_size for f in files)
    if total_bytes > MAX_TOTAL_SKILL_BYTES:
        errors.append(f"total skill markdown is {total_bytes} bytes (max {MAX_TOTAL_SKILL_BYTES})")
    return errors


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--skill-dir", type=Path)
    parser.add_argument("--cli", type=Path, default=DEFAULT_CLI)
    parser.add_argument("--mcp-schema", type=Path, default=DEFAULT_MCP_SCHEMA)
    parser.add_argument("--observation", type=Path, default=DEFAULT_OBSERVATION)
    args = parser.parse_args(argv)

    skill_dir = args.skill_dir
    if skill_dir is None and os.environ.get("OPTION_BERTH_SKILL_DIR"):
        skill_dir = Path(os.environ["OPTION_BERTH_SKILL_DIR"])
    if skill_dir is None:
        skill_dir = DEFAULT_SKILL

    try:
        cli_text = read_contract(args.cli)
        mcp_schema = json.loads(args.mcp_schema.read_text(encoding="utf-8"))
        observation_go = args.observation.read_text(encoding="utf-8")
        anchors = build_anchors(cli_text, mcp_schema, observation_go)
        skill_text, files = read_skill(skill_dir)
    except (OSError, ValueError, json.JSONDecodeError) as error:
        print(f"skill contract check failed: {error}", file=sys.stderr)
        return 1

    missing = missing_anchors(anchors, skill_text)
    if missing:
        print(
            f"skill contract check failed: {len(missing)} of {len(anchors)} anchors "
            f"are not covered by {skill_dir}",
            file=sys.stderr,
        )
        for kind, anchor in missing:
            print(f"  {kind}: {anchor}", file=sys.stderr)
        return 1

    forbidden = forbidden_tokens_found(skill_text)
    if forbidden:
        print(
            f"skill contract check failed: retired v4 token(s) found in {skill_dir}: "
            + ", ".join(forbidden),
            file=sys.stderr,
        )
        return 1

    budget_errors = check_size_budget(skill_dir, files)
    if budget_errors:
        print("skill contract check failed: " + "; ".join(budget_errors), file=sys.stderr)
        return 1

    total_bytes = sum(f.stat().st_size for f in files)
    print(f"skill contract: {len(anchors)} v5 anchors covered by {len(files)} files ({total_bytes} bytes) in {skill_dir}")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
