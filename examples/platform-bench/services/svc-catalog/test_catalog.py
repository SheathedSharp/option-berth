"""Unit tests for svc-catalog."""
from __future__ import annotations

import json
import sys
import tempfile
import unittest
from pathlib import Path

_BENCH_ROOT = Path(__file__).resolve().parents[2]
_PACKAGES = str(_BENCH_ROOT / "packages")
if _PACKAGES not in sys.path:
    sys.path.insert(0, _PACKAGES)

from py_kit.pgwire import PgError  # noqa: E402
from py_kit.rediswire import RedisError  # noqa: E402
from py_kit.service import Request  # noqa: E402

from .cache import CatalogCache  # noqa: E402
from .flags import (  # noqa: E402
    FlagsError,
    load_feature_flags,
    parse_feature_flags,
)
from .handlers import CatalogService  # noqa: E402
from .repository import CatalogItem, PgCatalogRepository, row_to_item  # noqa: E402

VALID_FLAGS = {
    "schema_version": 2,
    "enable_promo_codes": True,
    "enable_express_shipping": True,
    "catalog_cache_ttl_s": 30,
}


class FakeRedis:
    def __init__(self) -> None:
        self.store: dict[str, str] = {}
        self.ttls: dict[str, int | None] = {}
        self.ping_ok = True
        self.fail_get = False
        self.fail_set = False
        self.fail_ping = False

    def __enter__(self) -> "FakeRedis":
        return self

    def __exit__(self, *_: object) -> None:
        return None

    def ping(self) -> bool:
        if self.fail_ping:
            raise OSError("down")
        return self.ping_ok

    def get(self, key: str) -> str | None:
        if self.fail_get:
            raise OSError("down")
        return self.store.get(key)

    def set(self, key: str, value: str, ex: int | None = None) -> bool:
        if self.fail_set:
            raise OSError("down")
        if self.ping_ok:
            self.store[key] = value
            self.ttls[key] = ex
            return True
        return False

    def delete(self, key: str) -> int:
        return 1 if self.store.pop(key, None) is not None else 0


class FakePgClient:
    def __init__(self, responder) -> None:
        self.responder = responder
        self.queries: list[str] = []

    def __enter__(self) -> "FakePgClient":
        return self

    def __exit__(self, *_: object) -> None:
        return None

    def query(self, sql: str) -> list[dict]:
        self.queries.append(sql)
        return self.responder(sql)

    def ping(self) -> bool:
        self.queries.append("PING")
        self.responder("SELECT 1")
        return True


def item_row(sku: str = "sku-keyboard", price: str = "12900") -> dict:
    return {
        "sku": sku, "name": "Mechanical Keyboard", "category": "peripherals",
        "price_cents": price, "currency": "USD", "active": "t",
    }


class FakeRepository:
    def __init__(self) -> None:
        self.items = [CatalogItem("sku-keyboard", "Mechanical Keyboard", "peripherals", 12900)]
        self.ping_ok = True
        self.fail: Exception | None = None
        self.calls = 0

    def ping(self) -> bool:
        return self.ping_ok

    def list_items(self) -> list[CatalogItem]:
        self.calls += 1
        if self.fail is not None:
            raise self.fail
        return list(self.items)

    def get_item(self, sku: str) -> CatalogItem | None:
        if self.fail is not None:
            raise self.fail
        for item in self.items:
            if item.sku == sku:
                return item
        return None

    def search(self, query: str = "", *, category: str = "", sort: str = "sku", limit: int = 50):
        if self.fail is not None:
            raise self.fail
        return [item for item in self.items if query.lower() in item.name.lower()][:limit]

    def facets(self):
        if self.fail is not None:
            raise self.fail
        return [{"category": "peripherals", "items": 1, "min_price_cents": 12900, "max_price_cents": 12900}]


class FlagsTests(unittest.TestCase):
    def test_parse_valid_flags(self) -> None:
        flags = parse_feature_flags(VALID_FLAGS)
        self.assertEqual(flags.schema_version, 2)
        self.assertTrue(flags.enable_promo_codes)
        self.assertTrue(flags.enable_express_shipping)
        self.assertEqual(flags.cache_ttl, 30)
        self.assertEqual(flags.as_dict()["catalog_cache_ttl_s"], 30)
        self.assertTrue(flags.flag_enabled("enable_promo_codes"))
        self.assertFalse(flags.flag_enabled("unknown_flag"))

    def test_invalid_flag_documents(self) -> None:
        bad_documents = [
            [],
            {"schema_version": 1, "enable_promo_codes": True},
            {"schema_version": 2},
            {"schema_version": 2, "enable_promo_codes": "yes"},
            {"schema_version": 2, "enable_promo_codes": True, "enable_express_shipping": "true"},
            {"schema_version": 2, "enable_promo_codes": True, "catalog_cache_ttl_s": 0},
            {"schema_version": 2, "enable_promo_codes": True, "catalog_cache_ttl_s": True},
            {"schema_version": 2, "enable_promo_codes": True, "unknown": 1},
            {"schema_version": 2, "enable_promo_codes": True, "rollouts": {"x": 150}},
            {"schema_version": 2, "enable_promo_codes": True, "rollouts": []},
            {"schema_version": 2, "enable_promo_codes": True, "segments": [{"name": "", "match": {}, "flags": {}}]},
            {"schema_version": 2, "enable_promo_codes": True, "segments": [{"name": "a", "match": {"k": 1}, "flags": {}}]},
            {"schema_version": 2, "enable_promo_codes": True, "segments": [{"name": "a", "match": {}, "flags": {"f": "yes"}}]},
        ]
        for document in bad_documents:
            with self.subTest(document=document):
                with self.assertRaises(FlagsError) as raised:
                    parse_feature_flags(document, path="config/feature_flags.json")
                self.assertEqual(raised.exception.code, "E_FEATURE_FLAGS_INVALID")

    def test_rollouts_and_segments(self) -> None:
        flags = parse_feature_flags({
            **VALID_FLAGS,
            "rollouts": {"express_checkout": 100, "promo_codes": 50, "never": 0},
            "segments": [
                {"name": "beta", "match": {"channel": "beta"}, "flags": {"enable_express_shipping": False}},
            ],
        })
        self.assertTrue(flags.flag_enabled("express_checkout", subject="alice"))
        self.assertFalse(flags.flag_enabled("never", subject="alice"))
        self.assertTrue(flags.flag_enabled("promo_codes", subject="alice"))
        self.assertFalse(flags.flag_enabled("enable_express_shipping", {"channel": "beta"}))
        self.assertTrue(flags.flag_enabled("enable_express_shipping", {"channel": "stable"}))
        self.assertTrue(flags.flag_enabled("enable_express_shipping", None))
        self.assertEqual(flags.as_dict()["rollouts"]["express_checkout"], 100)

    def test_load_flags_file(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp) / "feature_flags.json"
            path.write_text(json.dumps(VALID_FLAGS), encoding="utf-8")
            flags = load_feature_flags(path)
            self.assertEqual(flags.catalog_cache_ttl_s, 30)
            missing = Path(tmp) / "missing.json"
            with self.assertRaises(FlagsError) as raised:
                load_feature_flags(missing)
            self.assertEqual(raised.exception.code, "E_FEATURE_FLAGS_INVALID")
            path.write_bytes(b"\xff\xfe")
            with self.assertRaises(FlagsError):
                load_feature_flags(path)
            path.write_text("{bad", encoding="utf-8")
            with self.assertRaises(FlagsError):
                load_feature_flags(path)


class RepositoryTests(unittest.TestCase):
    def test_row_conversion(self) -> None:
        item = row_to_item(item_row())
        self.assertEqual(item, CatalogItem("sku-keyboard", "Mechanical Keyboard", "peripherals", 12900, "USD", True))
        converted = row_to_item({"sku": "x", "name": "X", "category": "c", "price_cents": "bad", "active": True})
        self.assertEqual(converted.price_cents, 0)
        self.assertTrue(converted.active)
        self.assertEqual(converted.currency, "USD")

    def test_repository_queries_and_failures(self) -> None:
        client = FakePgClient(lambda sql: [item_row()] if "count(*)" not in sql else [{"n": "5"}])
        repo = PgCatalogRepository(client_factory=lambda: client)
        self.assertTrue(repo.migrations_ready())
        items = repo.list_items()
        self.assertEqual(len(items), 1)
        self.assertIn("catalog_items", client.queries[-1])
        found = repo.get_item("sku-keyboard")
        self.assertIsNotNone(found)
        self.assertIn("sku = 'sku-keyboard'", client.queries[-1])
        self.assertIsNotNone(repo.search("key", category="peripherals", sort="price_asc", limit=999))
        self.assertIn("ILIKE", client.queries[-1])
        self.assertIsNotNone(repo.facets())
        self.assertTrue(repo.ping())

        empty = FakePgClient(lambda sql: [] if "count" in sql or "sku =" in sql else [])
        empty_repo = PgCatalogRepository(client_factory=lambda: empty)
        self.assertFalse(empty_repo.migrations_ready())
        self.assertIsNone(empty_repo.get_item("missing"))

        def broken(sql: str):
            raise PgError({"S": "ERROR", "C": "42P01", "M": "relation does not exist"})

        broken_repo = PgCatalogRepository(client_factory=lambda: FakePgClient(broken))
        self.assertFalse(broken_repo.ping())
        self.assertFalse(broken_repo.migrations_ready())
        with self.assertRaises(PgError):
            broken_repo.list_items()


class CacheTests(unittest.TestCase):
    def test_cache_round_trip_and_metrics(self) -> None:
        fake = FakeRedis()
        cache = CatalogCache(lambda: fake, default_ttl=30)
        self.assertIsNone(cache.get())
        self.assertTrue(cache.set([{"sku": "sku-keyboard"}]))
        self.assertEqual(fake.ttls["catalog:items"], 30)
        self.assertEqual(cache.get(), [{"sku": "sku-keyboard"}])
        loaded, source = cache.get_or_load(lambda: [CatalogItem("a", "A", "c", 1)])
        self.assertEqual(source, "cache")
        cache.invalidate()
        loaded, source = cache.get_or_load(lambda: [CatalogItem("a", "A", "c", 1)])
        self.assertEqual(source, "origin")
        self.assertEqual(loaded[0]["sku"], "a")
        stats = cache.stats()
        self.assertEqual(stats["sets"], 2)
        self.assertGreaterEqual(stats["hits"], 1)

    def test_cache_resilience(self) -> None:
        fake = FakeRedis()
        cache = CatalogCache(lambda: fake)
        fake.fail_get = True
        fake.fail_set = True
        self.assertIsNone(cache.get())
        self.assertFalse(cache.set([{"a": 1}]))
        self.assertEqual(cache.invalidate(), 0)
        fake.fail_ping = True
        self.assertFalse(cache.ping())
        self.assertGreaterEqual(cache.stats()["errors"], 3)

        class BrokenRedis(FakeRedis):
            def __enter__(self) -> "BrokenRedis":
                raise RedisError("ERR down")

        broken = CatalogCache(lambda: BrokenRedis())
        self.assertIsNone(broken.get())
        self.assertFalse(broken.set([]))
        fake.store["catalog:items"] = "not json"
        fake.fail_get = False
        self.assertIsNone(cache.get())
        fake.store["catalog:items"] = json.dumps({"not": "list"})
        self.assertIsNone(cache.get())


class HandlerTests(unittest.TestCase):
    def build_service(self) -> tuple[CatalogService, FakeRepository, FakeRedis]:
        repo = FakeRepository()
        redis = FakeRedis()
        cache = CatalogCache(lambda: redis, default_ttl=30)
        flags = parse_feature_flags(VALID_FLAGS)
        service = CatalogService(repo, cache, flags, identity_url="http://identity", http_ok_fn=lambda _: (True, "ok"))
        return service, repo, redis

    def test_health_checks_all_dependencies(self) -> None:
        service, repo, redis = self.build_service()
        status, body = service.route(Request("GET", "/health", {}, b"", {}))
        self.assertEqual(status, 200)
        self.assertEqual(body, {"ok": True, "service": "svc-catalog"})
        repo.ping_ok = False
        self.assertEqual(service.health()[0], 503)
        repo.ping_ok = True
        redis.ping_ok = False
        self.assertEqual(service.health()[0], 503)
        redis.ping_ok = True
        service._http_ok = lambda _: (False, "down")
        self.assertEqual(service.health()[0], 503)

    def test_items_cache_and_errors(self) -> None:
        service, repo, redis = self.build_service()
        status, body = service.list_items()
        self.assertEqual(status, 200)
        self.assertEqual(len(body["items"]), 1)
        self.assertEqual(body["flags"]["schema_version"], 2)
        self.assertEqual(redis.store["catalog:items"], json.dumps(body["items"]))
        status, second = service.list_items()
        self.assertEqual(second["items"], body["items"])
        self.assertEqual(repo.calls, 1)
        repo.fail = OSError("db down")
        redis.store.clear()
        status, failed = service.list_items()
        self.assertEqual(status, 503)
        self.assertFalse(failed["ok"])

    def test_item_search_facets_flags_metrics_routes(self) -> None:
        service, repo, _ = self.build_service()
        status, body = service.route(Request("GET", "/items/sku-keyboard", {}, b"", {}))
        self.assertEqual(status, 200)
        self.assertEqual(body["item"]["sku"], "sku-keyboard")
        status, body = service.route(Request("GET", "/items/missing", {}, b"", {}))
        self.assertEqual(status, 404)
        repo.fail = OSError("db down")
        self.assertEqual(service.get_item("sku-keyboard")[0], 503)
        self.assertEqual(service.search(Request("GET", "/items/search", {"q": ["key"]}, b"", {}))[0], 503)
        self.assertEqual(service.facets()[0], 503)
        repo.fail = None
        status, body = service.route(Request("GET", "/items/search", {"q": ["mech"], "limit": ["10"]}, b"", {}))
        self.assertEqual(status, 200)
        self.assertEqual(len(body["items"]), 1)
        status, body = service.route(Request("GET", "/facets", {}, b"", {}))
        self.assertEqual(status, 200)
        self.assertEqual(body["facets"][0]["category"], "peripherals")
        status, body = service.route(Request("GET", "/flags", {}, b"", {}))
        self.assertEqual(status, 200)
        self.assertTrue(body["flags"]["enable_promo_codes"])
        status, body = service.route(Request("GET", "/metrics", {}, b"", {}))
        self.assertEqual(status, 200)
        self.assertEqual(body["service"], "svc-catalog")
        status, body = service.route(Request("POST", "/cache/invalidate", {}, b"", {}))
        self.assertEqual(status, 200)
        status, body = service.route(Request("GET", "/nope", {}, b"", {}))
        self.assertEqual(status, 404)
        self.assertEqual(body["path"], "/nope")


if __name__ == "__main__":
    unittest.main()
