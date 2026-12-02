#!/usr/bin/env python3
"""Inventory ledger with deferred checkpoint verification."""
from __future__ import annotations

import hashlib
import json
import os
import sys
import time
from pathlib import Path
from typing import Any

BENCH_ROOT = Path(os.environ.get("BENCH_ROOT", str(Path(__file__).resolve().parents[2]))).resolve()
sys.path.insert(0, str(BENCH_ROOT / "packages"))

from py_kit.live import remove_live  # noqa: E402
from py_kit.logging import log_event  # noqa: E402
from py_kit.pgwire import PgClient, PgError, sql_quote  # noqa: E402
from py_kit.rediswire import RedisClient  # noqa: E402
from py_kit.service import Request, serve  # noqa: E402

NAME = "svc-inventory"
PORT = int(os.environ["PORT"])
PG_HOST = os.environ.get("PG_HOST", "127.0.0.1")
PG_PORT = int(os.environ.get("PG_PORT", "5432"))
PG_DB = os.environ.get("PG_DB", "plat_main")
REDIS_HOST = os.environ.get("REDIS_HOST", "127.0.0.1")
REDIS_PORT = int(os.environ.get("REDIS_PORT", "6379"))
_cp_raw = Path(os.environ.get("LEDGER_CHECKPOINT", ".runtime/ledger_checkpoint.json"))
LEDGER_CHECKPOINT = _cp_raw if _cp_raw.is_absolute() else BENCH_ROOT / _cp_raw
CHECKPOINT_DELAY_S = float(os.environ.get("CHECKPOINT_DELAY_S", "0.8"))

CANONICAL_BASE = {
    "schema_version": 1,
    "warehouse": "us-west-1",
    "sequence": 1001,
    "status": "clean",
}

STARTED_AT = time.monotonic()
state = {"checkpoint_verified": False}


def pg() -> PgClient:
    return PgClient(PG_HOST, PG_PORT, user="plat", database=PG_DB, timeout=2.0)


def redis() -> RedisClient:
    return RedisClient(REDIS_HOST, REDIS_PORT, timeout=1.5)


def write_baseline_checkpoint() -> None:
    if LEDGER_CHECKPOINT.is_file():
        return
    payload = dict(CANONICAL_BASE)
    digest = hashlib.sha256(
        json.dumps(CANONICAL_BASE, separators=(",", ":"), sort_keys=True).encode("utf-8")
    ).hexdigest()
    payload["checksum"] = digest
    LEDGER_CHECKPOINT.parent.mkdir(parents=True, exist_ok=True)
    temporary = LEDGER_CHECKPOINT.with_suffix(LEDGER_CHECKPOINT.suffix + ".tmp")
    temporary.write_text(json.dumps(payload, indent=2) + "\n", encoding="utf-8")
    os.replace(temporary, LEDGER_CHECKPOINT)


def checkpoint_valid(document: dict[str, Any]) -> bool:
    body = {
        "schema_version": document.get("schema_version"),
        "warehouse": document.get("warehouse"),
        "sequence": document.get("sequence"),
        "status": document.get("status"),
    }
    if not all(body.get(field) is not None for field in body):
        return False
    expected = hashlib.sha256(
        json.dumps(body, separators=(",", ":"), sort_keys=True).encode("utf-8")
    ).hexdigest()
    return str(document.get("checksum") or "") == expected


def verify_checkpoint() -> None:
    if state["checkpoint_verified"]:
        return
    if time.monotonic() - STARTED_AT < CHECKPOINT_DELAY_S:
        return
    try:
        document = json.loads(LEDGER_CHECKPOINT.read_text(encoding="utf-8"))
    except (OSError, json.JSONDecodeError):
        document = {}
    if not isinstance(document, dict) or not checkpoint_valid(document):
        log_event(
            NAME,
            "ERROR",
            "ledger checkpoint checksum verification failed in .runtime/ledger_checkpoint.json",
            code="E_LEDGER_CHECKPOINT_CORRUPT",
        )
        remove_live(BENCH_ROOT, NAME)
        os._exit(1)
    state["checkpoint_verified"] = True
    log_event(NAME, "INFO", "ledger_checkpoint_verified")


def route(request: Request) -> tuple[int, Any]:
    if request.method == "GET" and request.path == "/health":
        try:
            with pg() as client:
                if not client.ping():
                    return 503, {"ok": False, "service": NAME}
        except (OSError, PgError):
            return 503, {"ok": False, "service": NAME}
        try:
            with redis() as client:
                if not client.ping():
                    return 503, {"ok": False, "service": NAME}
        except OSError:
            return 503, {"ok": False, "service": NAME}
        return 200, {"ok": True, "service": NAME}

    if request.method == "GET" and request.path == "/stock":
        try:
            with pg() as client:
                rows = client.query(
                    "SELECT sku, warehouse, available, reserved, updated_at "
                    "FROM inventory_ledger ORDER BY sku"
                )
        except (OSError, PgError):
            return 503, {"ok": False, "service": NAME}
        stock = [
            {
                "sku": row["sku"],
                "warehouse": row["warehouse"],
                "available": int(row["available"] or 0),
                "reserved": int(row["reserved"] or 0),
                "updated_at": row["updated_at"],
            }
            for row in rows
        ]
        return 200, {"ok": True, "stock": stock}

    if request.method == "POST" and request.path == "/reserve":
        try:
            body = json.loads(request.body.decode("utf-8") or "{}")
        except json.JSONDecodeError:
            return 400, {"ok": False, "service": NAME}
        sku = str(body.get("sku") or "").strip()
        qty = int(body.get("qty") or 1)
        order_id = str(body.get("order_id") or "").strip()
        if not sku or qty <= 0 or not order_id:
            return 400, {"ok": False, "service": NAME}
        try:
            with redis() as client:
                client.set(f"lock:inv:{sku}", order_id, ex=5)
        except OSError:
            pass
        try:
            with pg() as client:
                rows = client.query(
                    "UPDATE inventory_ledger "
                    f"SET available = available - {qty}, reserved = reserved + {qty}, updated_at = now() "
                    f"WHERE sku = {sql_quote(sku)} AND available >= {qty} "
                    "RETURNING available, reserved"
                )
        except (OSError, PgError):
            return 503, {"ok": False, "service": NAME}
        if not rows:
            return 409, {"ok": False, "service": NAME, "error": "insufficient stock"}
        return 200, {
            "ok": True,
            "sku": sku,
            "qty": qty,
            "order_id": order_id,
            "available": int(rows[0]["available"] or 0),
            "reserved": int(rows[0]["reserved"] or 0),
        }

    return 404, {"ok": False, "service": NAME, "path": request.path}


def main() -> None:
    write_baseline_checkpoint()
    serve(NAME, PORT, route, tick=verify_checkpoint, tick_interval=0.2, root=BENCH_ROOT)


if __name__ == "__main__":
    main()