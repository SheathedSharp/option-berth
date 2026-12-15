#!/usr/bin/env python3
"""Publish pending outbox rows to NATS."""
from __future__ import annotations

import os
import sys
import time
from pathlib import Path

BENCH_ROOT = Path(os.environ.get("BENCH_ROOT", str(Path(__file__).resolve().parents[1]))).resolve()
_PACKAGES = str(BENCH_ROOT / "packages")
if _PACKAGES not in sys.path:
    sys.path.insert(0, _PACKAGES)

from py_kit.logging import log_event, start_operational_chatter  # noqa: E402
from py_kit.natswire import NatsClient, NatsError  # noqa: E402
from py_kit.pgwire import PgClient, PgError  # noqa: E402
from py_kit.worker import Heartbeat, StopFlag  # noqa: E402

from outbox_processor import OutboxProcessor  # noqa: E402

NAME = "worker-outbox"
PG_HOST = os.environ.get("PG_HOST", "127.0.0.1")
PG_PORT = int(os.environ.get("PG_PORT", "5432"))
PG_DB = os.environ.get("PG_DB", "plat_main")
NATS_HOST = os.environ.get("NATS_HOST", "127.0.0.1")
NATS_PORT = int(os.environ.get("NATS_PORT", "4222"))
OUTBOX_BATCH_SIZE = int(os.environ.get("OUTBOX_BATCH_SIZE", "20"))
OUTBOX_MAX_ATTEMPTS = int(os.environ.get("OUTBOX_MAX_ATTEMPTS", "5"))
_hb = Path(os.environ.get("HEARTBEAT", ".runtime/worker-outbox.heartbeat"))
HEARTBEAT = _hb if _hb.is_absolute() else BENCH_ROOT / _hb


def pg() -> PgClient:
    return PgClient(PG_HOST, PG_PORT, user="plat", database=PG_DB, timeout=3.0)


def main() -> None:
    stop = StopFlag().install()
    heartbeat = Heartbeat(HEARTBEAT, NAME, root=BENCH_ROOT)
    heartbeat.beat()
    processor = OutboxProcessor(
        pg, batch_size=OUTBOX_BATCH_SIZE, max_attempts=OUTBOX_MAX_ATTEMPTS,
    )
    chatter = start_operational_chatter(NAME)
    nats: NatsClient | None = None
    last_beat = time.monotonic()
    processed = 0
    try:
        while not stop.requested:
            try:
                if nats is None:
                    nats = NatsClient(NATS_HOST, NATS_PORT, timeout=2.0).connect()
                result = processor.publish_batch(nats)
                if result["published"]:
                    processed += result["published"]
                    heartbeat.update(
                        processed_count=processed,
                        published_count=processed,
                        failed_count=processor.stats["failed"],
                        dead_lettered_count=processor.stats["dead_lettered"],
                    )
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
                heartbeat.update(
                    processed_count=processed,
                    failed_count=processor.stats["failed"],
                    dead_lettered_count=processor.stats["dead_lettered"],
                )
                last_beat = now
            time.sleep(0.25)
    finally:
        chatter.stop()
        if nats is not None:
            try:
                nats.close()
            except OSError:
                pass
        heartbeat.close()


if __name__ == "__main__":
    main()
