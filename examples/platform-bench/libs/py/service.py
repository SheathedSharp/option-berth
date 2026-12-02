"""Shared HTTP and lifecycle plumbing for the Python services.

Every service in this benchmark answers JSON on `127.0.0.1`, reports its own
health with the health of what it depends on, and stops on SIGTERM without a
background thread. The single-threaded select loop below is what makes that
true: `handle_request()` returns at least every `tick_interval` seconds, so a
periodic check (a watched file, a crash trigger, a heartbeat) runs in the same
thread that serves requests.
"""
from __future__ import annotations

import json
import signal
import socket
import sys
import time
from collections.abc import Callable
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from typing import Any, NamedTuple
from urllib.error import HTTPError
from urllib.parse import parse_qs, urlsplit
from urllib.request import ProxyHandler, Request as URLRequest, build_opener

OPENER = build_opener(ProxyHandler({}))


class Request(NamedTuple):
    method: str
    path: str
    query: dict[str, list[str]]
    body: bytes


def log(message: str) -> None:
    """One line to stdout for this service's log."""
    print(message, flush=True)


def log_error(message: str) -> None:
    print(message, file=sys.stderr, flush=True)


def http_json(
    url: str,
    timeout: float = 2.0,
    method: str = "GET",
    payload: Any = None,
    headers: dict[str, str] | None = None,
) -> tuple[int, Any]:
    """(status, decoded body) for a JSON call.

    A 5xx answer is a result, not an exception: health checks need to report
    which dependency said no. A transport failure raises, and the caller names
    the dependency.
    """
    body = None
    merged = dict(headers or {})
    if payload is not None:
        body = json.dumps(payload).encode("utf-8")
        merged.setdefault("Content-Type", "application/json")
    request = URLRequest(url, data=body, method=method, headers=merged)
    try:
        with OPENER.open(request, timeout=timeout) as response:
            raw = response.read()
            return response.status, (json.loads(raw) if raw else {})
    except HTTPError as error:
        raw = error.read()
        try:
            return error.code, (json.loads(raw) if raw else {})
        except json.JSONDecodeError:
            return error.code, {"error": raw.decode("utf-8", "replace")}


def http_ok(url: str, timeout: float = 2.0) -> tuple[bool, str]:
    """(healthy, detail) for a dependency's `/health` endpoint."""
    try:
        status, body = http_json(url, timeout=timeout)
    except Exception as error:  # noqa: BLE001 - the failure itself is the report
        return False, f"{type(error).__name__}: {error}"
    return status == 200 and bool(body.get("ok")), f"status {status}"


def tcp_open(host: str, port: int, timeout: float = 0.5) -> bool:
    try:
        with socket.create_connection((host, int(port)), timeout=timeout):
            return True
    except (OSError, ValueError):
        return False


def wait_for(check: Callable[[], bool], timeout: float, interval: float = 0.2) -> bool:
    """Poll a startup condition without hiding why it is still false."""
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        if check():
            return True
        time.sleep(interval)
    return bool(check())


class _Handler(BaseHTTPRequestHandler):
    server_version = "platform-bench"

    def do_GET(self) -> None:  # noqa: N802 - BaseHTTPRequestHandler's spelling
        self._dispatch("GET")

    def do_POST(self) -> None:  # noqa: N802 - BaseHTTPRequestHandler's spelling
        self._dispatch("POST")

    def _dispatch(self, method: str) -> None:
        parsed = urlsplit(self.path)
        length = int(self.headers.get("Content-Length") or 0)
        body = self.rfile.read(length) if length else b""
        request = Request(method, parsed.path, parse_qs(parsed.query), body)
        try:
            code, payload = self.server.route(request)  # type: ignore[attr-defined]
        except Exception as error:  # noqa: BLE001 - one request must not kill the loop
            log_error(f"{self.server.service_name}: {method} {parsed.path} failed: "
                      f"{type(error).__name__}: {error}")
            code, payload = 500, {"ok": False, "error": f"{type(error).__name__}: {error}"}
        data = json.dumps(payload).encode("utf-8")
        self.send_response(code)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)
        log(f"{method} {parsed.path} -> {code}")

    def log_message(self, fmt: str, *args: object) -> None:
        # The dispatch above already logs one line per request; the base class
        # would add its own stderr line for the same request.
        pass


def serve(
    name: str,
    port: int,
    route: Callable[[Request], tuple[int, Any]],
    tick: Callable[[], None] | None = None,
    tick_interval: float = 0.5,
) -> None:
    """Serve until SIGTERM or SIGINT, running ``tick`` between requests."""
    server = ThreadingHTTPServer(("127.0.0.1", int(port)), _Handler)
    server.route = route  # type: ignore[attr-defined]
    server.service_name = name  # type: ignore[attr-defined]
    server.timeout = tick_interval
    stopping = {"requested": False}

    def _stop(signum: int, frame: object) -> None:
        stopping["requested"] = True

    signal.signal(signal.SIGTERM, _stop)
    signal.signal(signal.SIGINT, _stop)
    log(f"{name} listening on 127.0.0.1:{port}")
    last_tick = 0.0
    try:
        while not stopping["requested"]:
            server.handle_request()
            now = time.monotonic()
            if tick is not None and now - last_tick >= tick_interval:
                last_tick = now
                tick()
    finally:
        server.server_close()
    log(f"{name} stopped")
