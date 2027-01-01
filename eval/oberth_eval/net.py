from __future__ import annotations

from collections import Counter
from collections.abc import Iterable
from dataclasses import dataclass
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


class _NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, *args, **kwargs):
        # An unrelated server must never satisfy a local physical check.
        return None


OPENER = urllib.request.build_opener(urllib.request.ProxyHandler({}))
_GET_OPENER = urllib.request.build_opener(urllib.request.ProxyHandler({}), _NoRedirect())

def http_get(url: str, timeout: float = 2.0) -> HttpResult:
    try:
        with _GET_OPENER.open(url, timeout=timeout) as response:
            return HttpResult(status=response.status, body=response.read(4096).decode("utf-8", "replace"))
    except urllib.error.HTTPError as exc:
        with exc:
            try:
                body = exc.read(4096).decode("utf-8", "replace")
            except (OSError, ValueError) as error:
                return HttpResult(status=exc.code, error=str(error))
            return HttpResult(status=exc.code, body=body)
    except Exception as exc:  # noqa: BLE001 - evidence, not control flow
        return HttpResult(status=None, error=str(exc))


@dataclass
class HttpSurvey:
    routes: dict[int, str]
    attempts: dict[int, dict[str, list[int | None]]]

    def healthy(self, required: Iterable[str] = ()) -> bool:
        # A silent port can be a database. It cannot satisfy an HTTP requirement.
        # An explicit HTTP error on any detected web service fails the stack.
        if not self.routes or not Counter(required) <= Counter(self.routes.values()):
            return False
        return all(
            port in self.routes or all(codes == [None] for codes in replies.values())
            for port, replies in self.attempts.items()
        )


def survey_http(ports: Iterable[int], *, pinned: dict[int, str] | None = None) -> HttpSurvey:
    """Discover one route per HTTP listener or recheck exact port/path pairs."""
    routes: dict[int, str] = {}
    attempts: dict[int, dict[str, list[int | None]]] = {}
    for port in sorted(set(ports)):
        if pinned is not None and port not in pinned:
            continue
        attempts[port] = {}
        paths = (pinned[port],) if pinned is not None else ("/health", "/healthz", "/")
        for path in paths:
            status = http_get(f"http://127.0.0.1:{port}{path}", timeout=2.5).status
            attempts[port][path] = [status]
            if status is not None and 200 <= status < 300:
                routes[port] = path
            # Only a missing discovery route permits trying another path.
            if status != 404:
                break
    # A single successful request can race process exit. Recheck the same
    # endpoint, without rediscovering a different route on failure.
    if routes:
        time.sleep(0.25)
    for port, path in list(routes.items()):
        status = http_get(f"http://127.0.0.1:{port}{path}", timeout=2.5).status
        attempts[port][path].append(status)
        if status is None or not 200 <= status < 300:
            del routes[port]
    return HttpSurvey(routes, attempts)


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
