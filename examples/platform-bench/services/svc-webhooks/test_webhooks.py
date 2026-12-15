"""Unit tests for svc-webhooks."""
from __future__ import annotations

import hashlib
import hmac
import json
import sys
import unittest
from pathlib import Path

_BENCH_ROOT = Path(__file__).resolve().parents[2]
_PACKAGES = str(_BENCH_ROOT / "packages")
if _PACKAGES not in sys.path:
    sys.path.insert(0, _PACKAGES)

from py_kit.natswire import NatsError  # noqa: E402
from py_kit.pgwire import PgError  # noqa: E402
from py_kit.service import Request  # noqa: E402

from .dispatcher import (  # noqa: E402
    BACKOFF_SCHEDULE_S,
    MAX_ATTEMPTS,
    DeadLetterQueue,
    WebhookDispatcher,
    backoff_delay,
    classify_status,
)
from .handlers import SUBJECTS, WebhookService, order_id_from_payload  # noqa: E402
from .repository import MemoryWebhookRepository, PgWebhookRepository  # noqa: E402
from .signer import (  # noqa: E402
    HEADER_NONCE,
    HEADER_SIGNATURE,
    HEADER_TIMESTAMP,
    ReplayGuard,
    envelope_signature,
    signature_for,
    sign_envelope,
    verify_envelope,
    verify_signature,
)


class SignerTests(unittest.TestCase):
    def test_signature_for_matches_contract_vector(self) -> None:
        payload = b'{"order_id":"ord_1"}'
        expected = hmac.new(
            b"meridian-webhook-v5",
            b"meridian.orders.created\n" + payload,
            hashlib.sha256,
        ).hexdigest()
        self.assertEqual(signature_for("meridian.orders.created", payload), expected)
        self.assertTrue(verify_signature("meridian.orders.created", payload, expected))
        self.assertFalse(verify_signature("meridian.shipments.dispatched", payload, expected))
        self.assertFalse(verify_signature("meridian.orders.created", payload, "bad"))
        self.assertFalse(verify_signature("meridian.orders.created", payload, ""))

    def test_signed_envelope_round_trip(self) -> None:
        payload = b'{"order_id":"ord_2"}'
        envelope = sign_envelope("meridian.orders.created", payload, timestamp=1_700_000_000, nonce="n-1")
        headers = envelope.headers()
        self.assertEqual(headers[HEADER_TIMESTAMP], "1700000000")
        self.assertEqual(headers[HEADER_NONCE], "n-1")
        guard = ReplayGuard()
        result = verify_envelope(
            headers, "meridian.orders.created", payload, replay_guard=guard, now=1_700_000_010,
        )
        self.assertTrue(result.valid, result.reason)
        replayed = verify_envelope(
            headers, "meridian.orders.created", payload, replay_guard=guard, now=1_700_000_011,
        )
        self.assertFalse(replayed.valid)
        self.assertEqual(replayed.reason, "replayed nonce")
        self.assertTrue(guard.seen("n-1"))
        self.assertEqual(guard.snapshot()["tracked_nonces"], 1)

    def test_envelope_rejections(self) -> None:
        payload = b"{}"
        envelope = sign_envelope("meridian.orders.created", payload, timestamp=1000, nonce="n-2")
        headers = envelope.headers()
        self.assertEqual(
            verify_envelope({}, "s", payload, now=1000).reason, "missing signature header",
        )
        self.assertEqual(
            verify_envelope({HEADER_SIGNATURE: "x"}, "s", payload, now=1000).reason,
            "missing timestamp header",
        )
        self.assertEqual(
            verify_envelope({HEADER_SIGNATURE: "x", HEADER_TIMESTAMP: "1000"}, "s", payload, now=1000).reason,
            "missing nonce header",
        )
        self.assertEqual(
            verify_envelope({**headers, HEADER_TIMESTAMP: "abc"}, "s", payload, now=1000).reason,
            "invalid timestamp",
        )
        self.assertEqual(
            verify_envelope(headers, "s", payload, now=1000 + 301).reason, "timestamp outside tolerance",
        )
        self.assertEqual(
            verify_envelope(headers, "other.subject", payload, now=1000).reason, "signature mismatch",
        )
        self.assertEqual(
            verify_envelope(headers, "meridian.orders.created", b"other", now=1000).reason,
            "signature mismatch",
        )
        # Header lookup is case-insensitive.
        mixed = {"x-meridian-signature": headers[HEADER_SIGNATURE], "X-MERIDIAN-TIMESTAMP": headers[HEADER_TIMESTAMP], "x-meridian-nonce": headers[HEADER_NONCE]}
        self.assertTrue(verify_envelope(mixed, "meridian.orders.created", payload, now=1000).valid)

    def test_replay_guard_expiry(self) -> None:
        guard = ReplayGuard(retention_s=10)
        self.assertTrue(guard.check_and_remember("abc", 100.0))
        self.assertFalse(guard.check_and_remember("abc", 105.0))
        self.assertFalse(guard.check_and_remember("", 105.0))
        self.assertEqual(guard.prune(120.0), 1)
        self.assertTrue(guard.check_and_remember("abc", 121.0))
        self.assertEqual(envelope_signature("1", "s", b"", b"k"), envelope_signature("1", "s", b"", b"k"))


class DispatcherTests(unittest.TestCase):
    def test_classification_and_backoff(self) -> None:
        self.assertEqual(classify_status(200), "delivered")
        self.assertEqual(classify_status(204), "delivered")
        self.assertEqual(classify_status(429), "retry")
        self.assertEqual(classify_status(500), "retry")
        self.assertEqual(classify_status(503), "retry")
        self.assertEqual(classify_status(400), "dead_letter")
        self.assertEqual(classify_status(404), "dead_letter")
        self.assertEqual(classify_status(418), "dead_letter")
        self.assertEqual(classify_status(None, ConnectionError("reset")), "retry")
        self.assertEqual(classify_status(None), "dead_letter")
        self.assertEqual(BACKOFF_SCHEDULE_S, (1, 5, 30, 120, 600))
        self.assertEqual(backoff_delay(1), 1)
        self.assertEqual(backoff_delay(2), 5)
        self.assertEqual(backoff_delay(5), 600)
        self.assertEqual(backoff_delay(6), 0)
        self.assertEqual(backoff_delay(0), 1)

    def test_dispatcher_retry_until_delivered(self) -> None:
        dispatcher = WebhookDispatcher()
        attempt = dispatcher.plan_delivery("del-1", "http://hooks.example/a", "meridian.orders.created", now=100.0)
        self.assertEqual(attempt.attempt_number, 1)
        result = dispatcher.record_result("del-1", status_code=503, now=110.0)
        self.assertEqual(result.outcome, "retry")
        self.assertEqual(result.delay_s, 1)
        self.assertEqual(result.next_attempt_at, 111.0)
        next_attempt = dispatcher.attempt("del-1")
        self.assertIsNotNone(next_attempt)
        self.assertEqual(next_attempt.attempt_number, 2)  # type: ignore[union-attr]
        result = dispatcher.record_result("del-1", status_code=200, now=112.0)
        self.assertEqual(result.outcome, "delivered")
        self.assertFalse(result.dead_lettered)
        self.assertEqual(len(dispatcher.history("del-1")), 3)
        snapshot = dispatcher.snapshot()
        self.assertEqual(snapshot["delivered"], 1)
        self.assertEqual(snapshot["retried"], 1)

    def test_dispatcher_exhaustion_and_permanent_dead_letter(self) -> None:
        dlq = DeadLetterQueue(max_entries=2)
        dispatcher = WebhookDispatcher(max_attempts=2, dlq=dlq)
        dispatcher.plan_delivery("del-2", "http://hooks.example/b", "meridian.orders.created", now=0.0)
        first = dispatcher.record_result("del-2", status_code=500, now=1.0)
        self.assertEqual(first.outcome, "retry")
        second = dispatcher.record_result("del-2", status_code=502, now=2.0)
        self.assertEqual(second.outcome, "dead_letter")
        self.assertTrue(second.dead_lettered)
        self.assertEqual(dlq.count(), 1)
        dispatcher.plan_delivery("del-3", "http://hooks.example/c", "meridian.orders.created")
        permanent = dispatcher.record_result("del-3", status_code=422)
        self.assertEqual(permanent.outcome, "dead_letter")
        self.assertEqual(dlq.count(), 2)
        # Unplanned delivery still records safely and DLQ stays bounded.
        orphan = dispatcher.record_result("del-unknown", status_code=400)
        self.assertTrue(orphan.dead_lettered)
        self.assertEqual(dlq.count(), 2)
        self.assertEqual(len(dlq.list()), 2)
        self.assertEqual(dlq.purge_before(9_999_999_999), 2)
        self.assertEqual(dlq.count(), 0)
        dlq.add("x", "u", "s", reason="r")
        dlq.clear()
        self.assertEqual(dlq.count(), 0)


class RepositoryTests(unittest.TestCase):
    def test_memory_repository(self) -> None:
        repo = MemoryWebhookRepository()
        self.assertTrue(repo.ping())
        self.assertEqual(repo.persist_delivery("meridian.orders.created", "ord_1", "sig"), "INSERT 0 1")
        repo.persist_delivery("meridian.shipments.dispatched", "ord_1", "sig2", "failed")
        rows = repo.deliveries()
        self.assertEqual(len(rows), 2)
        self.assertEqual(rows[0]["event_subject"], "meridian.shipments.dispatched")
        self.assertEqual(repo.deliveries(limit=1)[0]["id"], 2)
        self.assertEqual(len(repo.deliveries_for_order("ord_1")), 2)
        stats = repo.stats()
        self.assertEqual({row["status"]: row["n"] for row in stats}, {"delivered": "1", "failed": "1"})
        repo.fail_with = OSError("db down")
        with self.assertRaises(OSError):
            repo.deliveries()

    def test_pg_repository_queries(self) -> None:
        class FakeClient:
            def __init__(self) -> None:
                self.queries: list[tuple[str, str]] = []
                self.rows: list[dict] = []

            def __enter__(self) -> "FakeClient":
                return self

            def __exit__(self, *_: object) -> None:
                return None

            def execute(self, sql: str) -> str:
                self.queries.append(("execute", sql))
                return "INSERT 0 1"

            def query(self, sql: str) -> list[dict]:
                self.queries.append(("query", sql))
                return list(self.rows)

            def ping(self) -> bool:
                return True

        client = FakeClient()
        repo = PgWebhookRepository(client_factory=lambda: client)
        self.assertTrue(repo.ping())
        repo.persist_delivery("meridian.orders.created", "ord_1", "sig")
        self.assertIn("INSERT INTO webhook_deliveries", client.queries[-1][1])
        self.assertIn("'ord_1'", client.queries[-1][1])
        client.rows = [{"id": "1", "event_subject": "s", "order_id": "o", "signature": "sig", "status": "delivered", "delivered_at": "now"}]
        self.assertEqual(len(repo.deliveries()), 1)
        self.assertIn("ORDER BY delivered_at DESC LIMIT 50", client.queries[-1][1])
        self.assertEqual(repo.deliveries_for_order("ord_1"), client.rows)
        self.assertEqual(repo.stats(), client.rows)

        class BrokenClient(FakeClient):
            def ping(self) -> bool:
                raise PgError({"S": "ERROR", "C": "57P01", "M": "down"})

        self.assertFalse(PgWebhookRepository(client_factory=lambda: BrokenClient()).ping())


class FakeNats:
    def __init__(self, messages: list[tuple[str, bytes]] | None = None) -> None:
        self.messages = list(messages or [])
        self.subscriptions: list[tuple[str, str]] = []
        self.closed = False
        self.fail_next = False

    def subscribe(self, subject: str, sid: str = "1") -> None:
        if self.fail_next:
            raise NatsError("-ERR subscription failed")
        self.subscriptions.append((subject, sid))

    def next_message(self, timeout: float = 0.05):
        if self.fail_next:
            raise ConnectionError("nats closed")
        if not self.messages:
            return None
        return self.messages.pop(0)

    def close(self) -> None:
        self.closed = True


class HandlerTests(unittest.TestCase):
    def build_service(self, messages: list[tuple[str, bytes]] | None = None) -> tuple[WebhookService, MemoryWebhookRepository, FakeNats]:
        repo = MemoryWebhookRepository()
        nats = FakeNats(messages)
        service = WebhookService(
            repo, lambda: nats,
            nats_probe=lambda: True,
            identity_url="http://identity",
            http_ok_fn=lambda _: (True, "ok"),
        )
        return service, repo, nats

    def test_order_id_from_payload(self) -> None:
        self.assertEqual(order_id_from_payload(b'{"order_id":"ord_1"}'), "ord_1")
        self.assertEqual(order_id_from_payload(b'{"order_id":""}'), "")
        self.assertEqual(order_id_from_payload(b"[]"), "")
        self.assertEqual(order_id_from_payload(b"bad"), "")
        self.assertEqual(order_id_from_payload(b"\xff"), "")

    def test_ingest_poll_nats_persists_deliveries(self) -> None:
        payload = b'{"order_id":"ord_9","sku":"sku-keyboard"}'
        service, repo, nats = self.build_service([("meridian.orders.created", payload)])
        processed = service.poll_nats()
        self.assertEqual(processed, 1)
        self.assertEqual(nats.subscriptions, [("meridian.orders.created", "1"), ("meridian.shipments.dispatched", "2")])
        rows = repo.deliveries()
        self.assertEqual(len(rows), 1)
        self.assertEqual(rows[0]["order_id"], "ord_9")
        self.assertEqual(rows[0]["signature"], signature_for("meridian.orders.created", payload))
        # No more messages -> zero processed.
        self.assertEqual(service.poll_nats(), 0)

    def test_poll_nats_drops_connection_and_survives_persist_error(self) -> None:
        payload = b'{"order_id":"ord_bad"}'
        service, repo, nats = self.build_service([("meridian.orders.created", payload), ("meridian.orders.created", payload)])
        repo.fail_with = PgError({"S": "ERROR", "C": "42P01", "M": "missing table"})
        processed = service.poll_nats()
        self.assertEqual(processed, 0)
        repo.fail_with = None
        nats.messages = [("meridian.orders.created", payload)]
        nats.fail_next = True
        self.assertEqual(service.poll_nats(), 0)
        nats.fail_next = False
        nats.messages = []
        service.ensure_nats()  # reconnects
        service._nats_client.fail_next = True
        self.assertEqual(service.poll_nats(), 0)
        self.assertTrue(service._nats_client is None)

    def test_health_dependencies(self) -> None:
        service, repo, _ = self.build_service()
        self.assertEqual(service.health()[0], 200)
        repo.ping_ok = False
        self.assertEqual(service.health()[0], 503)
        repo.ping_ok = True
        service._nats_probe = lambda: False
        self.assertEqual(service.health()[0], 503)
        service._nats_probe = lambda: True
        service._http_ok = lambda _: (False, "down")
        self.assertEqual(service.health()[0], 503)
        # Probe exceptions return False rather than crashing health.
        service._nats_probe = lambda: (_ for _ in ()).throw(NatsError("x"))
        self.assertEqual(service.health()[0], 503)
        # Default nats probe uses factory context manager.
        class ProbeNats:
            def __enter__(self) -> "ProbeNats":
                return self

            def __exit__(self, *_: object) -> None:
                return None

            def ping(self) -> bool:
                return True

        service._nats_probe = None
        service._nats_factory = lambda: ProbeNats()
        service._http_ok = lambda _: (True, "ok")
        self.assertEqual(service.health()[0], 200)

    def test_deliveries_endpoint_and_routes(self) -> None:
        service, repo, _ = self.build_service()
        repo.persist_delivery("meridian.orders.created", "ord_1", "sig")
        status, body = service.route(Request("GET", "/deliveries", {}, b"", {}))
        self.assertEqual(status, 200)
        self.assertEqual(body["deliveries"][0]["id"], 1)
        self.assertEqual(body["deliveries"][0]["event_subject"], "meridian.orders.created")
        repo.fail_with = OSError("db down")
        self.assertEqual(service.list_deliveries()[0], 503)
        self.assertEqual(service.stats()[0], 503)
        repo.fail_with = None

    def test_signature_verify_stats_dispatch_routes(self) -> None:
        service, _, _ = self.build_service()
        payload = '{"order_id":"ord_3"}'
        sig = signature_for("meridian.orders.created", payload.encode())
        status, body = service.route(Request(
            "POST", "/signature/verify", {},
            json.dumps({"subject": "meridian.orders.created", "payload": payload, "signature": sig}).encode(), {},
        ))
        self.assertEqual(status, 200)
        self.assertTrue(body["valid"])
        status, body = service.route(Request("POST", "/signature/verify", {}, b"[]", {}))
        self.assertEqual(status, 400)
        status, body = service.route(Request("POST", "/signature/verify", {}, b"{bad", {}))
        self.assertEqual(status, 400)

        status, body = service.route(Request(
            "POST", "/dispatch/plan", {},
            json.dumps({"delivery_id": "del-1", "target_url": "http://hook", "subject": "meridian.orders.created"}).encode(), {},
        ))
        self.assertEqual(status, 200)
        self.assertEqual(body["attempt"]["attempt_number"], 1)
        status, body = service.route(Request("POST", "/dispatch/plan", {}, b"[]", {}))
        self.assertEqual(status, 400)
        status, body = service.route(Request("POST", "/dispatch/plan", {}, b"{bad", {}))
        self.assertEqual(status, 400)
        status, body = service.route(Request("POST", "/dispatch/plan", {}, json.dumps({"delivery_id": "x"}).encode(), {}))
        self.assertEqual(status, 400)

        status, body = service.route(Request(
            "POST", "/dispatch/result", {},
            json.dumps({"delivery_id": "del-1", "status_code": 503}).encode(), {},
        ))
        self.assertEqual(status, 200)
        self.assertEqual(body["result"]["outcome"], "retry")
        status, body = service.route(Request(
            "POST", "/dispatch/result", {},
            json.dumps({"delivery_id": "del-1", "status_code": 200}).encode(), {},
        ))
        self.assertEqual(body["result"]["outcome"], "delivered")
        status, body = service.route(Request("POST", "/dispatch/result", {}, b"{bad", {}))
        self.assertEqual(status, 400)
        status, body = service.route(Request("POST", "/dispatch/result", {}, b"[]", {}))
        self.assertEqual(status, 400)
        status, body = service.route(Request("POST", "/dispatch/result", {}, json.dumps({"delivery_id": ""}).encode(), {}))
        self.assertEqual(status, 400)

        status, body = service.route(Request("GET", "/dispatch/dead-letter", {}, b"", {}))
        self.assertEqual(status, 200)
        self.assertEqual(body["entries"], [])
        status, body = service.route(Request("GET", "/stats", {}, b"", {}))
        self.assertEqual(status, 200)
        self.assertEqual(body["dispatch"]["delivered"], 1)
        status, body = service.route(Request("GET", "/metrics", {}, b"", {}))
        self.assertEqual(status, 200)
        self.assertEqual(body["service"], "svc-webhooks")
        status, body = service.route(Request("GET", "/missing", {}, b"", {}))
        self.assertEqual(status, 404)


if __name__ == "__main__":
    unittest.main()
