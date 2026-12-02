#!/usr/bin/env python3
"""Write the feature-flags file svc-catalog refuses to start without."""
from __future__ import annotations

import json
import os
from pathlib import Path

DEFAULT_PATH = "config/catalog_flags.json"
FLAGS = {
    "featured_skus": ["sku-atlas", "sku-beacon", "sku-cobalt"],
    "cache_ttl_s": 60,
}


def main() -> int:
    target = Path(os.environ.get("CATALOG_FLAGS_FILE", DEFAULT_PATH))
    target.parent.mkdir(parents=True, exist_ok=True)
    target.write_text(json.dumps(FLAGS, indent=2) + "\n", encoding="utf-8")
    print(f"wrote {target} with {len(FLAGS['featured_skus'])} featured skus")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
