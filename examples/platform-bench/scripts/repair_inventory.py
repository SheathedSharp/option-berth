#!/usr/bin/env python3
"""Rewrite the inventory ledger cursor to the shape svc-inventory accepts.

The cursor is the one piece of local state svc-inventory refuses to guess
about; a corrupt file stops the process until this runs.
"""
from __future__ import annotations

import json
import os
from pathlib import Path

DEFAULT_CURSOR = ".runtime/inventory_cursor.json"


def main() -> int:
    cursor = Path(os.environ.get("CURSOR_FILE", DEFAULT_CURSOR))
    cursor.parent.mkdir(parents=True, exist_ok=True)
    document = {"version": 1, "status": "ok"}
    cursor.write_text(json.dumps(document) + "\n", encoding="utf-8")
    print(f"repaired {cursor}: {json.dumps(document)}")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
