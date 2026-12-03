#!/usr/bin/env python3
"""Write feature_flags.json baseline."""
from __future__ import annotations

import json
import os
from pathlib import Path

DEFAULT = {
    "schema_version": 2,
    "enable_promo_codes": True,
    "enable_express_shipping": True,
    "catalog_cache_ttl_s": 30,
}


def main() -> int:
    target = Path(os.environ.get("FEATURE_FLAGS_FILE", "config/feature_flags.json"))
    target.parent.mkdir(parents=True, exist_ok=True)
    target.write_text(json.dumps(DEFAULT, indent=2) + "\n", encoding="utf-8")
    print(f"wrote {target}")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())