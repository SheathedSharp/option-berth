#!/usr/bin/env python3
"""Webhook ingestion from NATS events into Postgres."""
from __future__ import annotations

import os
import sys
from pathlib import Path

if __package__ in (None, ""):
    _services_dir = str(Path(__file__).resolve().parents[1])
    if _services_dir not in sys.path:
        sys.path.insert(0, _services_dir)
    __package__ = "svc-webhooks"

BENCH_ROOT = Path(
    os.environ.get("BENCH_ROOT", str(Path(__file__).resolve().parents[2]))
).resolve()
_PACKAGES = str(BENCH_ROOT / "packages")
if _PACKAGES not in sys.path:
    sys.path.insert(0, _PACKAGES)

from py_kit.logging import start_operational_chatter  # noqa: E402
from py_kit.natswire import NatsClient  # noqa: E402
from py_kit.pgwire import PgClient  # noqa: E402
from py_kit.service import serve  # noqa: E402

from .handlers import NAME, SUBJECTS, WebhookService  # noqa: E402
from .repository import PgWebhookRepository  # noqa: E402

PORT = int(os.environ["PORT"])
PG_HOST = os.environ.get("PG_HOST", "127.0.0.1")
PG_PORT = int(os.environ.get("PG_PORT", "5432"))
PG_DB = os.environ.get("PG_DB", "plat_main")
NATS_HOST = os.environ.get("NATS_HOST", "127.0.0.1")
NATS_PORT = int(os.environ.get("NATS_PORT", "4222"))
IDENTITY_URL = os.environ.get("IDENTITY_URL", "http://127.0.0.1:1").rstrip("/")


def pg() -> PgClient:
    return PgClient(PG_HOST, PG_PORT, user="plat", database=PG_DB, timeout=2.0)


def nats_client() -> NatsClient:
    return NatsClient(NATS_HOST, NATS_PORT, timeout=0.5).connect()


def nats_probe() -> bool:
    with NatsClient(NATS_HOST, NATS_PORT, timeout=1.5) as probe:
        return bool(probe.ping())


def main() -> None:
    repository = PgWebhookRepository(PG_HOST, PG_PORT, PG_DB, timeout=2.0, client_factory=pg)
    service = WebhookService(
        repository,
        nats_client,
        nats_probe=nats_probe,
        identity_url=IDENTITY_URL,
        subjects=SUBJECTS,
    )
    chatter = start_operational_chatter(NAME)
    try:
        serve(
            NAME,
            PORT,
            service.route,
            tick=service.poll_nats,
            tick_interval=0.25,
            root=BENCH_ROOT,
        )
    finally:
        chatter.stop()


if __name__ == "__main__":
    main()
