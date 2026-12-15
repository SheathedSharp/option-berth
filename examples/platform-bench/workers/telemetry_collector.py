"""Edge telemetry collector with rollups and flap-exit behavior."""
from __future__ import annotations

import time
from collections import deque
from dataclasses import dataclass, field
from typing import Any, Callable

from py_kit.logging import log_event
from py_kit.service import http_ok

NAME = "worker-telemetry"
NOISE_MODE_FLAP = "flap"


@dataclass
class TelemetrySample:
    ts: float
    ok: bool
    latency_ms: float


@dataclass
class TelemetryCollector:
    """Polls the edge proxy health endpoint and rolls up availability metrics."""

    edge_url: str
    http_ok_fn: Callable[..., tuple[bool, str]] = http_ok
    noise_mode: str = "normal"
    timeout: float = 2.0
    clock: Callable[[], float] = time.monotonic
    window: int = 60
    samples: deque[TelemetrySample] = field(default_factory=deque)
    total: int = 0
    successes: int = 0
    failures: int = 0
    consecutive_failures: int = 0
    flap_beats: int = 0
    started_at: float | None = None

    def __post_init__(self) -> None:
        if self.started_at is None:
            self.started_at = self.clock()

    def sample_once(self) -> tuple[bool, str]:
        start = self.clock()
        ok, detail = self.http_ok_fn(f"{self.edge_url.rstrip('/')}/health", timeout=self.timeout)
        elapsed_ms = (self.clock() - start) * 1000.0
        self.record(ok, elapsed_ms)
        return ok, detail

    def record(self, ok: bool, latency_ms: float = 0.0) -> TelemetrySample:
        sample = TelemetrySample(ts=self.clock(), ok=bool(ok), latency_ms=float(latency_ms))
        self.samples.append(sample)
        while len(self.samples) > self.window:
            self.samples.popleft()
        self.total += 1
        if ok:
            self.successes += 1
            self.consecutive_failures = 0
        else:
            self.failures += 1
            self.consecutive_failures += 1
        self.flap_beats += 1
        return sample

    @property
    def elapsed_s(self) -> float:
        return max(0.0, self.clock() - (self.started_at or 0.0))

    def success_rate(self) -> float:
        if self.total == 0:
            return 1.0
        return round(self.successes / self.total, 4)

    def average_latency_ms(self) -> float:
        if not self.samples:
            return 0.0
        return round(sum(sample.latency_ms for sample in self.samples) / len(self.samples), 3)

    def rollup(self) -> dict[str, Any]:
        return {
            "total": self.total,
            "successes": self.successes,
            "failures": self.failures,
            "success_rate": self.success_rate(),
            "consecutive_failures": self.consecutive_failures,
            "avg_latency_ms": self.average_latency_ms(),
            "noise_mode": self.noise_mode,
        }

    def flap_exit_due(self, *, min_beats: int = 2, min_elapsed_s: float = 2.5) -> bool:
        """Return True when a flapping exporter should exit for restart."""
        if self.noise_mode != NOISE_MODE_FLAP:
            return False
        return self.flap_beats >= min_beats and self.elapsed_s >= min_elapsed_s

    def log_rollup(self) -> None:
        log_event(NAME, "INFO", "telemetry rollup", **self.rollup())


def should_exit_flap(collector: TelemetryCollector) -> bool:
    return collector.flap_exit_due()
