"""Lifecycle pieces shared by the portless workers."""
from __future__ import annotations

import json
import os
import signal
from datetime import datetime, timezone
from pathlib import Path
from typing import Any

from py_kit.live import remove_live, write_live
from py_kit.logging import log_event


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

    def __init__(self, path: str | Path, worker: str, root: Path | None = None) -> None:
        self.path = Path(path)
        self.root = root or Path.cwd()
        self.worker = worker
        self.document: dict[str, Any] = {
            "worker": worker,
            "pid": os.getpid(),
            "started_at": utc_now(),
            "processed_count": 0,
            "notified_count": 0,
            "last_order_id": None,
        }
        write_live(self.root, worker, port=None, metadata={"kind": "worker"})
        log_event(worker, "INFO", "worker_started")

    def update(self, **fields: Any) -> None:
        self.document.update(fields)
        self.beat()

    def beat(self) -> None:
        self.path.parent.mkdir(parents=True, exist_ok=True)
        self.document["updated_at"] = utc_now()
        temporary = self.path.with_name(self.path.name + ".tmp")
        temporary.write_text(json.dumps(self.document, indent=2) + "\n", encoding="utf-8")
        os.replace(temporary, self.path)

    def close(self) -> None:
        remove_live(self.root, self.worker)
        log_event(self.worker, "INFO", "worker_stopped")