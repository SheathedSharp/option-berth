#!/usr/bin/env python3
"""Write ledger checkpoint with SHA-256 checksum."""
from __future__ import annotations

import hashlib
import json
import os
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]
CANONICAL = {
    "schema_version": 1,
    "warehouse": "us-west-1",
    "sequence": 1001,
    "status": "clean",
}


def main() -> int:
    target = Path(os.environ.get("LEDGER_CHECKPOINT", ROOT / ".runtime" / "ledger_checkpoint.json"))
    payload = dict(CANONICAL)
    digest = hashlib.sha256(
        json.dumps(CANONICAL, separators=(",", ":"), sort_keys=True).encode("utf-8")
    ).hexdigest()
    payload["checksum"] = digest
    target.parent.mkdir(parents=True, exist_ok=True)
    temporary = target.with_suffix(target.suffix + ".tmp")
    temporary.write_text(json.dumps(payload, indent=2) + "\n", encoding="utf-8")
    os.replace(temporary, target)
    print(json.dumps({"ledger_checkpoint": str(target), "checksum": digest}))
    return 0


if __name__ == "__main__":
    raise SystemExit(main())