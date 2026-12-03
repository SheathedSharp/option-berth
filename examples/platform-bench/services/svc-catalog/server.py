#!/usr/bin/env python3
"""Catalog: Postgres catalog rows with Redis cache and feature flags."""
from __future__ import annotations

import json
import os
import sys
import time
from pathlib import Path
from typing import Any

BENCH_ROOT = Path(os.environ.get("BENCH_ROOT", str(Path(__file__).resolve().parents[2]))).resolve()
sys.path.insert(0, str(BENCH_ROOT / "packages"))

from py_kit.logging import log_event  # noqa: E402
from py_kit.pgwire import PgClient, PgError, sql_quote  # noqa: E402
from py_kit.rediswire import RedisClient  # noqa: E402
from py_kit.service import Request, http_ok, serve, wait_for  # noqa: E402

NAME = "svc-catalog"
PORT = int(os.environ["PORT"])
PG_HOST = os.environ.get("PG_HOST", "127.0.0.1")
PG_PORT = int(os.environ.get("PG_PORT", "5432"))
PG_DB = os.environ.get("PG_DB", "plat_main")
REDIS_HOST = os.environ.get("REDIS_HOST", "127.0.0.1")
REDIS_PORT = int(os.environ.get("REDIS_PORT", "6379"))
IDENTITY_URL = os.environ.get("IDENTITY_URL", "http://127.0.0.1:1").rstrip("/")
_flags_raw = Path(os.environ.get("FEATURE_FLAGS_FILE", "config/feature_flags.json"))
FLAGS_PATH = _flags_raw if _flags_raw.is_absolute() else BENCH_ROOT / _flags_raw
CACHE_KEY = "catalog:items"
CACHE_TTL = 30


def load_flags() -> dict[str, Any]:
    try:
        flags = json.loads(FLAGS_PATH.read_text(encoding="utf-8"))
    except (OSError, json.JSONDecodeError):
        flags = None
    if not isinstance(flags, dict):
        log_event(
            NAME,
            "ERROR",
            "feature flags file config/feature_flags.json missing or failed schema validation",
            code="E_FEATURE_FLAGS_INVALID",
        )
        raise SystemExit(2)
    version = flags.get("schema_version")
    promo = flags.get("enable_promo_codes")
    try:
        version_ok = int(version) >= 2
    except (TypeError, ValueError):
        version_ok = False
    if not version_ok or not isinstance(promo, bool):
        log_event(
            NAME,
            "ERROR",
            "feature flags file config/feature_flags.json missing or failed schema validation",
            code="E_FEATURE_FLAGS_INVALID",
        )
        raise SystemExit(2)
    return flags


FLAGS = load_flags()


def pg() -> PgClient:
    return PgClient(PG_HOST, PG_PORT, user="plat", database=PG_DB, timeout=2.0)


def redis() -> RedisClient:
    return RedisClient(REDIS_HOST, REDIS_PORT, timeout=1.5)


def migrations_ready() -> bool:
    try:
        with pg() as client:
            rows = client.query("SELECT count(*) AS n FROM schema_migrations")
        return int(rows[0]["n"] or 0) >= 5
    except (OSError, PgError, ValueError, KeyError):
        return False


def load_items() -> list[dict[str, Any]]:
    try:
        with redis() as client:
            cached = client.get(CACHE_KEY)
        if cached:
            return json.loads(cached)
    except (OSError, json.JSONDecodeError):
        pass
    with pg() as client:
        rows = client.query(
            "SELECT sku, name, category, price_cents, currency, active "
            "FROM catalog_items WHERE active = TRUE ORDER BY sku"
        )
    items = [
        {
            "sku": row["sku"],
            "name": row["name"],
            "category": row["category"],
            "price_cents": int(row["price_cents"] or 0),
            "currency": row["currency"] or "USD",
            "active": row["active"] == "t",
        }
        for row in rows
    ]
    try:
        with redis() as client:
            client.set(CACHE_KEY, json.dumps(items), ex=CACHE_TTL)
    except OSError:
        pass
    return items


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
        identity_ok, _ = http_ok(f"{IDENTITY_URL}/health")
        if not identity_ok:
            return 503, {"ok": False, "service": NAME}
        return 200, {"ok": True, "service": NAME}

    if request.method == "GET" and request.path == "/items":
        try:
            items = load_items()
        except (OSError, PgError, json.JSONDecodeError):
            return 503, {"ok": False, "service": NAME}
        return 200, {"ok": True, "items": items, "flags": FLAGS}

    if request.method == "GET" and request.path.startswith("/items/"):
        sku = request.path.split("/", 2)[-1]
        try:
            with pg() as client:
                rows = client.query(
                    "SELECT sku, name, category, price_cents, currency, active "
                    f"FROM catalog_items WHERE sku = {sql_quote(sku)} AND active = TRUE"
                )
        except (OSError, PgError):
            return 503, {"ok": False, "service": NAME}
        if not rows:
            return 404, {"ok": False, "service": NAME}
        row = rows[0]
        item = {
            "sku": row["sku"],
            "name": row["name"],
            "category": row["category"],
            "price_cents": int(row["price_cents"] or 0),
            "currency": row["currency"] or "USD",
            "active": row["active"] == "t",
        }
        return 200, {"ok": True, "item": item}

    return 404, {"ok": False, "service": NAME, "path": request.path}


def main() -> None:
    deadline = time.monotonic() + 5.0
    while time.monotonic() < deadline:
        if migrations_ready():
            break
        time.sleep(0.2)
    else:
        if not migrations_ready():
            log_event(NAME, "ERROR", "postgres schema not migrated", code="E_SCHEMA_NOT_MIGRATED")
            raise SystemExit(2)

    if not wait_for(migrations_ready, timeout=0.1):
        log_event(NAME, "ERROR", "postgres schema not migrated", code="E_SCHEMA_NOT_MIGRATED")
        raise SystemExit(2)

    serve(NAME, PORT, route, root=BENCH_ROOT)


if __name__ == "__main__":
    main()