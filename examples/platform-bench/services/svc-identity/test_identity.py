"""Unit tests for svc-identity."""
from __future__ import annotations

import json
import sys
import tempfile
import time
import unittest
from datetime import datetime, timedelta, timezone
from pathlib import Path

_BENCH_ROOT = Path(__file__).resolve().parents[2]
_PACKAGES = str(_BENCH_ROOT / "packages")
if _PACKAGES not in sys.path:
    sys.path.insert(0, _PACKAGES)

from py_kit.service import Request  # noqa: E402
from py_kit.rediswire import RedisError  # noqa: E402

from .config_loader import (  # noqa: E402
    KeyRing,
    SigningConfigError,
    file_digest,
    load_signing_config,
    parse_signing_document,
    resolve_bench_path,
    resolve_rotation_grace_seconds,
)
from .handlers import IdentityService  # noqa: E402
from .sessions import SessionStore, SlidingWindowRateLimiter  # noqa: E402
from .tokens import TokenService, mint_token, parse_token, verify_token  # noqa: E402

VALID_DOCUMENT = {
    "schema_version": 1,
    "active_kid": "mer-key-2026-01",
    "rotated_at": "2026-01-01T00:00:00Z",
    "keys": [
        {"kid": "mer-key-2026-01", "material": "fixture-hmac-material-meridian-v5-baseline"},
    ],
}


def document_bytes(document: dict | None = None) -> bytes:
    return json.dumps(document if document is not None else VALID_DOCUMENT, indent=2).encode("utf-8")


class FakeRedis:
    def __init__(self) -> None:
        self.store: dict[str, str] = {}
        self.ttls: dict[str, int | None] = {}
        self.ping_ok = True
        self.fail = False

    def __enter__(self) -> "FakeRedis":
        if self.fail:
            raise OSError("redis unavailable")
        return self

    def __exit__(self, *_: object) -> None:
        return None

    def ping(self) -> bool:
        return self.ping_ok

    def set(self, key: str, value: str, ex: int | None = None) -> bool:
        self.store[key] = value
        self.ttls[key] = ex
        return True

    def get(self, key: str) -> str | None:
        return self.store.get(key)

    def delete(self, key: str) -> int:
        return 1 if self.store.pop(key, None) is not None else 0


class SigningConfigTests(unittest.TestCase):
    def test_parse_valid_document(self) -> None:
        config = parse_signing_document(document_bytes())
        self.assertEqual(config.active_kid, "mer-key-2026-01")
        self.assertEqual(config.schema_version, 1)
        self.assertEqual(config.key_ids(), ["mer-key-2026-01"])
        self.assertEqual(config.active_key().material, "fixture-hmac-material-meridian-v5-baseline")
        self.assertEqual(config.rotated_at.year, 2026)
        entries = config.verify_entries()
        self.assertEqual(entries[0]["kid"], "mer-key-2026-01")

    def test_missing_and_invalid_structures(self) -> None:
        cases = [
            b"not json",
            b"[]",
            json.dumps({"schema_version": 0, "active_kid": "a", "keys": [{"kid": "a", "material": "m"}]}).encode(),
            json.dumps({"schema_version": True, "active_kid": "a", "keys": [{"kid": "a", "material": "m"}]}).encode(),
            json.dumps({"schema_version": 1, "active_kid": "a", "keys": []}).encode(),
            json.dumps({"schema_version": 1, "active_kid": "a", "keys": [{"kid": "", "material": "m"}]}).encode(),
            json.dumps({"schema_version": 1, "active_kid": "a", "keys": [{"kid": "a", "material": ""}]}).encode(),
            json.dumps({
                "schema_version": 1, "active_kid": "a",
                "keys": [{"kid": "a", "material": "m"}, {"kid": "a", "material": "m2"}],
            }).encode(),
            json.dumps({
                "schema_version": 1, "active_kid": "a",
                "keys": [{"kid": "a", "material": "m", "status": "weird"}],
            }).encode(),
            json.dumps({
                "schema_version": 1, "active_kid": "a", "rotated_at": "yesterday",
                "keys": [{"kid": "a", "material": "m"}],
            }).encode(),
        ]
        for raw in cases:
            with self.subTest(raw=raw[:40]):
                with self.assertRaises(SigningConfigError) as raised:
                    parse_signing_document(raw, path="config/signing_keys.json")
                self.assertEqual(raised.exception.code, "E_SIGNING_KEY_MISSING")
                self.assertIn("config/signing_keys.json", str(raised.exception))

    def test_active_key_drift_is_policy_error(self) -> None:
        document = dict(VALID_DOCUMENT)
        document["active_kid"] = "mer-key-2026-revoked"
        with self.assertRaises(SigningConfigError) as raised:
            parse_signing_document(document_bytes(document))
        self.assertEqual(raised.exception.code, "E_KEY_POLICY_DRIFT")
        self.assertIn("mer-key-2026-revoked", raised.exception.detail)
        self.assertIn("mer-key-2026-01", raised.exception.detail)
        empty_active = dict(VALID_DOCUMENT)
        empty_active["active_kid"] = " "
        with self.assertRaises(SigningConfigError) as raised:
            parse_signing_document(document_bytes(empty_active))
        self.assertEqual(raised.exception.code, "E_KEY_POLICY_DRIFT")

    def test_rotation_grace_window_filters_retired_keys(self) -> None:
        retired_at = "2026-01-01T00:00:00Z"
        document = {
            "schema_version": 1,
            "active_kid": "mer-key-2026-02",
            "keys": [
                {"kid": "mer-key-2026-02", "material": "new-material"},
                {"kid": "mer-key-2026-01", "material": "old-material", "status": "retired", "retired_at": retired_at},
            ],
        }
        config = parse_signing_document(document_bytes(document))
        inside = config.verify_entries(datetime(2026, 1, 1, 0, 10, tzinfo=timezone.utc), grace_seconds=3600)
        self.assertEqual({row["kid"] for row in inside}, {"mer-key-2026-01", "mer-key-2026-02"})
        outside = config.verify_entries(datetime(2026, 1, 1, 3, 0, tzinfo=timezone.utc), grace_seconds=3600)
        self.assertEqual({row["kid"] for row in outside}, {"mer-key-2026-02"})
        zero_grace = config.verify_entries(datetime(2026, 1, 1, 0, 1, tzinfo=timezone.utc), grace_seconds=0)
        self.assertEqual({row["kid"] for row in zero_grace}, {"mer-key-2026-02"})

    def test_retired_active_key_rejected_after_grace(self) -> None:
        retired_at = (datetime.now(timezone.utc) - timedelta(hours=2)).strftime("%Y-%m-%dT%H:%M:%SZ")
        document = {
            "schema_version": 1,
            "active_kid": "mer-key-old",
            "keys": [{"kid": "mer-key-old", "material": "m", "status": "retired", "retired_at": retired_at}],
        }
        with self.assertRaises(SigningConfigError) as raised:
            parse_signing_document(document_bytes(document), grace_seconds=60)
        self.assertEqual(raised.exception.code, "E_KEY_POLICY_DRIFT")

    def test_load_from_file_and_paths(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp) / "signing_keys.json"
            path.write_bytes(document_bytes())
            config = load_signing_config(path)
            self.assertEqual(config.digest, file_digest(path))
            resolved = resolve_bench_path(Path(tmp), "SIGNING_KEYS_FILE", "config/signing_keys.json", {"SIGNING_KEYS_FILE": "cfg/keys.json"})
            self.assertEqual(resolved, Path(tmp) / "cfg" / "keys.json")
            absolute = resolve_bench_path(Path(tmp), "SIGNING_KEYS_FILE", "config/signing_keys.json", {"SIGNING_KEYS_FILE": str(path)})
            self.assertEqual(absolute, path)
            with self.assertRaises(SigningConfigError) as raised:
                load_signing_config(Path(tmp) / "missing.json")
            self.assertEqual(raised.exception.code, "E_SIGNING_KEY_MISSING")
            path.write_bytes(b"broken")
            with self.assertRaises(SigningConfigError) as raised:
                load_signing_config(path)
            self.assertEqual(raised.exception.code, "E_SIGNING_KEY_MISSING")
        self.assertEqual(resolve_rotation_grace_seconds(30), 30.0)
        self.assertEqual(resolve_rotation_grace_seconds("bad"), 0.0)
        self.assertEqual(resolve_rotation_grace_seconds(-5), 0.0)

    def test_keyring_replace_and_reload(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp) / "signing_keys.json"
            path.write_bytes(document_bytes())
            config = load_signing_config(path)
            ring = KeyRing(config)
            self.assertEqual(ring.active_kid, "mer-key-2026-01")
            self.assertFalse(ring.replace(config))
            updated = dict(VALID_DOCUMENT)
            updated["active_kid"] = "mer-key-2026-02"
            updated["keys"] = list(VALID_DOCUMENT["keys"]) + [{"kid": "mer-key-2026-02", "material": "new"}]
            path.write_bytes(document_bytes(updated))
            self.assertTrue(ring.reload_from_file(path))
            self.assertEqual(ring.active_kid, "mer-key-2026-02")
            self.assertEqual(len(ring.verify_entries()), 2)


class TokenTests(unittest.TestCase):
    def test_mint_and_verify_round_trip(self) -> None:
        token = mint_token("bench-user", "mer-key-2026-01", "material")
        self.assertEqual(parse_token(token), ("mer-key-2026-01", "bench-user", token.split(".")[2]))
        entries = [{"kid": "mer-key-2026-01", "material": "material"}]
        self.assertEqual(verify_token(token, entries), (True, "mer-key-2026-01", "bench-user"))
        tampered = token[:-1] + ("0" if token[-1] != "0" else "1")
        self.assertEqual(verify_token(tampered, entries), (False, "", ""))
        self.assertEqual(verify_token("not-a-token", entries), (False, "", ""))
        self.assertEqual(verify_token("a.b.c.d", entries), (False, "", ""))
        self.assertEqual(verify_token("mer-key-2026-01.bench-user.short", entries), (False, "", ""))
        self.assertEqual(verify_token(token, [{"kid": "other", "material": "material"}]), (False, "", ""))
        self.assertEqual(verify_token(token, [{"kid": "mer-key-2026-01", "material": "wrong"}]), (False, "", ""))
        self.assertIsNone(parse_token(123))  # type: ignore[arg-type]

    def test_token_service_claims_ttl_and_revocation(self) -> None:
        config = parse_signing_document(document_bytes())
        ring = KeyRing(config)
        now = [1000.0]
        service = TokenService(ring, clock=lambda: now[0])
        minted = service.mint("sub-1", ttl_s=60)
        token = minted["token"]
        self.assertEqual(service.verify(token).valid, True)
        claims = service.claims(token)
        self.assertIsNotNone(claims)
        self.assertEqual(claims.expires_at, 1060.0)  # type: ignore[union-attr]
        now[0] = 1061.0
        outcome = service.verify(token)
        self.assertFalse(outcome.valid)
        self.assertEqual(outcome.reason, "token expired")
        self.assertEqual(service.prune_expired(), 1)

        minted2 = service.mint("sub-2")
        service.revoke_subject("sub-2")
        self.assertTrue(service.is_revoked("sub-2"))
        self.assertFalse(service.verify(minted2["token"]).valid)
        service.revoke_subject("")
        self.assertEqual(service.stats()["revoked_subjects"], 1)


class SessionAndRateLimitTests(unittest.TestCase):
    def test_session_store_uses_redis_and_falls_back(self) -> None:
        fake = FakeRedis()
        store = SessionStore(lambda: fake)
        self.assertTrue(store.remember("alice", "mer-key-2026-01"))
        self.assertEqual(fake.store["session:alice"], "mer-key-2026-01")
        self.assertEqual(fake.ttls["session:alice"], 300)
        self.assertEqual(store.lookup("alice"), "mer-key-2026-01")
        self.assertTrue(store.ping())
        self.assertEqual(store.revoke("alice"), 1)
        self.assertEqual(store.remember_many({"a": "k1", "b": "k2"}), 2)
        self.assertEqual(len(store.local_sessions()), 2)
        fake.fail = True
        self.assertFalse(store.remember("bob", "k"))
        self.assertEqual(store.lookup("bob"), "k")  # local mirror still answers
        self.assertFalse(store.ping())
        self.assertEqual(store.revoke("a"), 0)

    def test_session_store_handles_redis_errors(self) -> None:
        class BrokenRedis(FakeRedis):
            def set(self, *args: object, **kwargs: object) -> bool:
                raise RedisError("ERR broken")

            def ping(self) -> bool:
                raise RedisError("ERR broken")

        store = SessionStore(lambda: BrokenRedis())
        self.assertFalse(store.remember("x", "k"))
        self.assertFalse(store.ping())
        # local memory fallback still answers lookups for remembered sessions
        store._memory["x"] = {"kid": "k", "expires_at": time.time() + 10, "ttl_s": 10}
        self.assertEqual(store.lookup("x"), "k")

    def test_sliding_window_rate_limiter(self) -> None:
        now = [0.0]
        limiter = SlidingWindowRateLimiter(limit=2, window_s=10, clock=lambda: now[0])
        self.assertEqual(limiter.allow("alice"), (True, 0.0))
        self.assertEqual(limiter.allow("alice"), (True, 0.0))
        allowed, retry_after = limiter.allow("alice")
        self.assertFalse(allowed)
        self.assertAlmostEqual(retry_after, 10.0)
        self.assertEqual(limiter.remaining("alice"), 0)
        self.assertEqual(limiter.allow("bob"), (True, 0.0))
        now[0] = 10.5
        self.assertEqual(limiter.allow("alice"), (True, 0.0))
        self.assertEqual(limiter.snapshot()["rejections"], 1)
        limiter.reset("alice")
        self.assertEqual(limiter.remaining("alice"), 2)
        limiter.reset()
        self.assertEqual(limiter.snapshot()["tracked_keys"], 0)


class HandlerTests(unittest.TestCase):
    def build_service(self, fake: FakeRedis | None = None, rate_limit: int = 100) -> tuple[IdentityService, FakeRedis]:
        redis = fake or FakeRedis()
        config = parse_signing_document(document_bytes())
        ring = KeyRing(config)
        service = IdentityService(
            ring, lambda: redis, signing_path=Path("unused.json"),
            rate_limiter=SlidingWindowRateLimiter(limit=rate_limit, window_s=60),
        )
        return service, redis

    def request(self, method: str, path: str, payload: dict | None = None) -> tuple[int, dict]:
        body = json.dumps(payload).encode() if payload is not None else b""
        return self.service.route(Request(method, path, {}, body, {}))

    def test_health_and_unknown_route(self) -> None:
        self.service, redis = self.build_service()
        status, body = self.request("GET", "/health")
        self.assertEqual(status, 200)
        self.assertEqual(body["service"], "svc-identity")
        self.assertEqual(body["active_kid"], "mer-key-2026-01")
        self.assertEqual(body["deps"], {"redis": "ok"})
        redis.ping_ok = False
        status, body = self.request("GET", "/health")
        self.assertEqual(status, 503)
        self.assertFalse(body["ok"])
        status, body = self.request("POST", "/missing", {})
        self.assertEqual(status, 404)
        self.assertEqual(body["path"], "/missing")

    def test_mint_verify_revoke_and_introspect(self) -> None:
        self.service, redis = self.build_service()
        status, body = self.request("POST", "/token", {"sub": "bench-user"})
        self.assertEqual(status, 200)
        token = body["token"]
        self.assertEqual(body["kid"], "mer-key-2026-01")
        self.assertEqual(redis.store["session:bench-user"], "mer-key-2026-01")
        status, verified = self.request("POST", "/verify", {"token": token})
        self.assertEqual(status, 200)
        self.assertTrue(verified["valid"])
        self.assertEqual(verified["sub"], "bench-user")
        tampered = token[:-1] + ("0" if token[-1] != "0" else "1")
        status, rejected = self.request("POST", "/verify", {"token": tampered})
        self.assertEqual(status, 401)
        self.assertFalse(rejected["valid"])
        status, bad_json = self.service.route(Request("POST", "/verify", {}, b"not-json", {}))
        self.assertEqual(status, 401)
        status, missing = self.request("POST", "/token", {"sub": "  "})
        self.assertEqual(status, 400)
        self.assertEqual(missing["error"], "sub is required")
        status, bad_json = self.service.route(Request("POST", "/token", {}, b"{bad", {}))
        self.assertEqual(status, 400)
        status, introspected = self.request("POST", "/introspect", {"token": token})
        self.assertTrue(introspected["active"])
        self.assertEqual(introspected["claims"]["sub"], "bench-user")
        status, revoked = self.request("POST", "/revoke", {"token": token})
        self.assertEqual(status, 200)
        self.assertTrue(revoked["revoked"])
        self.assertNotIn("session:bench-user", redis.store)
        status, verified = self.request("POST", "/verify", {"token": token})
        self.assertEqual(status, 401)
        status, revoked_empty = self.request("POST", "/revoke", {})
        self.assertEqual(status, 400)

    def test_keys_sessions_metrics_and_rate_limit(self) -> None:
        self.service, _ = self.build_service(rate_limit=1)
        status, first = self.request("POST", "/token", {"sub": "u1"})
        self.assertEqual(status, 200)
        status, limited = self.request("POST", "/token", {"sub": "u1"})
        self.assertEqual(status, 429)
        self.assertGreater(limited["retry_after_s"], 0)
        status, keys = self.request("GET", "/keys")
        self.assertEqual(status, 200)
        self.assertEqual(keys["kids"], ["mer-key-2026-01"])
        self.assertEqual(keys["schema_version"], 1)
        status, sessions = self.request("GET", "/sessions")
        self.assertEqual(sessions["sessions"][0]["sub"], "u1")
        status, metrics = self.request("GET", "/metrics")
        self.assertEqual(status, 200)
        self.assertEqual(metrics["service"], "svc-identity")
        self.assertGreater(metrics["metrics"]["counters"][0]["value"], 0)

    def test_hot_reload_and_drift_detection(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp) / "signing_keys.json"
            path.write_bytes(document_bytes())
            ring = KeyRing(load_signing_config(path))
            fake = FakeRedis()
            service = IdentityService(ring, lambda: fake, signing_path=path)
            self.assertIsNone(service.reload_if_changed())
            updated = dict(VALID_DOCUMENT)
            updated["active_kid"] = "mer-key-2026-rot"
            updated["keys"] = list(VALID_DOCUMENT["keys"]) + [{"kid": "mer-key-2026-rot", "material": "rotated"}]
            path.write_bytes(document_bytes(updated))
            self.assertIsNone(service.reload_if_changed())
            self.assertEqual(service.keyring.active_kid, "mer-key-2026-rot")
            self.assertEqual(service.reload_count, 1)
            # New tokens mint with the rotated key and old keys still verify.
            status, minted = service.mint({"sub": "new-user"})
            self.assertEqual(minted["kid"], "mer-key-2026-rot")
            old_token = mint_token("old-user", "mer-key-2026-01", "fixture-hmac-material-meridian-v5-baseline")
            self.assertTrue(service.tokens.verify(old_token).valid)
            # Revoking active_kid surfaces E_KEY_POLICY_DRIFT.
            drifted = dict(updated)
            drifted["active_kid"] = "mer-key-2026-revoked"
            path.write_bytes(document_bytes(drifted))
            error = service.reload_if_changed()
            self.assertIsNotNone(error)
            assert error is not None
            self.assertEqual(error.code, "E_KEY_POLICY_DRIFT")
            # Missing file surfaces E_SIGNING_KEY_MISSING.
            path.unlink()
            error = service.reload_if_changed()
            assert error is not None
            self.assertEqual(error.code, "E_SIGNING_KEY_MISSING")


if __name__ == "__main__":
    unittest.main()
