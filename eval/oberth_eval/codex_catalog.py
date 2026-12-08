"""Patch or extend the Codex CLI model catalog for agent-eval gateway alignment."""

from __future__ import annotations

import argparse
import copy
import json
import os
import sys
import tempfile
from pathlib import Path
from typing import Any

Mode = str  # "patched" | "synthesized"

_TEMPLATE_PREFERENCE = ("gpt-5.5", "gpt-6-luna")


def _validate_catalog(catalog: dict[str, Any]) -> list[dict[str, Any]]:
    if not isinstance(catalog, dict):
        raise ValueError("catalog must be a dict")
    models = catalog.get("models")
    if not isinstance(models, list) or not models:
        raise ValueError("catalog must contain a non-empty models list")
    if not all(isinstance(entry, dict) for entry in models):
        raise ValueError("catalog models must be a list of dicts")
    return models


def _validate_model(model: str) -> str:
    name = model.strip()
    if not name:
        raise ValueError("model must be a non-empty string")
    return name


def _find_template(models: list[dict[str, Any]]) -> dict[str, Any]:
    by_slug = {entry.get("slug"): entry for entry in models if isinstance(entry.get("slug"), str)}
    for preferred in _TEMPLATE_PREFERENCE:
        if preferred in by_slug:
            return by_slug[preferred]
    return models[0]


def prepare_codex_catalog(catalog: dict[str, Any], model: str) -> tuple[dict[str, Any], Mode]:
    """Return an updated catalog and whether the model was patched or synthesized."""
    name = _validate_model(model)
    models = _validate_catalog(catalog)
    for entry in models:
        if entry.get("slug") == name:
            entry["tool_mode"] = "direct"
            entry["use_responses_lite"] = False
            return catalog, "patched"

    entry = copy.deepcopy(_find_template(models))
    entry["slug"] = name
    entry["display_name"] = name
    entry["tool_mode"] = "direct"
    entry["use_responses_lite"] = False
    entry["apply_patch_tool_type"] = "function"
    entry["supported_in_api"] = True
    entry["supports_search_tool"] = False
    entry["support_verbosity"] = False
    entry["experimental_supported_tools"] = []
    entry.pop("default_service_tier", None)
    entry.pop("upgrade", None)
    entry.pop("availability_nux", None)
    models.append(entry)
    return catalog, "synthesized"


def write_catalog_atomically(path: Path, catalog: dict[str, Any]) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    tmp_path: Path | None = None
    try:
        with tempfile.NamedTemporaryFile(
            mode="w",
            encoding="utf-8",
            dir=path.parent,
            prefix=f".{path.name}.",
            suffix=".tmp",
            delete=False,
        ) as handle:
            tmp_path = Path(handle.name)
            json.dump(catalog, handle)
            handle.write("\n")
        os.replace(tmp_path, path)
    finally:
        if tmp_path is not None:
            tmp_path.unlink(missing_ok=True)


def build_parser() -> argparse.ArgumentParser:
    parser = argparse.ArgumentParser(
        description="Patch Codex model catalog for direct Responses function tools.",
    )
    parser.add_argument("--catalog", required=True, help="path to codex debug models JSON")
    parser.add_argument("--model", required=True, help="model slug to patch or synthesize")
    return parser


def main(argv: list[str] | None = None) -> int:
    args = build_parser().parse_args(argv)
    catalog_path = Path(args.catalog)
    try:
        name = _validate_model(args.model)
        with catalog_path.open(encoding="utf-8") as handle:
            catalog = json.load(handle)
        updated, mode = prepare_codex_catalog(catalog, name)
    except (OSError, json.JSONDecodeError, ValueError) as exc:
        print(str(exc), file=sys.stderr)
        return 2
    write_catalog_atomically(catalog_path, updated)
    print(f"prepared {catalog_path} ({mode}) with direct tools for {name}")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
