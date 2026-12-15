#!/usr/bin/env python3
"""Catalog: Postgres catalog rows with Redis cache and feature flags."""
from __future__ import annotations

import os
import sys
import time
from pathlib import Path

if __package__ in (None, ""):
    _services_dir = str(Path(__file__).resolve().parents[1])
    if _services_dir not in sys.path:
        sys.path.insert(0, _services_dir)
    __package__ = "svc-catalog"

BENCH_ROOT = Path(
    os.environ.get("BENCH_ROOT", str(Path(__file__).resolve().parents[2]))
).resolve()
_PACKAGES = str(BENCH_ROOT / "packages")
if _PACKAGES not in sys.path:
    sys.path.insert(0, _PACKAGES)

from py_kit.logging import log_event, start_operational_chatter  # noqa: E402
from py_kit.pgwire import PgClient, PgError  # noqa: E402
from py_kit.rediswire import RedisClient  # noqa: E402
from py_kit.service import serve, wait_for  # noqa: E402

from .cache import CatalogCache  # noqa: E402
from .flags import FlagsError, load_feature_flags  # noqa: E402
from .handlers import NAME, CatalogService  # noqa: E402
from .repository import PgCatalogRepository  # noqa: E402

PORT = int(os.environ["PORT"])
PG_HOST = os.environ.get("PG_HOST", "127.0.0.1")
PG_PORT = int(os.environ.get("PG_PORT", "5432"))
PG_DB = os.environ.get("PG_DB", "plat_main")
REDIS_HOST = os.environ.get("REDIS_HOST", "127.0.0.1")
REDIS_PORT = int(os.environ.get("REDIS_PORT", "6379"))
IDENTITY_URL = os.environ.get("IDENTITY_URL", "http://127.0.0.1:1").rstrip("/")
_flags_raw = Path(os.environ.get("FEATURE_FLAGS_FILE", "config/feature_flags.json"))
FLAGS_PATH = _flags_raw if _flags_raw.is_absolute() else BENCH_ROOT / _flags_raw


def pg() -> PgClient:
    return PgClient(PG_HOST, PG_PORT, user="plat", database=PG_DB, timeout=2.0)


def redis() -> RedisClient:
    return RedisClient(REDIS_HOST, REDIS_PORT, timeout=1.5)


def load_flags():
    try:
        return load_feature_flags(FLAGS_PATH)
    except FlagsError as error:
        log_event(
            NAME,
            "ERROR",
            f"feature flags file {FLAGS_PATH} missing or failed schema validation: {error.detail}",
            code="E_FEATURE_FLAGS_INVALID",
            path=str(FLAGS_PATH),
        )
        raise SystemExit(2) from error


def main() -> None:
    flags = load_flags()
    repository = PgCatalogRepository(
        PG_HOST, PG_PORT, PG_DB, timeout=2.0, client_factory=pg,
    )
    cache = CatalogCache(redis, default_ttl=flags.cache_ttl)
    service = CatalogService(
        repository, cache, flags, identity_url=IDENTITY_URL,
    )

    deadline = time.monotonic() + 5.0
    while time.monotonic() < deadline:
        if repository.migrations_ready():
            break
        time.sleep(0.2)
    else:
        if not repository.migrations_ready():
            log_event(NAME, "ERROR", "postgres schema not migrated", code="E_SCHEMA_NOT_MIGRATED")
            raise SystemExit(2)

    if not wait_for(repository.migrations_ready, timeout=0.1):
        log_event(NAME, "ERROR", "postgres schema not migrated", code="E_SCHEMA_NOT_MIGRATED")
        raise SystemExit(2)

    chatter = start_operational_chatter(NAME)
    try:
        serve(
            NAME,
            PORT,
            service.route,
            root=BENCH_ROOT,
            metadata={"schema_version": flags.schema_version},
        )
    finally:
        chatter.stop()


if __name__ == "__main__":
    main()
