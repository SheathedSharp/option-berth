"""Shared HTTP and lifecycle plumbing for the Python services."""
from __future__ import annotations

import json
import signal
import socket
import time
from collections.abc import Callable
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
from typing import Any, NamedTuple
from urllib.error import HTTPError
from urllib.parse import parse_qs, urlsplit
from urllib.request import ProxyHandler, Request as URLRequest, build_opener

from py_kit.live import remove_live, write_live
from py_kit.logging import log_event

OPENER = build_opener(ProxyHandler({}))


class Request(NamedTuple):
    method: str
    path: str
    query: dict[str, list[str]]
    body: bytes
    headers: dict[str, str]


def http_json(
    url: str,
    timeout: float = 2.0,
    method: str = "GET",
    payload: Any = None,
    headers: dict[str, str] | None = None,
) -> tuple[int, Any]:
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
    try:
        status, body = http_json(url, timeout=timeout)
    except Exception as error:  # noqa: BLE001
        return False, f"{type(error).__name__}: {error}"
    return status == 200 and bool(body.get("ok")), f"status {status}"


def tcp_open(host: str, port: int, timeout: float = 0.5) -> bool:
    try:
        with socket.create_connection((host, int(port)), timeout=timeout):
            return True
    except (OSError, ValueError):
        return False


def wait_for(check: Callable[[], bool], timeout: float, interval: float = 0.2) -> bool:
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        if check():
            return True
        time.sleep(interval)
    return bool(check())


class _Handler(BaseHTTPRequestHandler):
    server_version = "platform-bench"

    def do_GET(self) -> None:  # noqa: N802
        self._dispatch("GET")

    def do_POST(self) -> None:  # noqa: N802
        self._dispatch("POST")

    def _dispatch(self, method: str) -> None:
        parsed = urlsplit(self.path)
        length = int(self.headers.get("Content-Length") or 0)
        body = self.rfile.read(length) if length else b""
        headers = {
            key: value
            for key, value in self.headers.items()
            if key.lower() in ("x-request-id", "content-type", "authorization")
        }
        request = Request(method, parsed.path, parse_qs(parsed.query), body, headers)
        try:
            code, payload = self.server.route(request)  # type: ignore[attr-defined]
        except Exception as error:  # noqa: BLE001
            log_event(
                self.server.service_name,  # type: ignore[attr-defined]
                "ERROR",
                f"{method} {parsed.path} failed",
                error_type=type(error).__name__,
                error=str(error),
            )
            code, payload = 500, {"ok": False, "error": f"{type(error).__name__}: {error}"}
        data = json.dumps(payload).encode("utf-8")
        request_id = headers.get("X-Request-Id") or headers.get("x-request-id")
        self.send_response(code)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(data)))
        if request_id:
            self.send_header("X-Request-Id", request_id)
        self.end_headers()
        self.wfile.write(data)
        log_event(
            self.server.service_name,  # type: ignore[attr-defined]
            "INFO",
            "http_request",
            method=method,
            path=parsed.path,
            status=code,
            request_id=request_id,
        )

    def log_message(self, fmt: str, *args: object) -> None:
        pass


def serve(
    name: str,
    port: int,
    route: Callable[[Request], tuple[int, Any]],
    tick: Callable[[], None] | None = None,
    tick_interval: float = 0.5,
    root: Path | None = None,
    metadata: dict[str, Any] | None = None,
) -> None:
    """Serve until SIGTERM or SIGINT, running ``tick`` between requests."""
    bench_root = root or Path.cwd()
    server = ThreadingHTTPServer(("127.0.0.1", int(port)), _Handler)
    server.route = route  # type: ignore[attr-defined]
    server.service_name = name  # type: ignore[attr-defined]
    server.timeout = tick_interval
    stopping = {"requested": False}

    def _stop(signum: int, frame: object) -> None:
        stopping["requested"] = True

    signal.signal(signal.SIGTERM, _stop)
    signal.signal(signal.SIGINT, _stop)
    log_event(name, "INFO", "listening", host="127.0.0.1", port=int(port))
    write_live(bench_root, name, port=int(port), metadata=metadata)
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
        remove_live(bench_root, name)
        log_event(name, "INFO", "stopped")