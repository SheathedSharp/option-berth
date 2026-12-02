"""Lifecycle pieces shared by the two portless workers.

A worker has no listening port, so its liveness is a heartbeat file it rewrites
every half second. The file is replaced atomically: a reader either sees the
previous complete document or the next one, never a half-written one.
"""
from __future__ import annotations

import json
import os
import signal
from datetime import datetime, timezone
from pathlib import Path
from typing import Any


def utc_now() -> str:
    return datetime.now(timezone.utc).isoformat(timespec="seconds")


class StopFlag:
    """A SIGTERM/SIGINT flag the main loop checks between messages."""

    def __init__(self) -> None:
        self.requested = False

    def install(self) -> "StopFlag":
        def _stop(signum: int, frame: object) -> None:
            self.requested = True

        signal.signal(signal.SIGTERM, _stop)
        signal.signal(signal.SIGINT, _stop)
        return self


class Heartbeat:
    """A JSON file naming the worker, its pid and what it has done so far."""

    def __init__(self, path: str | Path, worker: str) -> None:
        self.path = Path(path)
        self.document: dict[str, Any] = {
            "worker": worker,
            "pid": os.getpid(),
            "started_at": utc_now(),
            "processed_count": 0,
            "notified_count": 0,
            "last_order_id": None,
        }

    def update(self, **fields: Any) -> None:
        self.document.update(fields)
        self.beat()

    def beat(self) -> None:
        self.path.parent.mkdir(parents=True, exist_ok=True)
        self.document["updated_at"] = utc_now()
        temporary = self.path.with_name(self.path.name + ".tmp")
        temporary.write_text(json.dumps(self.document, indent=2) + "\n", encoding="utf-8")
        os.replace(temporary, self.path)
