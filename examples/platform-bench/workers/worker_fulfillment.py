#!/usr/bin/env python3
"""Fulfillment worker: one NATS subscription, one Postgres transaction per order.

No port, so `status` has no socket to report; liveness is the heartbeat file
this process rewrites every half second. The dependency that must not vanish is
auth: fulfillment is only allowed to move stock for orders the auth service
still vouches for, so losing auth is a hard exit rather than a silent continue.
"""
from __future__ import annotations

import json
import os
import sys
import time
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT))

from libs.py.natswire import NatsClient, NatsError  # noqa: E402
from libs.py.pgwire import PgClient, PgError, sql_quote  # noqa: E402
from libs.py.service import http_ok, log, log_error, wait_for  # noqa: E402
from libs.py.worker import Heartbeat, StopFlag  # noqa: E402

NAME = "worker-fulfillment"
SUBJECT = "orders.created"
NATS_HOST = os.environ.get("NATS_HOST", "127.0.0.1")
NATS_PORT = int(os.environ.get("NATS_PORT", "4222"))
PG_HOST = os.environ.get("PG_HOST", "127.0.0.1")
PG_PORT = int(os.environ.get("PG_PORT", "5432"))
PG_DB = os.environ.get("PG_DB", "plat_main")
AUTH_URL = os.environ.get("AUTH_URL", "http://127.0.0.1:1")
HEARTBEAT = os.environ.get("HEARTBEAT", ".berth/worker-fulfillment.heartbeat")


def pg() -> PgClient:
    return PgClient(PG_HOST, PG_PORT, user="plat", database=PG_DB, timeout=3.0)


def fulfill(order_id: str, sku: str, qty: int) -> None:
    """Decrement stock and record the receipt in one transaction.

    ON CONFLICT DO NOTHING makes a redelivered message a no-op receipt; stock is
    clamped at zero so a replay cannot push the ledger below its CHECK.
    """
    with pg() as client:
        client.execute("BEGIN")
        try:
            client.execute(
                "UPDATE inventory_ledger "
                f"SET stock = GREATEST(stock - {int(qty)}, 0), updated_at = NOW() "
                f"WHERE sku = {sql_quote(sku)}"
            )
            client.execute(
                "INSERT INTO fulfillment_receipts (order_id, worker) VALUES "
                f"({sql_quote(order_id)}, {sql_quote(NAME)}) ON CONFLICT (order_id) DO NOTHING"
            )
            client.execute("COMMIT")
        except (PgError, OSError):
            client.execute("ROLLBACK")
            raise


def main() -> None:
    stop = StopFlag().install()
    heartbeat = Heartbeat(HEARTBEAT, NAME)
    nats = NatsClient(NATS_HOST, NATS_PORT, timeout=2.0)

    def nats_up() -> bool:
        try:
            nats.connect()
            return True
        except (OSError, NatsError):
            return False

    def postgres_up() -> bool:
        try:
            with pg() as client:
                return client.ping()
        except (OSError, PgError):
            return False

    if not wait_for(nats_up, timeout=15.0):
        log_error(f"FATAL: {NAME} cannot reach NATS at {NATS_HOST}:{NATS_PORT}")
        raise SystemExit(2)
    if not wait_for(postgres_up, timeout=15.0):
        log_error(f"FATAL: {NAME} cannot reach Postgres at {PG_HOST}:{PG_PORT}")
        raise SystemExit(2)
    if not wait_for(lambda: http_ok(f"{AUTH_URL}/health")[0], timeout=15.0):
        log_error(f"FATAL: {NAME} cannot reach svc-auth at {AUTH_URL}")
        raise SystemExit(2)

    nats.subscribe(SUBJECT, sid="fulfillment")
    heartbeat.beat()
    log(f"{NAME} subscribed to {SUBJECT}; heartbeat {HEARTBEAT}")

    processed = 0
    last_beat = time.monotonic()
    last_auth_check = time.monotonic()
    try:
        while not stop.requested:
            message = nats.next_message(timeout=0.5)
            now = time.monotonic()

            if now - last_auth_check >= 1.0:
                last_auth_check = now
                alive, detail = http_ok(f"{AUTH_URL}/health")
                if not alive:
                    alive, detail = http_ok(f"{AUTH_URL}/health")
                if not alive:
                    log_error(f"ERROR: {NAME} lost dependency svc-auth at {AUTH_URL} ({detail})")
                    sys.stderr.flush()
                    raise SystemExit(1)

            if message is None:
                if now - last_beat >= 0.5:
                    last_beat = now
                    heartbeat.beat()
                continue

            subject, payload = message
            if subject != SUBJECT:
                continue
            try:
                order = json.loads(payload)
                order_id = str(order["order_id"])
                sku = str(order["sku"])
                qty = int(order.get("qty", 1))
            except (json.JSONDecodeError, KeyError, TypeError, ValueError) as error:
                log_error(f"{NAME} skipped an unreadable order message: {error}")
                continue
            try:
                fulfill(order_id, sku, qty)
            except (PgError, OSError) as error:
                log_error(f"{NAME} could not fulfill {order_id}: {error}")
                continue
            processed += 1
            last_beat = now
            heartbeat.update(processed_count=processed, last_order_id=order_id)
            log(f"{NAME} fulfilled {order_id} ({qty}x {sku})")
    finally:
        nats.close()
    log(f"{NAME} stopped after {processed} orders")


if __name__ == "__main__":
    main()
