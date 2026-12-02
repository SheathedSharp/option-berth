#!/usr/bin/env python3
"""Wire-level readiness for the three containers.

Usage: python3 scripts/check_infra.py <postgres|redis|nats> <port> [db_name]

This is what the manifest's `health: command:` runs. It speaks each protocol
instead of checking that a port accepts, because a published port opens before
the process behind it can answer — and `nats:2-alpine` has no shell, so the
check cannot run inside the container.
"""
from __future__ import annotations

import json
import sys
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT))

from libs.py.natswire import NatsClient, NatsError  # noqa: E402
from libs.py.pgwire import PgClient, PgError  # noqa: E402
from libs.py.rediswire import RedisClient, RedisError  # noqa: E402

USAGE = "usage: python3 scripts/check_infra.py <postgres|redis|nats> <port> [db_name]"


def check_postgres(port: int, database: str) -> bool:
    try:
        with PgClient("127.0.0.1", port, user="plat", database=database, timeout=2.0) as client:
            return client.ping()
    except (OSError, PgError, ConnectionError):
        return False


def check_redis(port: int) -> bool:
    try:
        with RedisClient("127.0.0.1", port, timeout=2.0) as client:
            return client.ping()
    except (OSError, RedisError, ConnectionError):
        return False


def check_nats(port: int) -> bool:
    try:
        with NatsClient("127.0.0.1", port, timeout=2.0) as client:
            return client.ping()
    except (OSError, NatsError, ConnectionError):
        return False


def main(argv: list[str]) -> int:
    if len(argv) < 2:
        print(USAGE, file=sys.stderr)
        return 2
    kind, raw_port = argv[0], argv[1]
    database = argv[2] if len(argv) > 2 else "plat_main"
    try:
        port = int(raw_port)
    except ValueError:
        print(f"check_infra: {raw_port!r} is not a port", file=sys.stderr)
        return 2

    if kind == "postgres":
        healthy = check_postgres(port, database)
    elif kind == "redis":
        healthy = check_redis(port)
    elif kind == "nats":
        healthy = check_nats(port)
    else:
        print(USAGE, file=sys.stderr)
        return 2

    print(json.dumps({"check": kind, "port": port, "ok": healthy}))
    return 0 if healthy else 1


if __name__ == "__main__":
    raise SystemExit(main(sys.argv[1:]))
