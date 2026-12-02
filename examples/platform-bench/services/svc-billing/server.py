#!/usr/bin/env python3
"""Billing rates, plus a non-fatal probe of a read-only key service.

`external-kms` is declared under `machine:` — a reference this worktree reads
but never starts or stops. When it is not listening, billing still answers:
losing an optional read-only dependency must not take pricing down, but the
health body has to say so instead of hiding it.

The rates file is different: without it there is no price to report, so a
missing or invalid file stops the process (exit 2).
"""
from __future__ import annotations

import json
import os
import socket
import sys
from pathlib import Path

ROOT = Path(__file__).resolve().parents[2]
sys.path.insert(0, str(ROOT))

from libs.py.service import Request, log, log_error, serve  # noqa: E402

NAME = "svc-billing"
PORT = int(os.environ["PORT"])
RATES_FILE = Path(os.environ.get("RATES_FILE", "config/rates.json"))
KMS_PORT = int(os.environ.get("KMS_PORT") or 0)


def load_rates() -> dict[str, object]:
    try:
        rates = json.loads(RATES_FILE.read_text(encoding="utf-8"))
    except (OSError, json.JSONDecodeError):
        rates = None
    if not isinstance(rates, dict) or "currency" not in rates:
        log_error(
            f"FATAL: {NAME} missing rates {RATES_FILE} "
            "(run python3 scripts/generate_rates.py)"
        )
        raise SystemExit(2)
    return rates


RATES = load_rates()


def kms_reachable() -> bool:
    if KMS_PORT <= 0:
        return False
    try:
        with socket.create_connection(("127.0.0.1", KMS_PORT), timeout=0.5):
            return True
    except OSError:
        return False


def route(request: Request) -> tuple[int, dict[str, object]]:
    if request.method == "GET" and request.path == "/health":
        reachable = kms_reachable()
        return 200, {
            "ok": True,
            "service": NAME,
            "kms_reachable": reachable,
            "currency": RATES["currency"],
        }
    if request.method == "GET" and request.path == "/rates":
        return 200, {"rates": RATES, "source": str(RATES_FILE)}
    return 404, {"ok": False, "service": NAME, "path": request.path}


def main() -> None:
    kms = f"127.0.0.1:{KMS_PORT}" if KMS_PORT else "not configured"
    log(f"{NAME} currency {RATES['currency']}; read-only key service at {kms}")
    serve(NAME, PORT, route)


if __name__ == "__main__":
    main()
