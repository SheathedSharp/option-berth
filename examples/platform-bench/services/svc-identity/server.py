#!/usr/bin/env python3
"""Identity: HMAC token mint and verify backed by Redis session hints."""
from __future__ import annotations

import os
import sys
import time
from pathlib import Path

if __package__ in (None, ""):
    _services_dir = str(Path(__file__).resolve().parents[1])
    if _services_dir not in sys.path:
        sys.path.insert(0, _services_dir)
    __package__ = "svc-identity"

BENCH_ROOT = Path(
    os.environ.get("BENCH_ROOT", str(Path(__file__).resolve().parents[2]))
).resolve()
_PACKAGES = str(BENCH_ROOT / "packages")
if _PACKAGES not in sys.path:
    sys.path.insert(0, _PACKAGES)

from py_kit.live import remove_live  # noqa: E402
from py_kit.logging import log_event, start_operational_chatter  # noqa: E402
from py_kit.rediswire import RedisClient  # noqa: E402
from py_kit.service import Request, serve, wait_for  # noqa: E402

from .config_loader import (  # noqa: E402
    KeyRing,
    SigningConfigError,
    file_digest,
    load_signing_config,
    resolve_bench_path,
)
from .handlers import NAME, IdentityService  # noqa: E402
from .sessions import SlidingWindowRateLimiter  # noqa: E402

PORT = int(os.environ["PORT"])
REDIS_HOST = os.environ.get("REDIS_HOST", "127.0.0.1")
REDIS_PORT = int(os.environ.get("REDIS_PORT", "6379"))
READY_DELAY = float(os.environ.get("READY_DELAY", "0"))
SIGNING_STORE = resolve_bench_path(BENCH_ROOT, "SIGNING_KEYS_FILE", "config/signing_keys.json")
TOKEN_TTL_S = float(os.environ.get("TOKEN_TTL_S", "0") or "0")


def redis() -> RedisClient:
    return RedisClient(REDIS_HOST, REDIS_PORT, timeout=1.5)


def _log_config_failure(error: SigningConfigError) -> None:
    if error.code == "E_KEY_POLICY_DRIFT":
        log_event(
            NAME,
            "ERROR",
            f"active signing key policy violation in {SIGNING_STORE}: {error.detail}",
            code="E_KEY_POLICY_DRIFT",
            path=str(SIGNING_STORE),
        )
        return
    log_event(
        NAME,
        "ERROR",
        f"signing key file {SIGNING_STORE} missing or unreadable: {error.detail}",
        code="E_SIGNING_KEY_MISSING",
        path=str(SIGNING_STORE),
    )


def load_signing_material() -> KeyRing:
    try:
        config = load_signing_config(SIGNING_STORE)
    except SigningConfigError as error:
        _log_config_failure(error)
        raise SystemExit(2) from error
    return KeyRing(config)


def main() -> None:
    keyring = load_signing_material()

    if READY_DELAY > 0:
        log_event(NAME, "INFO", "warmup start", delay_s=READY_DELAY)
        time.sleep(READY_DELAY)
        log_event(NAME, "INFO", "warmup complete")

    def redis_up() -> bool:
        try:
            with redis() as client:
                return client.ping()
        except OSError:
            return False

    if not wait_for(redis_up, timeout=10.0):
        log_event(NAME, "ERROR", "redis dependency unavailable", code="E_REDIS_UNAVAILABLE")
        raise SystemExit(2)

    limit = int(os.environ.get("TOKEN_RATE_LIMIT", "600"))
    window_s = float(os.environ.get("TOKEN_RATE_WINDOW_S", "60"))
    service = IdentityService(
        keyring,
        redis,
        signing_path=SIGNING_STORE,
        rate_limiter=SlidingWindowRateLimiter(limit=limit, window_s=window_s),
        default_ttl_s=TOKEN_TTL_S,
    )
    chatter = start_operational_chatter(NAME)

    def tick() -> None:
        error = service.reload_if_changed()
        if error is not None:
            if error.code == "E_KEY_POLICY_DRIFT":
                log_event(
                    NAME,
                    "ERROR",
                    f"signing key policy drift detected in {SIGNING_STORE}: {error.detail}; stopping signer",
                    code="E_KEY_POLICY_DRIFT",
                    path=str(SIGNING_STORE),
                )
            else:
                log_event(
                    NAME,
                    "ERROR",
                    f"signing key file {SIGNING_STORE} became unreadable: {error.detail}; stopping signer",
                    code="E_SIGNING_KEY_MISSING",
                    path=str(SIGNING_STORE),
                )
            chatter.stop()
            remove_live(BENCH_ROOT, NAME)
            os._exit(2)

    try:
        serve(
            NAME,
            PORT,
            service.route,
            tick=tick,
            tick_interval=0.3,
            root=BENCH_ROOT,
            metadata={"active_kid": keyring.active_kid},
        )
    finally:
        chatter.stop()


if __name__ == "__main__":
    main()
