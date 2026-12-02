#!/usr/bin/env python3
"""Write tax_tables.json baseline."""
from __future__ import annotations

import json
import os
from pathlib import Path

DEFAULT = {
    "schema_version": 1,
    "default_region": "US-CA",
    "regions": {"US-CA": 825, "US-NY": 888, "US-OR": 0, "EU-DE": 1900},
}


def main() -> int:
    target = Path(os.environ.get("TAX_TABLES_FILE", "config/tax_tables.json"))
    target.parent.mkdir(parents=True, exist_ok=True)
    target.write_text(json.dumps(DEFAULT, indent=2) + "\n", encoding="utf-8")
    print(f"wrote {target}")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())