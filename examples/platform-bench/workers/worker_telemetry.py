#!/usr/bin/env python3
"""Optional telemetry poller against the edge proxy health endpoint."""
from __future__ import annotations

import os
import sys
import time
from pathlib import Path

BENCH_ROOT = Path(os.environ.get("BENCH_ROOT", str(Path(__file__).resolve().parents[1]))).resolve()
_PACKAGES = str(BENCH_ROOT / "packages")
if _PACKAGES not in sys.path:
    sys.path.insert(0, _PACKAGES)

from py_kit.logging import log_event, start_operational_chatter  # noqa: E402
from py_kit.worker import Heartbeat, StopFlag  # noqa: E402

from telemetry_collector import NAME, TelemetryCollector  # noqa: E402

EDGE_URL = os.environ.get("EDGE_URL", "http://127.0.0.1:1").rstrip("/")
_hb_raw = Path(os.environ.get("HEARTBEAT", ".runtime/worker-telemetry.heartbeat"))
HEARTBEAT = _hb_raw if _hb_raw.is_absolute() else BENCH_ROOT / _hb_raw
NOISE_MODE = os.environ.get("TELEMETRY_NOISE_MODE", "normal")


def main() -> None:
    stop = StopFlag().install()
    heartbeat = Heartbeat(HEARTBEAT, NAME, root=BENCH_ROOT)
    collector = TelemetryCollector(EDGE_URL, noise_mode=NOISE_MODE)
    chatter = start_operational_chatter(NAME)
    try:
        while not stop.requested:
            ok, _ = collector.sample_once()
            heartbeat.update(
                edge_ok=ok,
                noise_mode=NOISE_MODE,
                samples=collector.total,
                success_rate=collector.success_rate(),
                avg_latency_ms=collector.average_latency_ms(),
            )
            if collector.flap_exit_due():
                log_event(
                    NAME,
                    "WARN",
                    "optional telemetry exporter buffer flushed late; exiting for restart",
                    code="W_TELEMETRY_SINK_TIMEOUT",
                    rollup=collector.rollup(),
                )
                raise SystemExit(1)
            if collector.total % 5 == 0:
                collector.log_rollup()
            time.sleep(2.0)
    finally:
        chatter.stop()
        heartbeat.close()


if __name__ == "__main__":
    main()
