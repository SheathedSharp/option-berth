"""Redis read-through cache for catalog responses."""
from __future__ import annotations

import json
import threading
from collections.abc import Callable
from typing import Any

from py_kit.rediswire import RedisError

CACHE_KEY = "catalog:items"
DEFAULT_TTL_SECONDS = 30


class CatalogCache:
    """Best-effort JSON list cache in Redis with hit/miss diagnostics.

    Redis errors never fail a catalog read: callers fall through to the
    repository and the cache records the error for /metrics.
    """

    def __init__(
        self,
        redis_factory: Callable[[], Any],
        *,
        key: str = CACHE_KEY,
        default_ttl: int = DEFAULT_TTL_SECONDS,
    ) -> None:
        self._redis_factory = redis_factory
        self.key = key
        self.default_ttl = int(default_ttl)
        self._lock = threading.Lock()
        self.hits = 0
        self.misses = 0
        self.sets = 0
        self.errors = 0
        self.invalidations = 0

    def get(self) -> list[dict[str, Any]] | None:
        try:
            with self._redis_factory() as client:
                raw = client.get(self.key)
        except (OSError, RedisError, ConnectionError):
            self._bump("errors")
            return None
        if not raw:
            self._bump("misses")
            return None
        try:
            decoded = json.loads(raw)
        except (TypeError, json.JSONDecodeError):
            self._bump("errors")
            return None
        if not isinstance(decoded, list):
            self._bump("errors")
            return None
        self._bump("hits")
        return decoded

    def set(self, items: list[dict[str, Any]], *, ttl: int | None = None) -> bool:
        effective_ttl = self.default_ttl if ttl is None else max(1, int(ttl))
        try:
            payload = json.dumps(items)
        except (TypeError, ValueError):
            self._bump("errors")
            return False
        try:
            with self._redis_factory() as client:
                stored = client.set(self.key, payload, ex=effective_ttl)
        except (OSError, RedisError, ConnectionError):
            self._bump("errors")
            return False
        if stored:
            self._bump("sets")
        return bool(stored)

    def invalidate(self) -> int:
        try:
            with self._redis_factory() as client:
                removed = int(client.delete(self.key) or 0)
        except (OSError, RedisError, ConnectionError):
            self._bump("errors")
            return 0
        self._bump("invalidations")
        return removed

    def ping(self) -> bool:
        try:
            with self._redis_factory() as client:
                return bool(client.ping())
        except (OSError, RedisError, ConnectionError):
            self._bump("errors")
            return False

    def get_or_load(
        self,
        loader: Callable[[], list[Any]],
        *,
        ttl: int | None = None,
        serializer: Callable[[Any], dict[str, Any]] | None = None,
    ) -> tuple[list[dict[str, Any]], str]:
        cached = self.get()
        if cached is not None:
            return cached, "cache"
        loaded = loader()
        if serializer is not None:
            serialized = [serializer(item) for item in loaded]
        else:
            serialized = [
                item.as_dict() if hasattr(item, "as_dict") else dict(item) for item in loaded
            ]
        self.set(serialized, ttl=ttl)
        return serialized, "origin"

    def stats(self) -> dict[str, int]:
        with self._lock:
            return {
                "hits": self.hits,
                "misses": self.misses,
                "sets": self.sets,
                "errors": self.errors,
                "invalidations": self.invalidations,
                "default_ttl_s": self.default_ttl,
            }

    def _bump(self, field_name: str) -> None:
        with self._lock:
            setattr(self, field_name, getattr(self, field_name) + 1)
