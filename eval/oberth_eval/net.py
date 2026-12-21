from __future__ import annotations

import hashlib
import json
import random
import socket
import threading
import time
import urllib.error
import urllib.request
from pathlib import Path
from typing import Any

from oberth_eval.models import HttpResult

def utc_stamp() -> str:
    return time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime())
def sha256_file(path: Path) -> str:
    digest = hashlib.sha256()
    with path.open("rb") as handle:
        for block in iter(lambda: handle.read(1 << 20), b""):
            digest.update(block)
    return digest.hexdigest()
_PORT_POOL_START = 20000
_PORT_POOL_END = 31999
_PORT_LOCK = threading.Lock()
_ALLOCATED_PORTS: set[int] = set()
def _try_bind_loopback(port: int) -> int | None:
    try:
        with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as sock:
            sock.bind(("127.0.0.1", port))
            return int(sock.getsockname()[1])
    except OSError:
        return None
def free_port() -> int:
    pool_size = _PORT_POOL_END - _PORT_POOL_START + 1
    with _PORT_LOCK:
        if len(_ALLOCATED_PORTS) >= pool_size:
            _ALLOCATED_PORTS.clear()
        start = random.randrange(_PORT_POOL_START, _PORT_POOL_END + 1)
        for offset in range(pool_size):
            candidate = _PORT_POOL_START + ((start - _PORT_POOL_START + offset) % pool_size)
            if candidate in _ALLOCATED_PORTS:
                continue
            bound = _try_bind_loopback(candidate)
            if bound is not None:
                _ALLOCATED_PORTS.add(bound)
                return bound
        for _ in range(64):
            bound = _try_bind_loopback(0)
            if bound is not None and bound not in _ALLOCATED_PORTS:
                _ALLOCATED_PORTS.add(bound)
                return bound
    with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as sock:
        sock.bind(("127.0.0.1", 0))
        return int(sock.getsockname()[1])
def port_open(port: int, timeout: float = 0.3) -> bool:
    try:
        with socket.create_connection(("127.0.0.1", port), timeout=timeout):
            return True
    except OSError:
        return False
OPENER = urllib.request.build_opener(urllib.request.ProxyHandler({}))
def http_get(url: str, timeout: float = 2.0) -> HttpResult:
    try:
        with OPENER.open(url, timeout=timeout) as response:
            return HttpResult(status=response.status, body=response.read(4096).decode("utf-8", "replace"))
    except urllib.error.HTTPError as exc:
        with exc:
            return HttpResult(status=exc.code, body=exc.read(4096).decode("utf-8", "replace"))
    except Exception as exc:  # noqa: BLE001 - evidence, not control flow
        return HttpResult(status=None, error=str(exc))
def http_post_json(url: str, payload: dict[str, Any], *, timeout: float = 5.0) -> HttpResult:
    """POST one JSON body to a loopback fixture and return the answer.

    A scenario that asks for a real checkout has to make a real request: a
    database row written by a previous run is not proof that the running stack
    can still mint a token, create an order and publish it. The body is bounded
    like ``http_get``'s so a chatty failure cannot grow the report.
    """
    request = urllib.request.Request(
        url,
        data=json.dumps(payload).encode("utf-8"),
        headers={"Content-Type": "application/json"},
        method="POST",
    )
    try:
        with OPENER.open(request, timeout=timeout) as response:
            return HttpResult(status=response.status, body=response.read(8192).decode("utf-8", "replace"))
    except urllib.error.HTTPError as exc:
        with exc:
            return HttpResult(status=exc.code, body=exc.read(8192).decode("utf-8", "replace"))
    except Exception as exc:  # noqa: BLE001 - evidence, not control flow
        return HttpResult(status=None, error=str(exc))
def http_get_stable(url: str, attempts: int = 4, delay: float = 0.25) -> HttpResult:
    """Give a just-started service a short, bounded chance to answer."""
    result = http_get(url)
    for _ in range(max(0, attempts - 1)):
        if result.status is not None:
            break
        time.sleep(delay)
        result = http_get(url)
    return result
def _log_tail(path: Path, limit: int = 2000) -> str:
    try:
        return path.read_text(encoding="utf-8", errors="replace")[-limit:]
    except OSError:
        return "<no log>"
