#!/usr/bin/env python3
"""Apply schema/001_init.sql to this worktree's database.

`prepare:` runs this before svc-catalog starts. Postgres may still be starting
when the container's port first accepts, so the connection is retried for up to
15 seconds; the schema itself is idempotent, so running it twice is safe.
"""
from __future__ import annotations

import json
import os
import sys
import time
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT))

from libs.py.pgwire import PgClient, PgError  # noqa: E402

SCHEMA = ROOT / "schema" / "001_init.sql"
PG_HOST = os.environ.get("PG_HOST", "127.0.0.1")
PG_PORT = int(os.environ.get("PG_PORT", "5432"))
PG_DB = os.environ.get("PG_DB", "plat_main")
WAIT_S = 15.0


def connect() -> PgClient:
    deadline = time.monotonic() + WAIT_S
    last: Exception | None = None
    while time.monotonic() < deadline:
        client = PgClient(PG_HOST, PG_PORT, user="plat", database=PG_DB, timeout=3.0)
        try:
            client.connect()
            return client
        except (OSError, PgError) as error:
            last = error
            client.close()
            time.sleep(0.5)
    raise SystemExit(f"FATAL: cannot reach Postgres at {PG_HOST}:{PG_PORT}: {last}")


def main() -> int:
    script = SCHEMA.read_text(encoding="utf-8")
    with connect() as client:
        # Serialize concurrent prepare runs so Postgres never races on
        # CREATE TABLE IF NOT EXISTS across parallel services.
        client.execute("SELECT pg_advisory_lock(42001)")
        try:
            tag = client.execute(script)
            counts = client.query(
                "SELECT (SELECT count(*) FROM catalog_items) AS catalog_items, "
                "(SELECT count(*) FROM inventory_ledger) AS inventory_ledger"
            )
        finally:
            try:
                client.execute("SELECT pg_advisory_unlock(42001)")
            except (OSError, PgError):
                pass
    print(
        json.dumps(
            {
                "database": PG_DB,
                "schema": str(SCHEMA),
                "last_tag": tag,
                "tables": counts[0] if counts else {},
            }
        )
    )
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
