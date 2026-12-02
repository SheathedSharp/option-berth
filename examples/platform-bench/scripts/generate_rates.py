#!/usr/bin/env python3
"""Write rates.json baseline."""
from __future__ import annotations

import json
import os
from pathlib import Path

DEFAULT = {
    "schema_version": 1,
    "base_currency": "USD",
    "fx": {"USD": 1.0, "EUR": 0.92, "GBP": 0.79},
    "card_fee_bps": 290,
}


def main() -> int:
    target = Path(os.environ.get("RATES_FILE", "config/rates.json"))
    target.parent.mkdir(parents=True, exist_ok=True)
    target.write_text(json.dumps(DEFAULT, indent=2) + "\n", encoding="utf-8")
    print(f"wrote {target}")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())