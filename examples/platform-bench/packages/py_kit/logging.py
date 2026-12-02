"""Structured JSON logging for platform-bench services."""
from __future__ import annotations

import json
import os
import sys
from datetime import datetime, timezone
from typing import Any


def _utc_iso() -> str:
    return datetime.now(timezone.utc).isoformat(timespec="milliseconds").replace("+00:00", "Z")


def log_event(
    service: str,
    level: str,
    msg: str,
    code: str | None = None,
    **fields: Any,
) -> None:
    record: dict[str, Any] = {
        "ts": _utc_iso(),
        "level": level.upper(),
        "service": service,
        "pid": os.getpid(),
        "msg": msg,
    }
    if code is not None:
        record["code"] = code
    record.update(fields)
    line = json.dumps(record, separators=(",", ":"), default=str)
    if level.upper() in ("ERROR", "WARN", "WARNING"):
        print(line, file=sys.stderr, flush=True)
    else:
        print(line, flush=True)