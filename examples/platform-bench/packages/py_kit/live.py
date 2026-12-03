"""Atomic live-registry files under ``<root>/.runtime/live/``."""
from __future__ import annotations

import json
import os
from datetime import datetime, timezone
from pathlib import Path
from typing import Any


def _utc_iso() -> str:
    return datetime.now(timezone.utc).isoformat(timespec="milliseconds").replace("+00:00", "Z")


def write_live(
    root: Path,
    service: str,
    port: int | None = None,
    metadata: dict[str, Any] | None = None,
) -> Path:
    live_dir = Path(root) / ".runtime" / "live"
    live_dir.mkdir(parents=True, exist_ok=True)
    path = live_dir / f"{service}.json"
    document = {
        "service": service,
        "pid": os.getpid(),
        "port": port,
        "cwd": os.getcwd(),
        "started_at": _utc_iso(),
        "metadata": metadata or {},
    }
    temporary = path.with_suffix(path.suffix + ".tmp")
    temporary.write_text(json.dumps(document, indent=2) + "\n", encoding="utf-8")
    os.replace(temporary, path)
    return path


def remove_live(root: Path, service: str) -> None:
    path = Path(root) / ".runtime" / "live" / f"{service}.json"
    if not path.is_file():
        return
    try:
        document = json.loads(path.read_text(encoding="utf-8"))
    except (OSError, json.JSONDecodeError):
        return
    if document.get("pid") != os.getpid():
        return
    try:
        path.unlink()
    except OSError:
        pass