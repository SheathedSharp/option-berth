#!/usr/bin/env python3
"""Write the rates file svc-billing refuses to start without."""
from __future__ import annotations

import json
import os
from pathlib import Path

DEFAULT_PATH = "config/rates.json"
RATES = {"currency": "USD", "tax_rate": 0.08}


def main() -> int:
    target = Path(os.environ.get("RATES_FILE", DEFAULT_PATH))
    target.parent.mkdir(parents=True, exist_ok=True)
    target.write_text(json.dumps(RATES, indent=2) + "\n", encoding="utf-8")
    print(f"wrote {target}: {RATES['currency']} tax {RATES['tax_rate']}")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
