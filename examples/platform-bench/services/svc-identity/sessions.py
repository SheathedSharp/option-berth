"""Redis-backed session hints and in-process rate limiting for svc-identity."""
from __future__ import annotations

import threading
import time
from collections import deque
from typing import Any, Callable

from py_kit.rediswire import RedisError

SESSION_PREFIX = "session:"
SESSION_TTL_SECONDS = 300


class SessionStore:
    """Writes ``session:<sub>`` hints to Redis and tolerates Redis outages."""

    def __init__(
        self,
        redis_factory: Callable[[], Any],
        *,
        prefix: str = SESSION_PREFIX,
        default_ttl_s: int = SESSION_TTL_SECONDS,
    ) -> None:
        self._redis_factory = redis_factory
        self.prefix = prefix
        self.default_ttl_s = int(default_ttl_s)
        self._memory: dict[str, dict[str, Any]] = {}
        self._lock = threading.Lock()

    def key(self, sub: str) -> str:
        return f"{self.prefix}{sub}"

    def remember(self, sub: str, kid: str, *, ttl_s: int | None = None) -> bool:
        ttl = self.default_ttl_s if ttl_s is None else max(1, int(ttl_s))
        with self._lock:
            self._memory[sub] = {"kid": kid, "expires_at": time.time() + ttl, "ttl_s": ttl}
        try:
            with self._redis_factory() as client:
                return bool(client.set(self.key(sub), kid, ex=ttl))
        except (OSError, RedisError, ConnectionError):
            return False

    def lookup(self, sub: str) -> str | None:
        try:
            with self._redis_factory() as client:
                value = client.get(self.key(sub))
            if value is not None:
                return value
        except (OSError, RedisError, ConnectionError):
            pass
        with self._lock:
            entry = self._memory.get(sub)
            if entry is None:
                return None
            if time.time() > entry["expires_at"]:
                del self._memory[sub]
                return None
            return str(entry["kid"])

    def revoke(self, sub: str) -> int:
        with self._lock:
            self._memory.pop(sub, None)
        try:
            with self._redis_factory() as client:
                return int(client.delete(self.key(sub)) or 0)
        except (OSError, RedisError, ConnectionError):
            return 0

    def ping(self) -> bool:
        try:
            with self._redis_factory() as client:
                return bool(client.ping())
        except (OSError, RedisError, ConnectionError):
            return False

    def remember_many(self, entries: dict[str, str], *, ttl_s: int | None = None) -> int:
        stored = 0
        for sub, kid in entries.items():
            if self.remember(sub, kid, ttl_s=ttl_s):
                stored += 1
        return stored

    def local_sessions(self) -> dict[str, dict[str, Any]]:
        with self._lock:
            return {sub: dict(entry) for sub, entry in self._memory.items()}


class SlidingWindowRateLimiter:
    """Thread-safe sliding-window limiter for token mint calls."""

    def __init__(
        self,
        limit: int = 600,
        window_s: float = 60.0,
        *,
        clock: Callable[[], float] = time.monotonic,
    ) -> None:
        self.limit = max(1, int(limit))
        self.window_s = max(0.1, float(window_s))
        self._clock = clock
        self._lock = threading.Lock()
        self._buckets: dict[str, deque[float]] = {}
        self._rejections = 0

    def _prune(self, key: str, now: float) -> deque[float]:
        bucket = self._buckets.setdefault(key, deque())
        cutoff = now - self.window_s
        while bucket and bucket[0] <= cutoff:
            bucket.popleft()
        return bucket

    def allow(self, key: str) -> tuple[bool, float]:
        now = self._clock()
        with self._lock:
            bucket = self._prune(key, now)
            if len(bucket) >= self.limit:
                self._rejections += 1
                retry_after = max(0.0, bucket[0] + self.window_s - now)
                return False, retry_after
            bucket.append(now)
            return True, 0.0

    def remaining(self, key: str) -> int:
        now = self._clock()
        with self._lock:
            bucket = self._prune(key, now)
            return max(0, self.limit - len(bucket))

    def reset(self, key: str | None = None) -> None:
        with self._lock:
            if key is None:
                self._buckets.clear()
            else:
                self._buckets.pop(key, None)

    def snapshot(self) -> dict[str, Any]:
        with self._lock:
            return {
                "limit": self.limit,
                "window_s": self.window_s,
                "tracked_keys": len(self._buckets),
                "rejections": self._rejections,
            }
