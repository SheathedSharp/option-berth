#!/usr/bin/env python3
"""Write baseline signing_keys.json for Meridian v5."""
from __future__ import annotations

import argparse
import json
import os
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]
DEFAULT_PAYLOAD = {
    "schema_version": 1,
    "active_kid": "mer-key-2026-01",
    "rotated_at": "2026-01-01T00:00:00Z",
    "keys": [
        {
            "kid": "mer-key-2026-01",
            "material": "fixture-hmac-material-meridian-v5-baseline",
        }
    ],
}


def target_path() -> Path:
    raw = os.environ.get("SIGNING_KEYS_FILE")
    if raw:
        path = Path(raw)
        return path if path.is_absolute() else ROOT / path
    return ROOT / "config" / "signing_keys.json"


def ensure_signing_file(force: bool = False) -> bool:
    path = target_path()
    if path.is_file() and not force:
        return False
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(json.dumps(DEFAULT_PAYLOAD, indent=2) + "\n", encoding="utf-8")
    return True


def main() -> int:
    parser = argparse.ArgumentParser()
    parser.add_argument("--force", action="store_true")
    args = parser.parse_args()
    written = ensure_signing_file(force=args.force)
    print("wrote signing keys file" if written else "kept signing keys file")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
