"""Retrying JSON HTTP client with correlation headers and circuit breaker."""
from __future__ import annotations

import json
import time
import uuid
from dataclasses import dataclass
from typing import Any, Callable
from urllib.error import HTTPError
from urllib.parse import urljoin
from urllib.request import ProxyHandler, Request as URLRequest, build_opener

from py_kit.circuit import CircuitBreaker, CircuitOpenError, backoff_delay

OPENER = build_opener(ProxyHandler({}))


@dataclass
class Response:
    status: int
    body: Any
    attempts: int
    request_id: str

    @property
    def ok(self) -> bool:
        return 200 <= self.status < 300


class RetryingJsonClient:
    """Small JSON client for service-to-service calls.

    Each call carries an ``X-Request-Id`` header (generated when absent),
    retries transient failures with exponential backoff, and optionally
    records outcomes on a :class:`CircuitBreaker`.
    """

    def __init__(
        self,
        base_url: str,
        *,
        timeout: float = 2.0,
        max_attempts: int = 3,
        base_delay: float = 0.05,
        max_delay: float = 0.5,
        breaker: CircuitBreaker | None = None,
        default_headers: dict[str, str] | None = None,
        sleep: Callable[[float], None] = time.sleep,
        opener: Any = None,
    ) -> None:
        self.base_url = base_url.rstrip("/")
        self.timeout = timeout
        self.max_attempts = max(1, max_attempts)
        self.base_delay = base_delay
        self.max_delay = max_delay
        self.breaker = breaker
        self.default_headers = dict(default_headers or {})
        self._sleep = sleep
        self._opener = opener or OPENER

    def _url(self, path: str) -> str:
        if path.startswith("http://") or path.startswith("https://"):
            return path
        return self.base_url + "/" + path.lstrip("/")

    def request(
        self,
        method: str,
        path: str,
        *,
        payload: Any = None,
        headers: dict[str, str] | None = None,
        timeout: float | None = None,
        request_id: str | None = None,
    ) -> Response:
        rid = request_id or uuid.uuid4().hex[:16]
        merged = dict(self.default_headers)
        merged.update(headers or {})
        merged.setdefault("X-Request-Id", rid)
        merged.setdefault("Accept", "application/json")
        body: bytes | None = None
        if payload is not None:
            body = json.dumps(payload).encode("utf-8")
            merged.setdefault("Content-Type", "application/json")
        attempts = 0
        last_error: Exception | None = None
        status = 0
        parsed: Any = {}
        while attempts < self.max_attempts:
            if self.breaker is not None and not self.breaker.allow():
                raise CircuitOpenError(self.breaker.name, self.breaker.retry_in())
            attempts += 1
            request = URLRequest(
                self._url(path), data=body, method=method.upper(), headers=merged,
            )
            try:
                with self._opener.open(request, timeout=timeout or self.timeout) as response:
                    raw = response.read()
                    status = response.status
                    parsed = json.loads(raw) if raw else {}
            except HTTPError as error:
                raw = error.read()
                status = error.code
                try:
                    parsed = json.loads(raw) if raw else {}
                except json.JSONDecodeError:
                    parsed = {"error": raw.decode("utf-8", "replace")}
            except (OSError, TimeoutError, ConnectionError) as error:
                last_error = error
                status = 0
                parsed = {"error": f"{type(error).__name__}: {error}"}
                if self.breaker is not None:
                    self.breaker.record_failure()
                if attempts >= self.max_attempts:
                    raise
                self._sleep(backoff_delay(attempts - 1, base_delay=self.base_delay, max_delay=self.max_delay))
                continue
            if self.breaker is not None:
                if status >= 500:
                    self.breaker.record_failure()
                else:
                    self.breaker.record_success()
            if status >= 500 and attempts < self.max_attempts:
                self._sleep(backoff_delay(attempts - 1, base_delay=self.base_delay, max_delay=self.max_delay))
                continue
            return Response(status=status, body=parsed, attempts=attempts, request_id=rid)
        if last_error is not None:
            raise last_error
        return Response(status=status, body=parsed, attempts=attempts, request_id=rid)

    def get_json(self, path: str, **kwargs: Any) -> Response:
        return self.request("GET", path, **kwargs)

    def post_json(self, path: str, payload: Any, **kwargs: Any) -> Response:
        return self.request("POST", path, payload=payload, **kwargs)

    def health(self, **kwargs: Any) -> bool:
        try:
            response = self.get_json("/health", **kwargs)
        except Exception:  # noqa: BLE001
            return False
        return response.status == 200 and bool(response.body.get("ok"))
