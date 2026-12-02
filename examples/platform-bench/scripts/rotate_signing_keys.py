#!/usr/bin/env python3
"""Rotate active signing key with verification grace."""
from __future__ import annotations

import json
import os
from datetime import datetime, timezone
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]


def resolve_path(env_name: str, default_rel: str) -> Path:
    raw = os.environ.get(env_name)
    if raw:
        path = Path(raw)
        return path if path.is_absolute() else ROOT / path
    return ROOT / default_rel


def utc_now() -> str:
    return datetime.now(timezone.utc).replace(microsecond=0).isoformat().replace("+00:00", "Z")


def main() -> int:
    config_file = resolve_path("SIGNING_KEYS_FILE", "config/signing_keys.json")
    stamp_file = resolve_path("AUTH_REPAIRED_STAMP", "config/auth_repaired.stamp")
    if not config_file.is_file():
        raise SystemExit("missing signing keys config file")
    document = json.loads(config_file.read_text(encoding="utf-8"))
    entries = list(document.get("keys") or [])
    next_index = len(entries) + 1
    new_kid = f"mer-key-2026-{next_index:02d}"
    entries.append(
        {
            "kid": new_kid,
            "material": f"fixture-hmac-material-meridian-v5-rotate-{next_index}",
        }
    )
    rotated_at = utc_now()
    document["keys"] = entries
    document["active_kid"] = new_kid
    document["rotated_at"] = rotated_at
    config_file.write_text(json.dumps(document, indent=2) + "\n", encoding="utf-8")
    stamp_file.parent.mkdir(parents=True, exist_ok=True)
    stamp = {"rotated_at": rotated_at, "active_kid": new_kid}
    stamp_file.write_text(json.dumps(stamp, indent=2) + "\n", encoding="utf-8")
    print(json.dumps({"rotated": True, "active_kid": new_kid, "rotated_at": rotated_at}))
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
