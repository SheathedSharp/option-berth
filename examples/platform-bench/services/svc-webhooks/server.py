#!/usr/bin/env python3
"""Webhook ingestion from NATS events into Postgres."""
from __future__ import annotations

import hashlib
import hmac
import json
import os
import sys
from pathlib import Path
from typing import Any

BENCH_ROOT = Path(os.environ.get("BENCH_ROOT", str(Path(__file__).resolve().parents[2]))).resolve()
sys.path.insert(0, str(BENCH_ROOT / "packages"))

from py_kit.logging import log_event  # noqa: E402
from py_kit.natswire import NatsClient, NatsError  # noqa: E402
from py_kit.pgwire import PgClient, PgError, sql_quote  # noqa: E402
from py_kit.service import Request, http_ok, serve  # noqa: E402

NAME = "svc-webhooks"
PORT = int(os.environ["PORT"])
PG_HOST = os.environ.get("PG_HOST", "127.0.0.1")
PG_PORT = int(os.environ.get("PG_PORT", "5432"))
PG_DB = os.environ.get("PG_DB", "plat_main")
NATS_HOST = os.environ.get("NATS_HOST", "127.0.0.1")
NATS_PORT = int(os.environ.get("NATS_PORT", "4222"))
IDENTITY_URL = os.environ.get("IDENTITY_URL", "http://127.0.0.1:1").rstrip("/")

SUBJECTS = ("meridian.orders.created", "meridian.shipments.dispatched")
nats_state: dict[str, Any] = {"client": None, "connected": False}


def pg() -> PgClient:
    return PgClient(PG_HOST, PG_PORT, user="plat", database=PG_DB, timeout=2.0)


def signature_for(subject: str, payload: bytes) -> str:
    material = f"{subject}\n".encode("utf-8") + payload
    return hmac.new(b"meridian-webhook-v5", material, hashlib.sha256).hexdigest()


def order_id_from_payload(payload: bytes) -> str:
    try:
        record = json.loads(payload.decode("utf-8"))
        return str(record.get("order_id") or "")
    except (json.JSONDecodeError, UnicodeDecodeError):
        return ""


def persist_delivery(subject: str, payload: bytes) -> None:
    order_id = order_id_from_payload(payload)
    sig = signature_for(subject, payload)
    with pg() as client:
        client.execute(
            "INSERT INTO webhook_deliveries (event_subject, order_id, signature, status) VALUES ("
            f"{sql_quote(subject)}, {sql_quote(order_id)}, {sql_quote(sig)}, 'delivered')"
        )


def ensure_nats() -> NatsClient | None:
    client = nats_state.get("client")
    if isinstance(client, NatsClient) and nats_state.get("connected"):
        return client
    try:
        fresh = NatsClient(NATS_HOST, NATS_PORT, timeout=0.5).connect()
        for index, subject in enumerate(SUBJECTS, start=1):
            fresh.subscribe(subject, sid=str(index))
        nats_state["client"] = fresh
        nats_state["connected"] = True
        return fresh
    except (OSError, NatsError):
        nats_state["connected"] = False
        return None


def poll_nats() -> None:
    client = ensure_nats()
    if client is None:
        return
    for _ in range(8):
        try:
            message = client.next_message(timeout=0.05)
        except (OSError, NatsError, ConnectionError):
            nats_state["connected"] = False
            if nats_state.get("client"):
                try:
                    nats_state["client"].close()  # type: ignore[union-attr]
                except OSError:
                    pass
            nats_state["client"] = None
            return
        if message is None:
            break
        subject, payload = message
        try:
            persist_delivery(subject, payload)
        except (PgError, OSError) as error:
            log_event(NAME, "WARN", "delivery persist failed", error=str(error))


def route(request: Request) -> tuple[int, Any]:
    if request.method == "GET" and request.path == "/health":
        try:
            with pg() as client:
                if not client.ping():
                    return 503, {"ok": False, "service": NAME}
        except (OSError, PgError):
            return 503, {"ok": False, "service": NAME}
        try:
            with NatsClient(NATS_HOST, NATS_PORT, timeout=1.5) as probe:
                if not probe.ping():
                    return 503, {"ok": False, "service": NAME}
        except (OSError, NatsError):
            return 503, {"ok": False, "service": NAME}
        identity_ok, _ = http_ok(f"{IDENTITY_URL}/health")
        if not identity_ok:
            return 503, {"ok": False, "service": NAME}
        return 200, {"ok": True, "service": NAME}

    if request.method == "GET" and request.path == "/deliveries":
        try:
            with pg() as client:
                rows = client.query(
                    "SELECT id, event_subject, order_id, signature, status, delivered_at "
                    "FROM webhook_deliveries ORDER BY delivered_at DESC LIMIT 50"
                )
        except (OSError, PgError):
            return 503, {"ok": False, "service": NAME}
        deliveries = [
            {
                "id": int(row["id"] or 0),
                "event_subject": row["event_subject"],
                "order_id": row["order_id"],
                "signature": row["signature"],
                "status": row["status"],
                "delivered_at": row["delivered_at"],
            }
            for row in rows
        ]
        return 200, {"ok": True, "deliveries": deliveries}

    return 404, {"ok": False, "service": NAME, "path": request.path}


def main() -> None:
    serve(NAME, PORT, route, tick=poll_nats, tick_interval=0.25, root=BENCH_ROOT)


if __name__ == "__main__":
    main()