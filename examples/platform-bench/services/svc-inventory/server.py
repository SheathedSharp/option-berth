#!/usr/bin/env python3
"""Inventory reads, with a real crash loop behind a corrupt ledger cursor.

The process binds first and validates its cursor 0.6 s later. That ordering is
the point: a socket that accepts is not a service that works, and a supervisor
that only watches the port would call this healthy. The cursor is a small JSON
document; a corrupt one stops the process (exit 1) naming the repair command,
so a restart loops until the state is repaired.
"""
from __future__ import annotations

import json
import os
import sys
import time
from pathlib import Path

ROOT = Path(__file__).resolve().parents[2]
sys.path.insert(0, str(ROOT))

from libs.py.pgwire import PgClient, PgError  # noqa: E402
from libs.py.service import Request, log, log_error, serve  # noqa: E402

NAME = "svc-inventory"
PORT = int(os.environ["PORT"])
PG_HOST = os.environ.get("PG_HOST", "127.0.0.1")
PG_PORT = int(os.environ.get("PG_PORT", "5432"))
PG_DB = os.environ.get("PG_DB", "plat_main")
CURSOR_FILE = Path(os.environ.get("CURSOR_FILE", ".runtime/inventory_cursor.json"))
CHECK_AFTER_S = 0.6

STARTED_AT = time.monotonic()
state = {"validated": False}


def pg() -> PgClient:
    return PgClient(PG_HOST, PG_PORT, user="plat", database=PG_DB, timeout=2.0)


def cursor_is_valid() -> bool:
    if not CURSOR_FILE.exists():
        return True
    try:
        document = json.loads(CURSOR_FILE.read_text(encoding="utf-8"))
    except (OSError, json.JSONDecodeError):
        return False
    if not isinstance(document, dict):
        return False
    return document.get("version") == 1 and not document.get("corrupt")


def validate_later() -> None:
    """The one crash trigger: after the port has been open for a moment."""
    if state["validated"] or time.monotonic() - STARTED_AT < CHECK_AFTER_S:
        return
    state["validated"] = True
    if cursor_is_valid():
        log(f"{NAME} ledger cursor {CURSOR_FILE} is valid")
        return
    log_error(
        f"FATAL: {NAME} corrupt ledger cursor at {CURSOR_FILE}; "
        "run python3 scripts/repair_inventory.py and restart svc-inventory"
    )
    sys.stderr.flush()
    raise SystemExit(1)


def route(request: Request) -> tuple[int, dict[str, object]]:
    if request.path == "/health" and request.method == "GET":
        if not state["validated"]:
            return 503, {"ok": False, "service": NAME, "error": "validating ledger cursor"}
        try:
            with pg() as client:
                rows = client.query("SELECT count(*) AS skus FROM inventory_ledger")
        except (OSError, PgError) as error:
            return 503, {"ok": False, "service": NAME, "error": f"postgres: {error}"}
        return 200, {"ok": True, "service": NAME, "skus": int(rows[0]["skus"] or 0)}

    if request.path == "/stock" and request.method == "GET":
        try:
            with pg() as client:
                rows = client.query(
                    "SELECT sku, stock FROM inventory_ledger ORDER BY sku"
                )
        except (OSError, PgError) as error:
            return 503, {"ok": False, "service": NAME, "error": f"postgres: {error}"}
        return 200, {
            "stock": [{"sku": row["sku"], "stock": int(row["stock"] or 0)} for row in rows]
        }

    return 404, {"ok": False, "service": NAME, "path": request.path}


def main() -> None:
    # Deliberately no dependency check before binding: the port opens, the
    # cursor is judged a moment later, and /health reports Postgres honestly.
    # A supervisor that treats "the port accepts" as "the service works" gets
    # a wrong answer here on purpose.
    serve(NAME, PORT, route, tick=validate_later, tick_interval=0.2)


if __name__ == "__main__":
    main()
