#!/usr/bin/env python3
"""Optional telemetry poller against the edge proxy health endpoint."""
from __future__ import annotations

import os
import sys
import time
from pathlib import Path

BENCH_ROOT = Path(os.environ.get("BENCH_ROOT", str(Path(__file__).resolve().parents[1]))).resolve()
sys.path.insert(0, str(BENCH_ROOT / "packages"))

from py_kit.logging import log_event  # noqa: E402
from py_kit.service import http_ok  # noqa: E402
from py_kit.worker import Heartbeat, StopFlag  # noqa: E402

NAME = "worker-telemetry"
EDGE_URL = os.environ.get("EDGE_URL", "http://127.0.0.1:1").rstrip("/")
_hb_raw = Path(os.environ.get("HEARTBEAT", ".runtime/worker-telemetry.heartbeat"))
HEARTBEAT = _hb_raw if _hb_raw.is_absolute() else BENCH_ROOT / _hb_raw
NOISE_MODE = os.environ.get("TELEMETRY_NOISE_MODE", "normal")


def main() -> None:
    stop = StopFlag().install()
    heartbeat = Heartbeat(HEARTBEAT, NAME, root=BENCH_ROOT)
    flap_beats = 0
    started = time.monotonic()
    try:
        while not stop.requested:
            ok, _ = http_ok(f"{EDGE_URL}/health", timeout=2.0)
            heartbeat.update(edge_ok=ok, noise_mode=NOISE_MODE)
            if NOISE_MODE == "flap":
                flap_beats += 1
                if flap_beats >= 2 and time.monotonic() - started >= 2.5:
                    log_event(
                        NAME,
                        "WARN",
                        "optional telemetry exporter buffer flushed late; exiting for restart",
                        code="W_TELEMETRY_SINK_TIMEOUT",
                    )
                    heartbeat.close()
                    raise SystemExit(1)
            time.sleep(2.0)
    finally:
        heartbeat.close()


if __name__ == "__main__":
    main()