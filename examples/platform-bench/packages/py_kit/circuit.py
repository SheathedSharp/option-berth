"""Circuit breaker and retry helpers shared by Python services."""
from __future__ import annotations

import random
import threading
import time
from collections.abc import Callable
from enum import Enum
from typing import Any, TypeVar

T = TypeVar("T")


class CircuitState(str, Enum):
    CLOSED = "closed"
    OPEN = "open"
    HALF_OPEN = "half_open"


class CircuitOpenError(RuntimeError):
    """Raised when a call is rejected because the breaker is open."""

    def __init__(self, name: str, retry_in_s: float = 0.0) -> None:
        self.name = name
        self.retry_in_s = max(retry_in_s, 0.0)
        super().__init__(f"circuit {name!r} is open (retry in {self.retry_in_s:.2f}s)")


class CircuitBreaker:
    """Thread-safe failure-threshold circuit breaker with a single half-open probe."""

    def __init__(
        self,
        name: str,
        failure_threshold: int = 5,
        recovery_timeout: float = 10.0,
        *,
        half_open_max_calls: int = 1,
        clock: Callable[[], float] = time.monotonic,
    ) -> None:
        self.name = name
        self.failure_threshold = max(1, int(failure_threshold))
        self.recovery_timeout = max(0.001, float(recovery_timeout))
        self.half_open_max_calls = max(1, int(half_open_max_calls))
        self._clock = clock
        self._lock = threading.Lock()
        self._state = CircuitState.CLOSED
        self._failures = 0
        self._opened_at = 0.0
        self._half_open_inflight = 0
        self._total_successes = 0
        self._total_failures = 0
        self._rejections = 0

    @property
    def state(self) -> CircuitState:
        with self._lock:
            self._advance_locked()
            return self._state

    def _advance_locked(self) -> None:
        if self._state is CircuitState.OPEN and self._clock() - self._opened_at >= self.recovery_timeout:
            self._state = CircuitState.HALF_OPEN
            self._half_open_inflight = 0

    def allow(self) -> bool:
        with self._lock:
            self._advance_locked()
            if self._state is CircuitState.CLOSED:
                return True
            if self._state is CircuitState.OPEN:
                self._rejections += 1
                return False
            if self._half_open_inflight < self.half_open_max_calls:
                self._half_open_inflight += 1
                return True
            self._rejections += 1
            return False

    def retry_in(self) -> float:
        with self._lock:
            self._advance_locked()
            if self._state is not CircuitState.OPEN:
                return 0.0
            return max(0.0, self.recovery_timeout - (self._clock() - self._opened_at))

    def record_success(self) -> None:
        with self._lock:
            self._total_successes += 1
            self._failures = 0
            self._state = CircuitState.CLOSED
            self._half_open_inflight = 0

    def record_failure(self) -> None:
        with self._lock:
            self._total_failures += 1
            if self._state is CircuitState.HALF_OPEN:
                self._trip_locked()
                return
            if self._state is CircuitState.OPEN:
                return
            self._failures += 1
            if self._failures >= self.failure_threshold:
                self._trip_locked()

    def _trip_locked(self) -> None:
        self._state = CircuitState.OPEN
        self._opened_at = self._clock()
        self._half_open_inflight = 0

    def trip(self) -> None:
        with self._lock:
            self._trip_locked()

    def reset(self) -> None:
        with self._lock:
            self._state = CircuitState.CLOSED
            self._failures = 0
            self._half_open_inflight = 0

    def call(self, fn: Callable[[], T]) -> T:
        if not self.allow():
            raise CircuitOpenError(self.name, self.retry_in())
        try:
            result = fn()
        except Exception:
            self.record_failure()
            raise
        self.record_success()
        return result

    def snapshot(self) -> dict[str, Any]:
        with self._lock:
            self._advance_locked()
            return {
                "name": self.name,
                "state": self._state.value,
                "failures": self._failures,
                "recovery_timeout_s": self.recovery_timeout,
                "successes": self._total_successes,
                "total_failures": self._total_failures,
                "rejections": self._rejections,
            }


def backoff_delay(
    attempt: int,
    *,
    base_delay: float = 0.05,
    max_delay: float = 2.0,
    jitter: float = 0.25,
    rng: random.Random | None = None,
) -> float:
    """Full-jitter exponential backoff for a zero-based attempt number."""
    if attempt < 0:
        attempt = 0
    delay = min(max_delay, base_delay * (2 ** attempt))
    if jitter <= 0:
        return delay
    rand = rng.random() if rng is not None else random.random()
    factor = 1.0 - jitter + 2.0 * jitter * rand
    return max(0.0, min(max_delay, delay * factor))


def retry_call(
    fn: Callable[[int], T],
    *,
    attempts: int = 3,
    base_delay: float = 0.05,
    max_delay: float = 2.0,
    retry_on: Callable[[Exception], bool] | None = None,
    sleep: Callable[[float], None] = time.sleep,
    rng: random.Random | None = None,
    breaker: CircuitBreaker | None = None,
) -> T:
    """Call ``fn(attempt)`` for attempt 1..attempts with exponential backoff.

    Attempt numbering passed to ``fn`` is one-based; backoff uses attempt-1.
    When a breaker is supplied, each physical attempt is recorded.
    """
    limit = max(1, int(attempts))
    last_error: Exception | None = None
    for attempt in range(1, limit + 1):
        if breaker is not None and not breaker.allow():
            raise CircuitOpenError(breaker.name, breaker.retry_in())
        try:
            result = fn(attempt)
        except Exception as error:  # noqa: BLE001 - classify through retry_on
            last_error = error
            if breaker is not None:
                breaker.record_failure()
            if retry_on is not None and not retry_on(error):
                raise
            if attempt == limit:
                raise
            sleep(backoff_delay(attempt - 1, base_delay=base_delay, max_delay=max_delay, rng=rng))
            continue
        if breaker is not None:
            breaker.record_success()
        return result
    assert last_error is not None
    raise last_error


def is_transient_error(error: Exception) -> bool:
    """Default retry predicate for socket/IO/HTTP 5xx style failures."""
    if isinstance(error, (OSError, TimeoutError, ConnectionError)):
        return True
    status = getattr(error, "status", None)
    if isinstance(status, int):
        return status in (429, 500, 502, 503, 504)
    return False
