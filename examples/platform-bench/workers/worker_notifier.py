#!/usr/bin/env python3
"""Notifier worker: append every created order to an NDJSON log.

The second consumer of the same subject. It shares nothing with fulfillment —
its own subscription, its own file, its own heartbeat — so stopping one worker
leaves the other's history readable.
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
from libs.py.service import log, log_error, wait_for  # noqa: E402
from libs.py.worker import Heartbeat, StopFlag, utc_now  # noqa: E402

NAME = "worker-notifier"
SUBJECT = "orders.created"
NATS_HOST = os.environ.get("NATS_HOST", "127.0.0.1")
NATS_PORT = int(os.environ.get("NATS_PORT", "4222"))
NOTIFY_LOG = Path(os.environ.get("NOTIFY_LOG", ".berth/notifications.ndjson"))
HEARTBEAT = os.environ.get("HEARTBEAT", ".berth/worker-notifier.heartbeat")


def append(order: dict[str, object]) -> None:
    NOTIFY_LOG.parent.mkdir(parents=True, exist_ok=True)
    record = {"notified_at": utc_now(), **order}
    with NOTIFY_LOG.open("a", encoding="utf-8") as handle:
        handle.write(json.dumps(record, separators=(",", ":")) + "\n")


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

    if not wait_for(nats_up, timeout=15.0):
        log_error(f"FATAL: {NAME} cannot reach NATS at {NATS_HOST}:{NATS_PORT}")
        raise SystemExit(2)

    nats.subscribe(SUBJECT, sid="notifier")
    heartbeat.beat()
    log(f"{NAME} subscribed to {SUBJECT}; appending to {NOTIFY_LOG}")

    notified = 0
    last_beat = time.monotonic()
    try:
        while not stop.requested:
            message = nats.next_message(timeout=0.5)
            now = time.monotonic()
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
            except json.JSONDecodeError as error:
                log_error(f"{NAME} skipped an unreadable order message: {error}")
                continue
            append(order)
            notified += 1
            last_beat = now
            heartbeat.update(notified_count=notified, last_order_id=order.get("order_id"))
            log(f"{NAME} notified {order.get('order_id')}")
    finally:
        nats.close()
    log(f"{NAME} stopped after {notified} notifications")


if __name__ == "__main__":
    main()
