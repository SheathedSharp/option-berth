#!/usr/bin/env python3
"""Identity: HMAC token mint and verify backed by Redis session hints."""
from __future__ import annotations

import hashlib
import hmac
import json
import os
import sys
import time
from datetime import datetime, timezone
from pathlib import Path
from typing import Any

BENCH_ROOT = Path(os.environ.get("BENCH_ROOT", str(Path(__file__).resolve().parents[2]))).resolve()
sys.path.insert(0, str(BENCH_ROOT / "packages"))

from py_kit.live import remove_live  # noqa: E402
from py_kit.logging import log_event  # noqa: E402
from py_kit.rediswire import RedisClient  # noqa: E402
from py_kit.service import Request, http_ok, serve, wait_for  # noqa: E402

NAME = "svc-identity"
PORT = int(os.environ["PORT"])
REDIS_HOST = os.environ.get("REDIS_HOST", "127.0.0.1")
REDIS_PORT = int(os.environ.get("REDIS_PORT", "6379"))
READY_DELAY = float(os.environ.get("READY_DELAY", "0"))
WATCH_FILE = os.environ.get("WATCH_FILE", "").strip()
FAULT_STRICT = os.environ.get("FAULT_STRICT", "0")
def _resolve_bench_path(env_name: str, default_rel: str) -> Path:
    raw = os.environ.get(env_name, "").strip()
    path = Path(raw) if raw else Path(default_rel)
    return path if path.is_absolute() else BENCH_ROOT / path


SIGNING_STORE = _resolve_bench_path("SIGNING_KEYS_FILE", "config/signing_keys.json")
FAULT_MARKER = _resolve_bench_path("FAULT_MARKER", ".runtime/auth_fault_fired")
AUTH_REPAIRED_STAMP = _resolve_bench_path("AUTH_REPAIRED_STAMP", "config/auth_repaired.stamp")

watch_state: dict[str, Any] = {"digest": None, "path": None}


def load_signing_material() -> tuple[str, list[dict[str, str]]]:
    try:
        raw = json.loads(SIGNING_STORE.read_text(encoding="utf-8"))
    except (OSError, json.JSONDecodeError):
        log_event(
            NAME,
            "ERROR",
            "signing key file config/signing_keys.json missing or unreadable",
            code="E_SIGNING_KEY_MISSING",
        )
        raise SystemExit(2)
    active = raw.get("active_kid")
    entries = raw.get("keys")
    if not isinstance(active, str) or not active or not isinstance(entries, list) or not entries:
        log_event(
            NAME,
            "ERROR",
            "signing key file config/signing_keys.json missing or unreadable",
            code="E_SIGNING_KEY_MISSING",
        )
        raise SystemExit(2)
    cleaned: list[dict[str, str]] = []
    for row in entries:
        if not isinstance(row, dict):
            continue
        kid = row.get("kid")
        material = row.get("material")
        if isinstance(kid, str) and kid and isinstance(material, str) and material:
            cleaned.append({"kid": kid, "material": material})
    if not cleaned or not any(row["kid"] == active for row in cleaned):
        log_event(
            NAME,
            "ERROR",
            "signing key file config/signing_keys.json missing or unreadable",
            code="E_SIGNING_KEY_MISSING",
        )
        raise SystemExit(2)
    return active, cleaned


def stamp_covers_fault() -> bool:
    if not FAULT_MARKER.is_file() or FAULT_STRICT != "1":
        return True
    if not AUTH_REPAIRED_STAMP.is_file():
        return False
    return AUTH_REPAIRED_STAMP.stat().st_mtime >= FAULT_MARKER.stat().st_mtime


def signing_digest(path: Path) -> str:
    return hashlib.sha256(path.read_bytes()).hexdigest()


def mint_token(sub: str, kid: str, material: str) -> str:
    body = f"{kid}.{sub}"
    sig = hmac.new(material.encode("utf-8"), body.encode("utf-8"), hashlib.sha256).hexdigest()
    return f"{body}.{sig}"


def verify_token(token: str, entries: list[dict[str, str]]) -> tuple[bool, str, str]:
    parts = token.split(".")
    if len(parts) != 3:
        return False, "", ""
    kid, sub, sig = parts
    for row in entries:
        if row["kid"] != kid:
            continue
        expected = hmac.new(
            row["material"].encode("utf-8"),
            f"{kid}.{sub}".encode("utf-8"),
            hashlib.sha256,
        ).hexdigest()
        if hmac.compare_digest(expected, sig):
            return True, kid, sub
    return False, "", ""


def redis() -> RedisClient:
    return RedisClient(REDIS_HOST, REDIS_PORT, timeout=1.5)


def tick(active_kid: str, entries: list[dict[str, str]]) -> None:
    watched = watch_state.get("path")
    if not isinstance(watched, Path) or not watched.is_file():
        return
    current = signing_digest(watched)
    if watch_state.get("digest") == current:
        return
    if AUTH_REPAIRED_STAMP.is_file():
        stamp_mtime = AUTH_REPAIRED_STAMP.stat().st_mtime
        watch_mtime = watched.stat().st_mtime
        if stamp_mtime > watch_mtime:
            watch_state["digest"] = current
            return
    fired_at = datetime.now(timezone.utc).isoformat(timespec="milliseconds").replace("+00:00", "Z")
    payload = {
        "fired_at": fired_at,
        "watch_file": str(watched.relative_to(BENCH_ROOT)) if watched.is_relative_to(BENCH_ROOT) else str(watched),
        "reason": "E_KEY_POLICY_DRIFT",
    }
    FAULT_MARKER.parent.mkdir(parents=True, exist_ok=True)
    temporary = FAULT_MARKER.with_suffix(FAULT_MARKER.suffix + ".tmp")
    temporary.write_text(json.dumps(payload, indent=2) + "\n", encoding="utf-8")
    os.replace(temporary, FAULT_MARKER)
    log_event(
        NAME,
        "ERROR",
        "watched order contract changed without active key rotation; invalidating token signer",
        code="E_KEY_POLICY_DRIFT",
    )
    remove_live(BENCH_ROOT, NAME)
    os._exit(1)


def route(request: Request, active_kid: str, entries: list[dict[str, str]]) -> tuple[int, Any]:
    if request.method == "GET" and request.path == "/health":
        try:
            with redis() as client:
                ok = client.ping()
        except OSError:
            ok = False
        if not ok:
            return 503, {"ok": False, "service": NAME}
        return 200, {
            "ok": True,
            "service": NAME,
            "active_kid": active_kid,
            "deps": {"redis": "ok"},
        }

    if request.method == "POST" and request.path == "/token":
        try:
            body = json.loads(request.body.decode("utf-8") or "{}")
        except json.JSONDecodeError:
            return 400, {"ok": False, "valid": False}
        sub = str(body.get("sub") or "").strip()
        if not sub:
            return 400, {"ok": False, "error": "sub is required"}
        material = next(row["material"] for row in entries if row["kid"] == active_kid)
        token = mint_token(sub, active_kid, material)
        try:
            with redis() as client:
                client.set(f"session:{sub}", active_kid, ex=300)
        except OSError:
            pass
        return 200, {"ok": True, "token": token, "kid": active_kid, "sub": sub}

    if request.method == "POST" and request.path == "/verify":
        try:
            body = json.loads(request.body.decode("utf-8") or "{}")
        except json.JSONDecodeError:
            return 401, {"ok": False, "valid": False}
        token = str(body.get("token") or "")
        valid, kid, sub = verify_token(token, entries)
        if not valid:
            return 401, {"ok": False, "valid": False}
        return 200, {"ok": True, "valid": True, "kid": kid, "sub": sub}

    return 404, {"ok": False, "service": NAME, "path": request.path}


def main() -> None:
    if FAULT_STRICT == "1" and FAULT_MARKER.is_file() and not stamp_covers_fault():
        log_event(
            NAME,
            "ERROR",
            "key rotation stamp missing after policy drift; rotate signing keys before restart",
            code="E_KEY_POLICY_DRIFT",
        )
        raise SystemExit(2)

    active_kid, entries = load_signing_material()

    if READY_DELAY > 0:
        log_event(NAME, "INFO", "warmup start", delay_s=READY_DELAY)
        time.sleep(READY_DELAY)
        log_event(NAME, "INFO", "warmup complete")

    if WATCH_FILE:
        watched = Path(WATCH_FILE)
        if not watched.is_absolute():
            watched = BENCH_ROOT / watched
        if watched.is_file():
            watch_state["path"] = watched
            watch_state["digest"] = signing_digest(watched)

    def redis_up() -> bool:
        try:
            with redis() as client:
                return client.ping()
        except OSError:
            return False

    if not wait_for(redis_up, timeout=10.0):
        log_event(NAME, "ERROR", "redis dependency unavailable", code="E_REDIS_UNAVAILABLE")
        raise SystemExit(2)

    def _route(req: Request) -> tuple[int, Any]:
        return route(req, active_kid, entries)

    def _tick() -> None:
        tick(active_kid, entries)

    serve(NAME, PORT, _route, tick=_tick, tick_interval=0.3, root=BENCH_ROOT)


if __name__ == "__main__":
    main()