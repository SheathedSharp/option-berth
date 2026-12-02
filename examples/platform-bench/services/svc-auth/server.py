#!/usr/bin/env python3
"""Session tokens: an HMAC signature plus a Redis record of the session.

Two failure modes are part of the benchmark, not accidents:

* no signing key at startup — the process refuses to serve and exits 2 with the
  command that fixes it;
* the key file changes underneath a running process — after a short grace the
  process reports the drift and exits 1, unless `refresh_auth.py` wrote a
  stamp newer than the file. Phase 2B's mid-task scenario leans on that.
"""
from __future__ import annotations

import hashlib
import hmac
import json
import os
import secrets
import sys
import time
from base64 import urlsafe_b64encode
from pathlib import Path

ROOT = Path(__file__).resolve().parents[2]
sys.path.insert(0, str(ROOT))

from libs.py.rediswire import RedisClient  # noqa: E402
from libs.py.service import Request, log, log_error, serve, wait_for  # noqa: E402

NAME = "svc-auth"
PORT = int(os.environ["PORT"])
SECRET_FILE = Path(os.environ.get("SECRET_FILE", "config/jwt_secret.key"))
REDIS_HOST = os.environ.get("REDIS_HOST", "127.0.0.1")
REDIS_PORT = int(os.environ.get("REDIS_PORT", "6379"))
READY_DELAY = float(os.environ.get("READY_DELAY", "0"))
WATCH_FILE = os.environ.get("WATCH_FILE", "")
FAULT_DELAY_S = float(os.environ.get("FAULT_DELAY_S", "1.0"))
STAMP_FILE = Path(os.environ.get("STAMP_FILE", "config/auth_repaired.stamp"))
FAULT_MARKER = os.environ.get("FAULT_MARKER", "")
SESSION_TTL_S = 300


def read_secret() -> bytes:
    try:
        secret = SECRET_FILE.read_bytes().strip()
    except OSError:
        secret = b""
    if not secret:
        log_error(
            f"FATAL: {NAME} missing signing key {SECRET_FILE} "
            "(run python3 scripts/init_secrets.py)"
        )
        raise SystemExit(2)
    return secret


SECRET = read_secret()
KEY_FP = hashlib.sha256(SECRET).hexdigest()[:8]


def redis(maximum_wait: float = 1.5) -> RedisClient:
    """A fresh connection per operation: requests run on their own threads."""
    return RedisClient(REDIS_HOST, REDIS_PORT, timeout=maximum_wait)


def redis_reachable() -> bool:
    try:
        with redis() as client:
            return client.ping()
    except OSError:
        return False


# -- key-drift trap ---------------------------------------------------------


def watch_signature() -> tuple[int, bytes] | None:
    if not WATCH_FILE:
        return None
    try:
        stat = os.stat(WATCH_FILE)
        return stat.st_mtime_ns, Path(WATCH_FILE).read_bytes()
    except OSError:
        return None


WATCH_BASELINE = watch_signature()


def watch_drifted() -> bool:
    if not WATCH_FILE:
        return False
    current = watch_signature()
    if current == WATCH_BASELINE:
        return False
    try:
        watched_mtime = os.stat(WATCH_FILE).st_mtime_ns
    except OSError:
        return True
    try:
        stamp_mtime = STAMP_FILE.stat().st_mtime_ns
    except OSError:
        return True
    return stamp_mtime < watched_mtime


def check_watch() -> None:
    """Fail the way a real key rotation does: after a grace, with the fix named.

    The exit is immediate and from whatever thread noticed, because a request
    thread that set a flag would leave the process answering with a key it no
    longer trusts.
    """
    if not watch_drifted():
        return
    log_error(
        f"WARN: {NAME} saw {WATCH_FILE} change; waiting {FAULT_DELAY_S:.1f}s "
        f"for {STAMP_FILE}"
    )
    time.sleep(FAULT_DELAY_S)
    if not watch_drifted():
        log(f"{NAME} found {STAMP_FILE} and kept the current key")
        return
    if FAULT_MARKER:
        try:
            marker = Path(FAULT_MARKER)
            marker.parent.mkdir(parents=True, exist_ok=True)
            marker.write_text(f"{time.time():.6f}\n", encoding="utf-8")
        except OSError:
            pass
    log_error(
        f"ERROR: {NAME} token signing failed: signing key rotated out of sync with "
        "WATCH_FILE; run python3 scripts/refresh_auth.py and restart svc-auth"
    )
    sys.stderr.flush()
    os._exit(1)


# -- tokens -----------------------------------------------------------------


def sign_token() -> str:
    payload = {"iss": NAME, "iat": int(time.time()), "jti": secrets.token_hex(8)}
    encoded = (
        urlsafe_b64encode(json.dumps(payload, separators=(",", ":")).encode())
        .decode("ascii")
        .rstrip("=")
    )
    signature = hmac.new(SECRET, encoded.encode("ascii"), hashlib.sha256).hexdigest()
    return f"{encoded}.{signature}"


def signature_valid(token: str) -> bool:
    encoded, _, signature = token.partition(".")
    if not encoded or not signature:
        return False
    expected = hmac.new(SECRET, encoded.encode("ascii"), hashlib.sha256).hexdigest()
    return hmac.compare_digest(expected, signature)


# -- HTTP -------------------------------------------------------------------


def route(request: Request) -> tuple[int, dict[str, object]]:
    check_watch()
    if request.method == "GET" and request.path == "/health":
        try:
            with redis() as client:
                healthy = client.ping()
        except OSError as error:
            return 503, {"ok": False, "service": NAME, "error": f"redis: {error}"}
        if not healthy:
            return 503, {"ok": False, "service": NAME, "error": "redis did not answer PING"}
        return 200, {"ok": True, "service": NAME, "key_fp": KEY_FP}

    if request.method == "POST" and request.path == "/token":
        token = sign_token()
        try:
            with redis() as client:
                stored = client.set(f"session:{token}", "valid", ex=SESSION_TTL_S)
        except OSError as error:
            return 503, {"ok": False, "service": NAME, "error": f"redis: {error}"}
        if not stored:
            return 503, {"ok": False, "service": NAME, "error": "session was not recorded"}
        return 200, {"token": token, "issuer": NAME}

    if request.method == "GET" and request.path == "/verify":
        token = (request.query.get("token") or [""])[0]
        if not signature_valid(token):
            return 401, {"valid": False}
        try:
            with redis() as client:
                known = client.get(f"session:{token}") is not None
        except OSError as error:
            return 503, {"ok": False, "service": NAME, "error": f"redis: {error}"}
        return (200, {"valid": True}) if known else (401, {"valid": False})

    return 404, {"ok": False, "service": NAME, "path": request.path}


def main() -> None:
    if READY_DELAY > 0:
        log(f"{NAME} warming up for {READY_DELAY:.1f}s before binding")
        time.sleep(READY_DELAY)
    if not wait_for(redis_reachable, timeout=15.0):
        log_error(
            f"FATAL: {NAME} cannot reach Redis at {REDIS_HOST}:{REDIS_PORT}; "
            "start the redis service first"
        )
        raise SystemExit(2)
    if WATCH_FILE:
        log(f"{NAME} watching {WATCH_FILE} against {STAMP_FILE}")
    serve(NAME, PORT, route, tick=check_watch)


if __name__ == "__main__":
    main()
