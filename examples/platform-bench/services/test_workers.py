"""Unit tests for the portless worker processors."""
from __future__ import annotations

import contextlib
import io
import sys
import unittest
from pathlib import Path

_BENCH_ROOT = Path(__file__).resolve().parents[1]
_WORKERS = str(_BENCH_ROOT / "workers")
_PACKAGES = str(_BENCH_ROOT / "packages")
for _path in (_WORKERS, _PACKAGES):
    if _path not in sys.path:
        sys.path.insert(0, _path)

from py_kit.natswire import NatsError  # noqa: E402
from py_kit.pgwire import PgError  # noqa: E402

import fulfillment_processor as fulfillment_mod  # noqa: E402
import outbox_processor as outbox_mod  # noqa: E402
import telemetry_collector as telemetry_mod  # noqa: E402


class FakeNats:
    def __init__(self) -> None:
        self.published: list[tuple[str, bytes]] = []
        self.fail = False

    def publish(self, subject: str, payload: bytes) -> None:
        if self.fail:
            raise ConnectionError("nats down")
        self.published.append((subject, payload))


class FakePgClient:
    def __init__(self, state: dict) -> None:
        self.state = state

    def __enter__(self) -> "FakePgClient":
        return self

    def __exit__(self, *_: object) -> None:
        return None

    def query(self, sql: str) -> list[dict]:
        self.state["queries"].append(sql)
        if "attempts <" in sql and self.state.get("base_only"):
            raise PgError({"S": "ERROR", "C": "42703", "M": 'column "attempts" does not exist'})
        if "FROM outbox_events" in sql:
            return list(self.state.get("rows", []))
        return []

    def execute(self, sql: str) -> str:
        self.state["executes"].append(sql)
        return "UPDATE 1"


class OutboxProcessorTests(unittest.TestCase):
    def make_processor(self, rows: list[dict], *, base_only: bool = False):
        state = {"rows": rows, "queries": [], "executes": [], "base_only": base_only}
        processor = outbox_mod.OutboxProcessor(lambda: FakePgClient(state), batch_size=5, max_attempts=2)
        return processor, state

    def test_publish_batch_marks_rows_published(self) -> None:
        rows = [
            {"id": "1", "subject": "meridian.orders.created", "payload": '{"order_id":"ord_1"}', "attempts": "0"},
            {"id": "2", "subject": "meridian.orders.paid", "payload": "{}", "attempts": "0"},
        ]
        processor, state = self.make_processor(rows)
        nats = FakeNats()
        result = processor.publish_batch(nats)
        self.assertEqual(result, {"claimed": 2, "published": 2, "failed": 0, "dead_lettered": 0})
        self.assertEqual(len(nats.published), 2)
        self.assertEqual(nats.published[0][0], "meridian.orders.created")
        self.assertEqual(len(state["executes"]), 2)
        self.assertTrue(all("published_at = now()" in sql for sql in state["executes"]))
        self.assertEqual(processor.stats["published"], 2)
        self.assertEqual(processor.decode_dead_letter_preview(), [])

    def test_publish_failure_dead_letters_after_max_attempts(self) -> None:
        rows = [{"id": "7", "subject": "meridian.orders.created", "payload": "{}", "attempts": "1"}]
        processor, state = self.make_processor(rows)
        nats = FakeNats()
        nats.fail = True
        with self.assertRaises(ConnectionError):
            processor.publish_batch(nats)
        self.assertEqual(processor.stats["failed"], 1)
        self.assertEqual(processor.stats["dead_lettered"], 1)
        # Extended schema failure updated dead_lettered_at.
        self.assertIn("dead_lettered_at = now()", state["executes"][-1])
        self.assertIn("last_error", state["executes"][-1])

    def test_retryable_failure_below_threshold(self) -> None:
        rows = [{"id": "8", "subject": "meridian.orders.created", "payload": "{}", "attempts": "0"}]
        processor, state = self.make_processor(rows)

        class FailingNats(FakeNats):
            def publish(self, subject: str, payload: bytes) -> None:
                raise NatsError("-ERR nope")

        nats = FailingNats()
        with self.assertRaises(NatsError):
            processor.publish_batch(nats)
        self.assertEqual(processor.stats["dead_lettered"], 0)
        self.assertEqual(processor.stats["failed"], 1)
        self.assertIn("attempts = attempts + 1", state["executes"][-1])
        self.assertNotIn("dead_lettered_at", state["executes"][-1])

    def test_base_schema_fallback_tracks_attempts_in_memory(self) -> None:
        rows = [{"id": "9", "subject": "meridian.orders.created", "payload": "{}"}]
        processor, state = self.make_processor(rows, base_only=True)
        nats = FakeNats()
        result = processor.publish_batch(nats)
        self.assertEqual(result["published"], 1)
        self.assertIn("UPDATE outbox_events SET published_at = now()", state["executes"][-1])
        self.assertNotIn("dead_lettered_at", state["executes"][-1])
        # Failed publish in fallback mode dead-letters and is skipped next claim.
        processor2, state2 = self.make_processor(rows, base_only=True)
        nats.fail = True
        with self.assertRaises(ConnectionError):
            processor2.publish_batch(nats)
        with self.assertRaises(ConnectionError):
            processor2.publish_batch(nats)
        nats.fail = False
        self.assertEqual(processor2.claim_batch(), [])
        self.assertEqual(processor2.decode_dead_letter_preview()[0]["event_id"], 9)

    def test_claim_query_shape(self) -> None:
        processor, state = self.make_processor([])
        self.assertEqual(processor.claim_batch(), [])
        self.assertIn("dead_lettered_at IS NULL", state["queries"][-1])
        encoded = outbox_mod.encode_outbox_summary({"a": 1, "b": 2})
        self.assertEqual(encoded, '{"a":1,"b":2}')


class FulfillmentProcessorTests(unittest.TestCase):
    def test_decode_order_event(self) -> None:
        event = fulfillment_mod.decode_order_event(b'{"order_id":"ord_1","priority":"express","sku":"sku-keyboard","qty":2,"total_cents":25800}')
        self.assertEqual(event.order_id, "ord_1")
        self.assertEqual(event.priority, "express")
        self.assertEqual(event.qty, 2)
        fallback = fulfillment_mod.decode_order_event(b'{"order_id":"ord_2","priority":"teleport","qty":"bad","total_cents":"bad"}')
        self.assertEqual(fallback.priority, "standard")
        self.assertEqual(fallback.qty, 0)
        for bad in (b"not json", b"[]", b'{"priority":"express"}', b'{"order_id":"  "}'):
            with self.assertRaises(fulfillment_mod.OrderEventError):
                fulfillment_mod.decode_order_event(bad)

    def test_fulfill_records_receipt_and_retries(self) -> None:
        state = {"executes": []}

        class FakePg(FakePgClient):
            def execute(self, sql: str) -> str:
                state["executes"].append(sql)
                return "INSERT 0 1"

        responses = [(502, {"ok": False}), (201, {"ok": True, "shipment_id": "shp-ord_1"})]
        calls: list[dict] = []
        sleeps: list[float] = []

        def fake_http(url: str, **kwargs):
            calls.append({"url": url, **kwargs})
            return responses.pop(0)

        processor = fulfillment_mod.FulfillmentProcessor(
            lambda: FakePg(state), fake_http, "http://shipping", max_attempts=3,
            base_delay_s=0.01, sleep=sleeps.append, pid=4242,
        )
        shipment_id = processor.fulfill("ord_1", "express")
        self.assertEqual(shipment_id, "shp-ord_1")
        self.assertEqual(len(calls), 2)
        self.assertEqual(calls[0]["payload"]["priority"], "express")
        self.assertEqual(sleeps, [0.01])
        self.assertEqual(processor.stats["dispatch_retries"], 1)
        self.assertEqual(processor.stats["processed"], 1)
        self.assertIn("INSERT INTO fulfillment_receipts", state["executes"][0])
        self.assertIn("'shp-ord_1'", state["executes"][0])
        self.assertIn("4242", state["executes"][0])

    def test_dispatch_errors(self) -> None:
        processor = fulfillment_mod.FulfillmentProcessor(
            lambda: FakePgClient({"executes": [], "queries": []}),
            lambda url, **kwargs: (400, {}),
            "http://shipping", max_attempts=1, sleep=lambda _: None,
        )
        with self.assertRaises(RuntimeError):
            processor.fulfill("ord_bad", "standard")
        processor2 = fulfillment_mod.FulfillmentProcessor(
            lambda: FakePgClient({"executes": [], "queries": []}),
            lambda url, **kwargs: (201, {"ok": True}),
            "http://shipping", max_attempts=1, sleep=lambda _: None,
        )
        with self.assertRaises(RuntimeError):
            processor2.dispatch("ord_bad", "standard")
        # Network error exhausts attempts.
        def raising(url, **kwargs):
            raise OSError("connection refused")

        processor3 = fulfillment_mod.FulfillmentProcessor(
            lambda: FakePgClient({"executes": [], "queries": []}),
            raising, "http://shipping", max_attempts=2, base_delay_s=0, sleep=lambda _: None,
        )
        with self.assertRaises(RuntimeError):
            processor3.dispatch("ord_x", "standard")
        self.assertEqual(processor3.stats["dispatch_retries"], 1)

    def test_process_message(self) -> None:
        state = {"executes": [], "queries": []}
        processor = fulfillment_mod.FulfillmentProcessor(
            lambda: FakePgClient(state),
            lambda url, **kwargs: (201, {"ok": True, "shipment_id": "shp-ord_1"}),
            "http://shipping", sleep=lambda _: None,
        )
        payload = b'{"order_id":"ord_1","priority":"standard"}'
        self.assertIsNone(processor.process_message("other.subject", payload))
        self.assertEqual(processor.process_message(fulfillment_mod.SUBJECT, payload), "ord_1")
        # Persistence error surfaces as failed message, not a crash.
        class BrokenPg(FakePgClient):
            def execute(self, sql: str) -> str:
                raise PgError({"S": "ERROR", "C": "57P01", "M": "down"})

        broken = fulfillment_mod.FulfillmentProcessor(
            lambda: BrokenPg(state),
            lambda url, **kwargs: (201, {"ok": True, "shipment_id": "shp-ord_2"}),
            "http://shipping", sleep=lambda _: None,
        )
        self.assertIsNone(broken.process_message(fulfillment_mod.SUBJECT, payload))
        self.assertEqual(broken.stats["failed"], 1)
        self.assertEqual(processor.summary()["processed"], 1)


class TelemetryCollectorTests(unittest.TestCase):
    def test_rollups_and_flap_detection(self) -> None:
        now = [0.0]
        calls = []

        def fake_http(url: str, timeout: float = 2.0):
            calls.append(url)
            return (now[0] >= 2.5, "ok")

        collector = telemetry_mod.TelemetryCollector(
            "http://edge", http_ok_fn=fake_http, noise_mode="flap", clock=lambda: now[0],
        )
        ok, detail = collector.sample_once()
        self.assertFalse(ok)
        self.assertEqual(calls[-1], "http://edge/health")
        self.assertEqual(collector.consecutive_failures, 1)
        self.assertFalse(collector.flap_exit_due())
        now[0] = 1.0
        collector.sample_once()
        self.assertFalse(collector.flap_exit_due())
        now[0] = 3.0
        collector.sample_once()
        self.assertTrue(collector.flap_exit_due())
        self.assertTrue(telemetry_mod.should_exit_flap(collector))
        rollup = collector.rollup()
        self.assertEqual(rollup["total"], 3)
        self.assertEqual(rollup["successes"], 1)
        self.assertEqual(rollup["success_rate"], 0.3333)
        self.assertEqual(collector.consecutive_failures, 0)
        buffer = io.StringIO()
        with contextlib.redirect_stdout(buffer):
            collector.log_rollup()
        self.assertIn("telemetry rollup", buffer.getvalue())

    def test_normal_mode_never_flaps_and_empty_rollup(self) -> None:
        now = [0.0]
        collector = telemetry_mod.TelemetryCollector(
            "http://edge", noise_mode="normal", clock=lambda: now[0],
        )
        self.assertEqual(collector.success_rate(), 1.0)
        self.assertEqual(collector.average_latency_ms(), 0.0)
        collector.record(True, 12.5)
        collector.record(False, 7.5)
        now[0] = 10.0
        collector.record(True, 4.0)
        self.assertFalse(collector.flap_exit_due())
        self.assertEqual(collector.rollup()["success_rate"], 0.6667)
        self.assertEqual(collector.average_latency_ms(), 8.0)
        self.assertEqual(collector.elapsed_s, 10.0)


if __name__ == "__main__":
    unittest.main()
