#!/usr/bin/env python3
"""Fulfill orders by dispatching shipments when orders are created."""
from __future__ import annotations

import json
import os
import sys
import time
from pathlib import Path

BENCH_ROOT = Path(os.environ.get("BENCH_ROOT", str(Path(__file__).resolve().parents[1]))).resolve()
sys.path.insert(0, str(BENCH_ROOT / "packages"))

from py_kit.logging import log_event  # noqa: E402
from py_kit.natswire import NatsClient, NatsError  # noqa: E402
from py_kit.pgwire import PgClient, PgError, sql_quote  # noqa: E402
from py_kit.service import http_json, http_ok  # noqa: E402
from py_kit.worker import Heartbeat, StopFlag  # noqa: E402

NAME = "worker-fulfillment"
SUBJECT = "meridian.orders.created"
NATS_HOST = os.environ.get("NATS_HOST", "127.0.0.1")
NATS_PORT = int(os.environ.get("NATS_PORT", "4222"))
PG_HOST = os.environ.get("PG_HOST", "127.0.0.1")
PG_PORT = int(os.environ.get("PG_PORT", "5432"))
PG_DB = os.environ.get("PG_DB", "plat_main")
IDENTITY_URL = os.environ.get("IDENTITY_URL", "http://127.0.0.1:1").rstrip("/")
SHIPPING_URL = os.environ.get("SHIPPING_URL", "http://127.0.0.1:1").rstrip("/")
_hb = Path(os.environ.get("HEARTBEAT", ".runtime/worker-fulfillment.heartbeat"))
HEARTBEAT = _hb if _hb.is_absolute() else BENCH_ROOT / _hb


def pg() -> PgClient:
    return PgClient(PG_HOST, PG_PORT, user="plat", database=PG_DB, timeout=3.0)


def fulfill(order_id: str, priority: str) -> str:
    status, body = http_json(
        f"{SHIPPING_URL}/dispatch",
        method="POST",
        payload={"order_id": order_id, "priority": priority or "standard"},
        timeout=3.0,
    )
    if status not in (200, 201):
        raise RuntimeError(f"shipping answered {status}")
    shipment_id = str(body.get("shipment_id") or "")
    with pg() as client:
        client.execute(
            "INSERT INTO fulfillment_receipts (order_id, shipment_id, worker_pid) VALUES ("
            f"{sql_quote(order_id)}, {sql_quote(shipment_id)}, {os.getpid()}) "
            "ON CONFLICT (order_id) DO NOTHING"
        )
    return shipment_id


def connect_nats() -> NatsClient:
    client = NatsClient(NATS_HOST, NATS_PORT, timeout=2.0).connect()
    client.subscribe(SUBJECT, sid="fulfillment")
    return client


def main() -> None:
    stop = StopFlag().install()
    heartbeat = Heartbeat(HEARTBEAT, NAME, root=BENCH_ROOT)
    heartbeat.beat()
    nats: NatsClient | None = None
    processed = 0
    last_beat = time.monotonic()
    try:
        while not stop.requested:
            try:
                if nats is None:
                    nats = connect_nats()
                message = nats.next_message(timeout=0.5)
            except (OSError, NatsError, ConnectionError) as error:
                log_event(NAME, "WARN", "nats connection interrupted", error=str(error))
                if nats is not None:
                    try:
                        nats.close()
                    except OSError:
                        pass
                    nats = None
                time.sleep(0.25)
                continue
            if message is None:
                if time.monotonic() - last_beat >= 0.5:
                    heartbeat.beat()
                    last_beat = time.monotonic()
                alive, _ = http_ok(f"{IDENTITY_URL}/health", timeout=1.5)
                if not alive:
                    log_event(NAME, "ERROR", "identity dependency lost", code="E_IDENTITY_UNAVAILABLE")
                    raise SystemExit(1)
                continue
            subject, payload = message
            if subject != SUBJECT:
                continue
            try:
                record = json.loads(payload.decode("utf-8"))
                order_id = str(record["order_id"])
                priority = str(record.get("priority") or "standard")
            except (json.JSONDecodeError, KeyError, UnicodeDecodeError):
                continue
            try:
                fulfill(order_id, priority)
            except (RuntimeError, PgError, OSError) as error:
                log_event(NAME, "WARN", "fulfillment failed", order_id=order_id, error=str(error))
                continue
            processed += 1
            heartbeat.update(processed_count=processed, last_order_id=order_id)
            last_beat = time.monotonic()
    finally:
        if nats is not None:
            try:
                nats.close()
            except OSError:
                pass
        heartbeat.close()


if __name__ == "__main__":
    main()
