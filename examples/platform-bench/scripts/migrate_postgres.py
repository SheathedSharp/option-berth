#!/usr/bin/env python3
"""Apply ordered SQL migrations under migrations/."""
from __future__ import annotations

import json
import os
import re
import sys
import time
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]
MIGRATIONS_DIR = ROOT / "migrations"
sys.path.insert(0, str(ROOT / "packages"))

from py_kit.pgwire import PgClient, PgError, sql_quote  # noqa: E402

PG_HOST = os.environ.get("PG_HOST", "127.0.0.1")
PG_PORT = int(os.environ.get("PG_PORT", "5432"))
PG_DB = os.environ.get("PG_DB", "plat_main")
WAIT_S = 15.0
VERSION_RE = re.compile(r"^(\d+)_")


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


def migration_files() -> list[Path]:
    return sorted(MIGRATIONS_DIR.glob("*.sql"), key=lambda path: path.name)


def applied_versions(client: PgClient) -> set[int]:
    try:
        rows = client.query("SELECT version FROM schema_migrations ORDER BY version")
    except PgError:
        return set()
    out: set[int] = set()
    for row in rows:
        raw = row.get("version")
        if raw is None:
            continue
        out.add(int(raw))
    return out


def main() -> int:
    applied: list[int] = []
    with connect() as client:
        client.execute("SELECT pg_advisory_lock(42001)")
        try:
            for path in migration_files():
                match = VERSION_RE.match(path.name)
                if not match:
                    continue
                version = int(match.group(1))
                name = path.stem
                known = applied_versions(client)
                sql = path.read_text(encoding="utf-8")
                client.execute(sql)
                client.execute(
                    "INSERT INTO schema_migrations (version, name) VALUES ("
                    f"{version}, {sql_quote(name)}) ON CONFLICT (version) DO NOTHING"
                )
                if version not in known:
                    applied.append(version)
            counts = client.query(
                "SELECT "
                "(SELECT count(*) FROM schema_migrations) AS schema_version, "
                "(SELECT count(*) FROM catalog_items) AS catalog_items, "
                "(SELECT count(*) FROM inventory_ledger) AS inventory_ledger, "
                "(SELECT count(*) FROM orders) AS orders"
            )
        finally:
            try:
                client.execute("SELECT pg_advisory_unlock(42001)")
            except (OSError, PgError):
                pass
    row = counts[0] if counts else {}
    print(
        json.dumps(
            {
                "database": PG_DB,
                "applied_versions": applied,
                "schema_version": int(row.get("schema_version") or 0),
                "tables": row,
            }
        )
    )
    return 0


if __name__ == "__main__":
    raise SystemExit(main())