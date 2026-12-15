"""HTTP handlers for svc-catalog."""
from __future__ import annotations

import json
import time
from typing import Any, Callable

from py_kit.logging import log_event
from py_kit.metrics import MetricsRegistry
from py_kit.pgwire import PgError
from py_kit.service import Request, http_ok

from .cache import CatalogCache
from .flags import FeatureFlags
from .repository import CatalogItem, PgCatalogRepository

NAME = "svc-catalog"


def _parse_bool(value: str) -> bool:
    return value.strip().lower() in ("1", "true", "yes", "on")


class CatalogService:
    """Routes catalog requests to the repository and cache."""

    def __init__(
        self,
        repository: PgCatalogRepository,
        cache: CatalogCache,
        flags: FeatureFlags,
        *,
        identity_url: str = "",
        http_ok_fn: Callable[[str], tuple[bool, str]] = http_ok,
        clock: Callable[[], float] = time.monotonic,
    ) -> None:
        self.repository = repository
        self.cache = cache
        self.flags = flags
        self.identity_url = identity_url.rstrip("/")
        self._http_ok = http_ok_fn
        self._clock = clock
        self._started_at = clock()
        self.metrics = MetricsRegistry(NAME)

    def health(self) -> tuple[int, dict[str, Any]]:
        if not self.repository.ping():
            return 503, {"ok": False, "service": NAME}
        if not self.cache.ping():
            return 503, {"ok": False, "service": NAME}
        identity_ok, _ = self._http_ok(f"{self.identity_url}/health")
        if not identity_ok:
            return 503, {"ok": False, "service": NAME}
        return 200, {"ok": True, "service": NAME}

    def list_items(self) -> tuple[int, dict[str, Any]]:
        self.metrics.increment("items_requests")
        try:
            items, source = self.cache.get_or_load(
                self.repository.list_items,
                ttl=self.flags.cache_ttl,
                serializer=lambda item: item.as_dict(),
            )
        except (OSError, PgError, json.JSONDecodeError) as error:
            self.metrics.increment("items_errors")
            log_event(NAME, "WARN", "catalog_items_query_failed", error=str(error))
            return 503, {"ok": False, "service": NAME}
        self.metrics.increment(f"items_{source}")
        return 200, {"ok": True, "items": items, "flags": self.flags.as_dict()}

    def get_item(self, sku: str) -> tuple[int, dict[str, Any]]:
        self.metrics.increment("item_requests")
        try:
            item = self.repository.get_item(sku)
        except (OSError, PgError) as error:
            self.metrics.increment("item_errors")
            log_event(NAME, "WARN", "catalog_item_query_failed", sku=sku, error=str(error))
            return 503, {"ok": False, "service": NAME}
        if item is None:
            return 404, {"ok": False, "service": NAME}
        return 200, {"ok": True, "item": item.as_dict()}

    def search(self, request: Request) -> tuple[int, dict[str, Any]]:
        query = (request.query.get("q") or [""])[0]
        category = (request.query.get("category") or [""])[0]
        sort = (request.query.get("sort") or ["sku"])[0]
        limit_raw = (request.query.get("limit") or ["50"])[0]
        try:
            limit = int(limit_raw)
        except ValueError:
            limit = 50
        try:
            items = self.repository.search(query, category=category, sort=sort, limit=limit)
        except (OSError, PgError) as error:
            log_event(NAME, "WARN", "catalog_search_failed", error=str(error))
            return 503, {"ok": False, "service": NAME}
        return 200, {"ok": True, "items": [item.as_dict() for item in items], "query": query}

    def facets(self) -> tuple[int, dict[str, Any]]:
        try:
            facets = self.repository.facets()
        except (OSError, PgError) as error:
            log_event(NAME, "WARN", "catalog_facets_failed", error=str(error))
            return 503, {"ok": False, "service": NAME}
        return 200, {"ok": True, "facets": facets}

    def flags_view(self) -> tuple[int, dict[str, Any]]:
        return 200, {"ok": True, "flags": self.flags.as_dict()}

    def metrics_payload(self) -> tuple[int, dict[str, Any]]:
        return 200, {
            "ok": True,
            "service": NAME,
            "uptime_s": round(self._clock() - self._started_at, 3),
            "cache": self.cache.stats(),
            "flags": self.flags.as_dict(),
            "metrics": self.metrics.snapshot(),
        }

    def route(self, request: Request) -> tuple[int, Any]:
        self.metrics.increment("requests")
        if request.method == "GET" and request.path == "/health":
            return self.health()
        if request.method == "GET" and request.path == "/items":
            return self.list_items()
        if request.method == "GET" and request.path == "/items/search":
            return self.search(request)
        if request.method == "GET" and request.path.startswith("/items/"):
            sku = request.path.split("/", 2)[-1]
            return self.get_item(sku)
        if request.method == "GET" and request.path == "/facets":
            return self.facets()
        if request.method == "GET" and request.path == "/flags":
            return self.flags_view()
        if request.method == "GET" and request.path == "/metrics":
            return self.metrics_payload()
        if request.method == "POST" and request.path == "/cache/invalidate":
            removed = self.cache.invalidate()
            return 200, {"ok": True, "removed": removed}
        return 404, {"ok": False, "service": NAME, "path": request.path}


def item_payload(item: CatalogItem) -> dict[str, Any]:
    return item.as_dict()
