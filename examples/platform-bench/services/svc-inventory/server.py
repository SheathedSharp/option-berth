#!/usr/bin/env python3
"""Inventory ledger with deferred checkpoint verification."""
from __future__ import annotations

import os
import sys
import time
from pathlib import Path

if __package__ in (None, ""):
    _services_dir = str(Path(__file__).resolve().parents[1])
    if _services_dir not in sys.path:
        sys.path.insert(0, _services_dir)
    __package__ = "svc-inventory"

BENCH_ROOT = Path(
    os.environ.get("BENCH_ROOT", str(Path(__file__).resolve().parents[2]))
).resolve()
_PACKAGES = str(BENCH_ROOT / "packages")
if _PACKAGES not in sys.path:
    sys.path.insert(0, _PACKAGES)

from py_kit.live import remove_live  # noqa: E402
from py_kit.logging import log_event, start_operational_chatter  # noqa: E402
from py_kit.pgwire import PgClient  # noqa: E402
from py_kit.rediswire import RedisClient  # noqa: E402
from py_kit.service import serve  # noqa: E402

from .handlers import NAME, InventoryService  # noqa: E402
from .ledger import CheckpointCorrupt, write_baseline_checkpoint  # noqa: E402
from .repository import PgInventoryRepository  # noqa: E402

PORT = int(os.environ["PORT"])
PG_HOST = os.environ.get("PG_HOST", "127.0.0.1")
PG_PORT = int(os.environ.get("PG_PORT", "5432"))
PG_DB = os.environ.get("PG_DB", "plat_main")
REDIS_HOST = os.environ.get("REDIS_HOST", "127.0.0.1")
REDIS_PORT = int(os.environ.get("REDIS_PORT", "6379"))
_cp_raw = Path(os.environ.get("LEDGER_CHECKPOINT", ".runtime/ledger_checkpoint.json"))
LEDGER_CHECKPOINT = _cp_raw if _cp_raw.is_absolute() else BENCH_ROOT / _cp_raw
CHECKPOINT_DELAY_S = float(os.environ.get("CHECKPOINT_DELAY_S", "0.8"))
LOW_STOCK_THRESHOLD = int(os.environ.get("LOW_STOCK_THRESHOLD", "10"))


def pg() -> PgClient:
    return PgClient(PG_HOST, PG_PORT, user="plat", database=PG_DB, timeout=2.0)


def redis() -> RedisClient:
    return RedisClient(REDIS_HOST, REDIS_PORT, timeout=1.5)


def main() -> None:
    write_baseline_checkpoint(LEDGER_CHECKPOINT)
    repository = PgInventoryRepository(
        PG_HOST, PG_PORT, PG_DB, timeout=2.0, client_factory=pg,
    )
    service = InventoryService(
        repository,
        redis,
        checkpoint_path=LEDGER_CHECKPOINT,
        checkpoint_delay_s=CHECKPOINT_DELAY_S,
        low_stock_threshold=LOW_STOCK_THRESHOLD,
    )
    chatter = start_operational_chatter(NAME)

    def tick() -> None:
        try:
            service.check_checkpoint()
        except CheckpointCorrupt as error:
            log_event(
                NAME,
                "ERROR",
                f"ledger checkpoint checksum verification failed for {LEDGER_CHECKPOINT}: {error.detail}",
                code="E_LEDGER_CHECKPOINT_CORRUPT",
                path=str(LEDGER_CHECKPOINT),
            )
            chatter.stop()
            remove_live(BENCH_ROOT, NAME)
            os._exit(1)

    try:
        serve(
            NAME,
            PORT,
            service.route,
            tick=tick,
            tick_interval=0.2,
            root=BENCH_ROOT,
        )
    finally:
        chatter.stop()


if __name__ == "__main__":
    main()
