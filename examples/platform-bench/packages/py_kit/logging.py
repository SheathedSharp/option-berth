"""Structured JSON logging and periodic operational chatter for Python services."""
from __future__ import annotations

import json
import os
import random
import sys
import threading
import time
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


_CHATTER_TEMPLATES: tuple[tuple[str, str, str], ...] = (
    ("DEBUG", "pool health sample", "pool"),
    ("INFO", "cache gc cycle complete", "cache"),
    ("DEBUG", "upstream probe ok", "upstream"),
    ("INFO", "request queue depth sample", "queue"),
    ("DEBUG", "runtime memory sample", "runtime"),
    ("INFO", "scheduler tick processed", "scheduler"),
    ("WARN", "upstream latency elevated", "upstream"),
    ("DEBUG", "connection keepalive refreshed", "pool"),
    ("DEBUG", "session store sweep complete", "session"),
    ("INFO", "background verification pass finished", "verify"),
)

_UPSTREAM_TARGETS = ("redis", "postgres", "identity", "catalog", "inventory", "payments")


class ChatterHandle:
    """Controller returned by :func:`start_operational_chatter`.

    Calling :meth:`stop` is idempotent; services always stop chatter in their
    shutdown path so interpreter exit never blocks on it.
    """

    def __init__(self, service: str, interval_ms: int) -> None:
        self.service = service
        self.interval_ms = interval_ms
        self._stop = threading.Event()
        self._thread: threading.Thread | None = None
        self.tick = 0

    @property
    def active(self) -> bool:
        return self._thread is not None and self._thread.is_alive()

    def stop(self, timeout: float = 1.0) -> None:
        self._stop.set()
        thread = self._thread
        if thread is not None and thread is not threading.current_thread():
            thread.join(timeout=timeout)

    def _run(self, seed: int) -> None:
        rng = random.Random(seed)
        while not self._stop.wait(self.interval_ms / 1000.0):
            self.tick += 1
            emit_chatter_sample(self.service, self.tick, rng)


def emit_chatter_sample(service: str, tick: int, rng: random.Random) -> None:
    level, msg, kind = rng.choice(_CHATTER_TEMPLATES)
    fields: dict[str, Any] = {"component": kind, "tick": tick}
    if kind == "pool":
        fields["open_conns"] = rng.randint(1, 8)
        fields["idle_conns"] = rng.randint(0, 4)
        fields["wait_ms"] = rng.randint(0, 12)
    elif kind == "cache":
        fields["entries"] = rng.randint(64, 576)
        fields["evicted"] = rng.randint(0, 6)
        fields["duration_ms"] = rng.randint(1, 25)
    elif kind == "upstream":
        fields["target"] = rng.choice(_UPSTREAM_TARGETS)
        fields["latency_ms"] = rng.randint(140, 340) if level == "WARN" else rng.randint(4, 95)
        fields["status"] = 200
    elif kind == "queue":
        fields["depth"] = rng.randint(0, 18)
        fields["in_flight"] = rng.randint(0, 6)
    elif kind == "runtime":
        fields["heap_mb"] = rng.randint(12, 108)
        fields["threads"] = rng.randint(6, 32)
    elif kind == "scheduler":
        fields["jobs_run"] = rng.randint(0, 3)
        fields["due"] = 0
    elif kind == "session":
        fields["scanned"] = rng.randint(0, 40)
        fields["expired"] = rng.randint(0, 3)
    else:
        fields["checks"] = rng.randint(1, 6)
        fields["duration_ms"] = rng.randint(2, 40)
    log_event(service, level, msg, code=f"chatter_{kind}", **fields)


def resolve_chatter_interval_ms(interval_ms: int | str | None = None) -> int:
    """Resolve the chatter interval from an explicit value or env.

    ``LOG_NOISE_INTERVAL_MS=0`` disables chatter. Negative or malformed values
    are treated as disabled so tests stay quiet when they opt out.
    """
    raw: Any = interval_ms
    if raw is None:
        raw = os.environ.get("LOG_NOISE_INTERVAL_MS", "2000")
    if isinstance(raw, bool):
        return 0
    try:
        value = int(raw)
    except (TypeError, ValueError):
        return 0
    if value <= 0:
        return 0
    return value


def start_operational_chatter(
    service: str,
    interval_ms: int | str | None = None,
    *,
    seed: int | None = None,
) -> ChatterHandle:
    """Start realistic background operational logs for ``service``.

    The emitter writes only log records; it holds no service state. With
    ``LOG_NOISE_INTERVAL_MS=0`` (or an interval <= 0) it returns an inert
    handle without spawning a thread.
    """
    resolved = resolve_chatter_interval_ms(interval_ms)
    handle = ChatterHandle(service, resolved)
    if resolved <= 0:
        return handle
    if seed is None:
        seed = (os.getpid() * 7919 + len(service) * 104729) & 0xFFFFFFFF
    thread = threading.Thread(
        target=handle._run,
        args=(seed,),
        name=f"chatter-{service}",
    )
    handle._thread = thread
    thread.start()
    return handle


def stop_operational_chatter(handle: ChatterHandle | None) -> None:
    if handle is not None:
        handle.stop()


def log_throughput_summary(service: str, window_s: float, requests: int, errors: int) -> None:
    """Emit a compact periodic throughput summary line."""
    rate = requests / window_s if window_s > 0 else 0.0
    log_event(
        service,
        "INFO",
        "throughput summary",
        window_s=round(window_s, 2),
        requests=requests,
        errors=errors,
        requests_per_s=round(rate, 2),
    )


def elapsed_ms(started_at: float) -> float:
    return round((time.monotonic() - started_at) * 1000.0, 3)
