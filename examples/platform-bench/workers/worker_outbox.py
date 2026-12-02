#!/usr/bin/env python3
"""Publish pending outbox rows to NATS."""
from __future__ import annotations

import os
import sys
import time
from pathlib import Path

BENCH_ROOT = Path(os.environ.get("BENCH_ROOT", str(Path(__file__).resolve().parents[1]))).resolve()
sys.path.insert(0, str(BENCH_ROOT / "packages"))

from py_kit.logging import log_event  # noqa: E402
from py_kit.natswire import NatsClient, NatsError  # noqa: E402
from py_kit.pgwire import PgClient, PgError  # noqa: E402
from py_kit.worker import Heartbeat, StopFlag  # noqa: E402

NAME = "worker-outbox"
PG_HOST = os.environ.get("PG_HOST", "127.0.0.1")
PG_PORT = int(os.environ.get("PG_PORT", "5432"))
PG_DB = os.environ.get("PG_DB", "plat_main")
NATS_HOST = os.environ.get("NATS_HOST", "127.0.0.1")
NATS_PORT = int(os.environ.get("NATS_PORT", "4222"))
_hb = Path(os.environ.get("HEARTBEAT", ".runtime/worker-outbox.heartbeat"))
HEARTBEAT = _hb if _hb.is_absolute() else BENCH_ROOT / _hb


def pg() -> PgClient:
    return PgClient(PG_HOST, PG_PORT, user="plat", database=PG_DB, timeout=3.0)


def publish_batch(nats: NatsClient) -> int:
    with pg() as client:
        rows = client.query(
            "SELECT id, subject, payload FROM outbox_events "
            "WHERE published_at IS NULL ORDER BY id ASC LIMIT 20"
        )
    published = 0
    for row in rows:
        event_id = row["id"]
        subject = row["subject"] or ""
        payload = (row["payload"] or "").encode("utf-8")
        nats.publish(subject, payload)
        with pg() as client:
            client.execute(
                f"UPDATE outbox_events SET published_at = now() WHERE id = {int(event_id)}"
            )
        published += 1
    return published


def main() -> None:
    stop = StopFlag().install()
    heartbeat = Heartbeat(HEARTBEAT, NAME, root=BENCH_ROOT)
    heartbeat.beat()
    nats: NatsClient | None = None
    last_beat = time.monotonic()
    processed = 0
    try:
        while not stop.requested:
            try:
                if nats is None:
                    nats = NatsClient(NATS_HOST, NATS_PORT, timeout=2.0).connect()
                count = publish_batch(nats)
                if count:
                    processed += count
                    heartbeat.update(processed_count=processed)
                    last_beat = time.monotonic()
            except (OSError, NatsError, PgError, ConnectionError) as error:
                log_event(NAME, "WARN", "outbox publish stalled", error=str(error))
                if nats is not None:
                    try:
                        nats.close()
                    except OSError:
                        pass
                    nats = None
            now = time.monotonic()
            if now - last_beat >= 0.5:
                heartbeat.update(processed_count=processed)
                last_beat = now
            time.sleep(0.25)
    finally:
        if nats is not None:
            try:
                nats.close()
            except OSError:
                pass
        heartbeat.close()


if __name__ == "__main__":
    main()
