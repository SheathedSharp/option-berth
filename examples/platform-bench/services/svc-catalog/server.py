#!/usr/bin/env python3
"""Catalog reads: rows from Postgres, a 60-second cache in Redis.

The feature-flags file is a required input, not an optional extra: a catalog
started without the flags it was built against would serve rows the storefront
was told to hide, so a missing or invalid file stops the process (exit 2) with
the command that writes it.
"""
from __future__ import annotations

import json
import os
import sys
from pathlib import Path

ROOT = Path(__file__).resolve().parents[2]
sys.path.insert(0, str(ROOT))

from libs.py.pgwire import PgClient, PgError  # noqa: E402
from libs.py.rediswire import RedisClient  # noqa: E402
from libs.py.service import Request, http_ok, log, log_error, serve, wait_for  # noqa: E402

NAME = "svc-catalog"
PORT = int(os.environ["PORT"])
PG_HOST = os.environ.get("PG_HOST", "127.0.0.1")
PG_PORT = int(os.environ.get("PG_PORT", "5432"))
PG_DB = os.environ.get("PG_DB", "plat_main")
REDIS_HOST = os.environ.get("REDIS_HOST", "127.0.0.1")
REDIS_PORT = int(os.environ.get("REDIS_PORT", "6379"))
AUTH_URL = os.environ.get("AUTH_URL", "http://127.0.0.1:1")
REQUIRED_FILE = Path(os.environ.get("REQUIRED_FILE", "config/catalog_flags.json"))
CACHE_KEY = "catalog:items"
CACHE_TTL_S = 60


def check_flags() -> dict[str, object]:
    try:
        flags = json.loads(REQUIRED_FILE.read_text(encoding="utf-8"))
    except (OSError, json.JSONDecodeError):
        flags = None
    if not isinstance(flags, dict) or not isinstance(flags.get("featured_skus"), list) \
            or not flags["featured_skus"]:
        log_error(
            f"FATAL: {NAME} missing required feature flags file {REQUIRED_FILE} "
            "(run python3 scripts/sync_catalog_flags.py)"
        )
        raise SystemExit(2)
    return flags


FLAGS = check_flags()


def pg() -> PgClient:
    return PgClient(PG_HOST, PG_PORT, user="plat", database=PG_DB, timeout=2.0)


def redis() -> RedisClient:
    return RedisClient(REDIS_HOST, REDIS_PORT, timeout=1.5)


def postgres_reachable() -> bool:
    try:
        with pg() as client:
            return client.ping()
    except (OSError, PgError):
        return False


def load_items() -> tuple[list[dict[str, object]], str]:
    with redis() as client:
        cached = client.get(CACHE_KEY)
    if cached:
        return json.loads(cached), "cache"
    with pg() as client:
        rows = client.query(
            "SELECT sku, title, price_cents, active FROM catalog_items "
            "WHERE active ORDER BY sku"
        )
    items = [
        {
            "sku": row["sku"],
            "title": row["title"],
            "price_cents": int(row["price_cents"] or 0),
            "active": row["active"] == "t",
        }
        for row in rows
    ]
    with redis() as client:
        client.set(CACHE_KEY, json.dumps(items), ex=CACHE_TTL_S)
    return items, "postgres"


def route(request: Request) -> tuple[int, dict[str, object]]:
    if request.method == "GET" and request.path == "/health":
        try:
            with pg() as client:
                rows = client.query("SELECT count(*) AS items_count FROM catalog_items")
            items_count = int(rows[0]["items_count"] or 0)
        except (OSError, PgError) as error:
            return 503, {"ok": False, "service": NAME, "error": f"postgres: {error}"}
        try:
            with redis() as client:
                if not client.ping():
                    return 503, {"ok": False, "service": NAME, "error": "redis did not answer PING"}
        except OSError as error:
            return 503, {"ok": False, "service": NAME, "error": f"redis: {error}"}
        auth_ok, detail = http_ok(f"{AUTH_URL}/health")
        if not auth_ok:
            return 503, {"ok": False, "service": NAME, "error": f"svc-auth: {detail}"}
        return 200, {"ok": True, "service": NAME, "items_count": items_count}

    if request.method == "GET" and request.path == "/items":
        try:
            items, source = load_items()
        except (OSError, PgError, json.JSONDecodeError) as error:
            return 503, {"ok": False, "service": NAME, "error": str(error)}
        return 200, {"items": items, "source": source}

    return 404, {"ok": False, "service": NAME, "path": request.path}


def main() -> None:
    if not wait_for(postgres_reachable, timeout=15.0):
        log_error(
            f"FATAL: {NAME} cannot reach Postgres at {PG_HOST}:{PG_PORT}; "
            "start the postgres service first"
        )
        raise SystemExit(2)
    log(f"{NAME} serves {len(FLAGS['featured_skus'])} featured skus: "
        f"{', '.join(str(sku) for sku in FLAGS['featured_skus'])}")
    serve(NAME, PORT, route)


if __name__ == "__main__":
    main()
