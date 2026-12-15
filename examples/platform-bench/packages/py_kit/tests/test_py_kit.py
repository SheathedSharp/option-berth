"""Unit tests for py_kit stdlib helpers."""
from __future__ import annotations

import contextlib
import io
import json
import os
import threading
import time
import unittest
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

from py_kit import circuit, logging as kit_logging, metrics, validation
from py_kit.http_client import RetryingJsonClient


class LoggingTests(unittest.TestCase):
    def test_log_event_json_and_timestamps(self) -> None:
        buffer = io.StringIO()
        with contextlib.redirect_stdout(buffer):
            kit_logging.log_event("svc-test", "INFO", "hello", code="X1", count=2)
        record = json.loads(buffer.getvalue().strip())
        self.assertEqual(record["level"], "INFO")
        self.assertEqual(record["service"], "svc-test")
        self.assertEqual(record["code"], "X1")
        self.assertEqual(record["count"], 2)
        self.assertTrue(record["ts"].endswith("Z"))

    def test_chatter_disabled_at_zero(self) -> None:
        handle = kit_logging.start_operational_chatter("svc-test", "0")
        self.assertFalse(handle.active)
        self.assertEqual(handle.interval_ms, 0)
        handle.stop()

    def test_chatter_emits_structured_lines_and_stops(self) -> None:
        buffer = io.StringIO()
        with contextlib.redirect_stdout(buffer), contextlib.redirect_stderr(io.StringIO()):
            handle = kit_logging.start_operational_chatter("svc-chatter", 5, seed=7)
            time.sleep(0.05)
            handle.stop()
        handle.stop()  # idempotent
        self.assertFalse(handle.active)
        lines = [line for line in buffer.getvalue().splitlines() if line]
        self.assertTrue(lines)
        for line in lines:
            record = json.loads(line)
            self.assertEqual(record["service"], "svc-chatter")
            self.assertIn(record["level"], ("DEBUG", "INFO", "WARN"))
            self.assertIn("component", record)

    def test_resolve_interval(self) -> None:
        self.assertEqual(kit_logging.resolve_chatter_interval_ms(150), 150)
        self.assertEqual(kit_logging.resolve_chatter_interval_ms("-1"), 0)
        self.assertEqual(kit_logging.resolve_chatter_interval_ms("nope"), 0)
        self.assertEqual(kit_logging.resolve_chatter_interval_ms(True), 0)
        old = os.environ.get("LOG_NOISE_INTERVAL_MS")
        os.environ["LOG_NOISE_INTERVAL_MS"] = "0"
        try:
            self.assertEqual(kit_logging.resolve_chatter_interval_ms(), 0)
        finally:
            if old is None:
                os.environ.pop("LOG_NOISE_INTERVAL_MS", None)
            else:
                os.environ["LOG_NOISE_INTERVAL_MS"] = old

    def test_throughput_summary(self) -> None:
        buffer = io.StringIO()
        with contextlib.redirect_stdout(buffer):
            kit_logging.log_throughput_summary("svc-test", 2.0, 10, 1)
        record = json.loads(buffer.getvalue().strip())
        self.assertEqual(record["requests_per_s"], 5.0)
        self.assertGreaterEqual(kit_logging.elapsed_ms(time.monotonic()), 0.0)


class CircuitTests(unittest.TestCase):
    def test_breaker_lifecycle(self) -> None:
        now = [0.0]
        breaker = circuit.CircuitBreaker("catalog", failure_threshold=2, recovery_timeout=10, clock=lambda: now[0])
        self.assertEqual(breaker.state, circuit.CircuitState.CLOSED)
        breaker.record_failure()
        self.assertEqual(breaker.state, circuit.CircuitState.CLOSED)
        breaker.record_failure()
        self.assertEqual(breaker.state, circuit.CircuitState.OPEN)
        self.assertFalse(breaker.allow())
        self.assertAlmostEqual(breaker.retry_in(), 10.0)
        with self.assertRaises(circuit.CircuitOpenError):
            breaker.call(lambda: "ok")
        now[0] = 10.5
        self.assertEqual(breaker.state, circuit.CircuitState.HALF_OPEN)
        self.assertTrue(breaker.allow())
        breaker.record_success()
        self.assertEqual(breaker.state, circuit.CircuitState.CLOSED)
        snapshot = breaker.snapshot()
        self.assertEqual(snapshot["state"], "closed")
        self.assertGreaterEqual(snapshot["rejections"], 1)

    def test_half_open_failure_reopens(self) -> None:
        breaker = circuit.CircuitBreaker("payments", failure_threshold=1, recovery_timeout=0.01)
        breaker.trip()
        time.sleep(0.02)
        self.assertTrue(breaker.allow())
        breaker.record_failure()
        self.assertEqual(breaker.state, circuit.CircuitState.OPEN)
        breaker.reset()
        self.assertEqual(breaker.state, circuit.CircuitState.CLOSED)
        self.assertEqual(breaker.call(lambda: 42), 42)

    def test_backoff_and_retry(self) -> None:
        rng = __import__("random").Random(1)
        first = circuit.backoff_delay(0, base_delay=1.0, max_delay=10.0, jitter=0.25, rng=rng)
        self.assertTrue(0.75 <= first <= 1.25)
        capped = circuit.backoff_delay(10, base_delay=1.0, max_delay=4.0, jitter=0.0)
        self.assertEqual(capped, 4.0)
        attempts: list[int] = []
        sleeps: list[float] = []

        def flaky(attempt: int) -> str:
            attempts.append(attempt)
            if attempt < 3:
                raise ConnectionError("transient")
            return "done"

        result = circuit.retry_call(
            flaky, attempts=4, base_delay=0.01, max_delay=0.02,
            retry_on=circuit.is_transient_error, sleep=sleeps.append,
        )
        self.assertEqual(result, "done")
        self.assertEqual(attempts, [1, 2, 3])
        self.assertEqual(len(sleeps), 2)

        permanent_attempts: list[int] = []

        def permanent(attempt: int) -> str:
            permanent_attempts.append(attempt)
            raise ValueError("bad payload")

        with self.assertRaises(ValueError):
            circuit.retry_call(
                permanent, attempts=3, retry_on=circuit.is_transient_error, sleep=sleeps.append,
            )
        self.assertEqual(permanent_attempts, [1])
        self.assertFalse(circuit.is_transient_error(ValueError("x")))
        self.assertTrue(circuit.is_transient_error(TimeoutError("slow")))

    def test_retry_with_breaker(self) -> None:
        breaker = circuit.CircuitBreaker("shipping", failure_threshold=1, recovery_timeout=60)
        calls: list[int] = []

        def failing(attempt: int) -> None:
            calls.append(attempt)
            raise ConnectionError("down")

        with self.assertRaises(circuit.CircuitOpenError):
            circuit.retry_call(failing, attempts=3, retry_on=circuit.is_transient_error,
                               sleep=lambda _: None, breaker=breaker)
        self.assertEqual(calls, [1])
        self.assertEqual(breaker.state, circuit.CircuitState.OPEN)


class MetricsTests(unittest.TestCase):
    def test_registry_counters_gauges_histograms(self) -> None:
        registry = metrics.MetricsRegistry("svc-test")
        registry.increment("requests", 2, {"method": "GET"})
        registry.increment("requests", 1, {"method": "GET"})
        registry.set_gauge("queue_depth", 4)
        for value in (2, 7, 7, 30, 120):
            registry.observe("latency_ms", value, buckets=(5, 10, 50))
        self.assertEqual(registry.counter_value("requests", {"method": "GET"}), 3)
        self.assertEqual(registry.gauge_value("queue_depth"), 4.0)
        snapshot = registry.snapshot()
        self.assertEqual(snapshot["service"], "svc-test")
        histogram = snapshot["histograms"][0]
        self.assertEqual(histogram["count"], 5)
        self.assertEqual(histogram["buckets"]["5"], 1)
        self.assertEqual(histogram["buckets"]["10"], 3)
        self.assertEqual(histogram["buckets"]["+Inf"], 5)
        self.assertEqual(histogram["max"], 120)
        rendered = registry.render_prometheus()
        self.assertIn('requests_total{method="GET"} 3', rendered)
        self.assertIn('latency_ms_bucket{le="+Inf"} 5', rendered)
        self.assertIn("queue_depth 4.0", rendered)

    def test_default_registry(self) -> None:
        metrics.reset_default_registry()
        first = metrics.default_registry("a")
        second = metrics.default_registry("b")
        self.assertIs(first, second)
        first.increment("x")
        self.assertEqual(second.counter_value("x"), 1)
        metrics.reset_default_registry()


class ValidationTests(unittest.TestCase):
    def test_validate_fields(self) -> None:
        specs = {
            "sku": validation.FieldSpec("string", required=True, pattern=validation.SKU_PATTERN),
            "qty": validation.FieldSpec("int", minimum=1, maximum=10),
            "priority": validation.FieldSpec("string", enum=("standard", "express")),
            "flag": validation.FieldSpec("bool"),
            "region": validation.FieldSpec("string", max_length=5),
        }
        validation.validate_fields(
            {"sku": "sku-keyboard", "qty": 2, "priority": "express", "flag": True, "region": "US-CA"}, specs,
        )
        with self.assertRaises(validation.ValidationError) as raised:
            validation.validate_fields(
                {"sku": "BAD SKU", "qty": 0, "priority": "teleport", "flag": "yes", "region": "CALIFORNIA"},
                specs,
            )
        failures = raised.exception.failures
        for field in ("sku", "qty", "priority", "flag", "region"):
            self.assertIn(field, failures)
        with self.assertRaises(validation.ValidationError):
            validation.validate_fields({}, {"sku": validation.FieldSpec("string", required=True)})
        with self.assertRaises(validation.ValidationError):
            validation.validate_fields({"n": 1.5}, {"n": validation.FieldSpec("int")})
        with self.assertRaises(validation.ValidationError):
            validation.validate_fields({"o": []}, {"o": validation.FieldSpec("object")})
        with self.assertRaises(validation.ValidationError):
            validation.validate_fields({"l": {}}, {"l": validation.FieldSpec("list")})

    def test_parse_json_object(self) -> None:
        self.assertEqual(validation.parse_json_object(b'{"a":1}'), {"a": 1})
        for bad in (b"", b"[]", b"{bad", b"x" * 20):
            with self.assertRaises(validation.ValidationError):
                validation.parse_json_object(bad, max_bytes=10)

    def test_domain_validators(self) -> None:
        order = validation.validate_order_payload({"sku": "sku-keyboard", "qty": 2, "promo_code": " promo_save10 "})
        self.assertEqual(order.sku, "sku-keyboard")
        self.assertEqual(order.qty, 2)
        self.assertEqual(order.promo_code, "PROMO_SAVE10")
        self.assertEqual(order.priority, "standard")
        with self.assertRaises(validation.ValidationError):
            validation.validate_order_payload({"sku": "INVALID", "qty": 2})
        self.assertEqual(validation.validate_sku("sku-dock"), "sku-dock")
        self.assertEqual(validation.validate_quantity(3), 3)
        self.assertEqual(validation.validate_region("US-CA"), "US-CA")
        self.assertEqual(validation.validate_region(""), "")
        self.assertEqual(validation.validate_currency("usd"), "USD")
        with self.assertRaises(validation.ValidationError):
            validation.validate_currency("US")
        sku, qty, order_id = validation.validate_reserve_payload({"sku": "sku-dock", "qty": 1, "order_id": "ord_1"})
        self.assertEqual((sku, qty, order_id), ("sku-dock", 1, "ord_1"))
        payment = validation.validate_payment_payload({"order_ref": "ord_1", "amount_cents": 100, "idempotency_key": "k"})
        self.assertEqual(payment["currency"], "USD")
        address = validation.validate_address({
            "line1": "1 Market St", "city": "San Francisco", "region": "US-CA", "postal_code": "94105",
        })
        self.assertEqual(address.country, "US")
        with self.assertRaises(validation.ValidationError):
            validation.validate_address({
                "line1": "x", "city": "SF", "region": "US-CA", "postal_code": "bad",
            })

    def test_error_collector(self) -> None:
        collector = validation.ErrorCollector()
        self.assertIsNone(collector.capture(validation.validate_sku, "BAD"))
        self.assertEqual(collector.capture(validation.validate_quantity, 2), 2)
        with self.assertRaises(validation.ValidationError):
            collector.raise_if_any()
        clean = validation.ErrorCollector()
        clean.raise_if_any()


class _FlakyHandler(BaseHTTPRequestHandler):
    state = {"calls": 0, "mode": "ok", "seen_request_id": ""}

    def do_GET(self) -> None:  # noqa: N802
        type(self).state["calls"] += 1
        type(self).state["seen_request_id"] = self.headers.get("X-Request-Id", "")
        mode = type(self).state["mode"]
        if self.path == "/health":
            self._send(200, {"ok": True})
        elif mode == "fail_once" and type(self).state["calls"] == 1:
            self._send(503, {"ok": False, "error": "try again"})
        elif mode == "always_500":
            self._send(500, {"ok": False})
        else:
            self._send(200, {"ok": True, "path": self.path})

    def do_POST(self) -> None:  # noqa: N802
        length = int(self.headers.get("Content-Length") or 0)
        payload = self.rfile.read(length)
        type(self).state["calls"] += 1
        self._send(201, {"ok": True, "received": json.loads(payload or b"{}")})

    def _send(self, status: int, body: dict) -> None:
        raw = json.dumps(body).encode()
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(raw)))
        self.end_headers()
        self.wfile.write(raw)

    def log_message(self, fmt: str, *args: object) -> None:
        pass


class HttpClientTests(unittest.TestCase):
    def setUp(self) -> None:
        _FlakyHandler.state = {"calls": 0, "mode": "ok", "seen_request_id": ""}
        self.server = ThreadingHTTPServer(("127.0.0.1", 0), _FlakyHandler)
        self.port = self.server.server_address[1]
        self.thread = threading.Thread(target=self.server.serve_forever)
        self.thread.start()
        self.base = f"http://127.0.0.1:{self.port}"

    def tearDown(self) -> None:
        self.server.shutdown()
        self.server.server_close()
        self.thread.join(timeout=2)

    def test_get_post_and_health(self) -> None:
        client = RetryingJsonClient(self.base, timeout=2, max_attempts=2, sleep=lambda _: None)
        response = client.get_json("/items", request_id="req-fixed")
        self.assertEqual(response.status, 200)
        self.assertTrue(response.ok)
        self.assertEqual(response.attempts, 1)
        self.assertEqual(_FlakyHandler.state["seen_request_id"], "req-fixed")
        created = client.post_json("/orders", {"sku": "sku-keyboard"})
        self.assertEqual(created.status, 201)
        self.assertEqual(created.body["received"]["sku"], "sku-keyboard")
        self.assertTrue(client.health())

    def test_retries_5xx_then_succeeds(self) -> None:
        _FlakyHandler.state["mode"] = "fail_once"
        client = RetryingJsonClient(self.base, max_attempts=3, sleep=lambda _: None)
        response = client.get_json("/items")
        self.assertEqual(response.status, 200)
        self.assertEqual(response.attempts, 2)
        self.assertEqual(_FlakyHandler.state["calls"], 2)

    def test_returns_500_after_attempts_and_trips_breaker(self) -> None:
        _FlakyHandler.state["mode"] = "always_500"
        breaker = circuit.CircuitBreaker("flaky", failure_threshold=2, recovery_timeout=60)
        client = RetryingJsonClient(self.base, max_attempts=2, breaker=breaker, sleep=lambda _: None)
        response = client.get_json("/items")
        self.assertEqual(response.status, 500)
        self.assertEqual(response.attempts, 2)
        self.assertEqual(breaker.state, circuit.CircuitState.OPEN)
        with self.assertRaises(circuit.CircuitOpenError):
            client.get_json("/items")

    def test_transport_failure_raises_after_attempts(self) -> None:
        client = RetryingJsonClient(
            "http://127.0.0.1:1", timeout=0.2, max_attempts=2, base_delay=0.001, sleep=lambda _: None,
        )
        with self.assertRaises(OSError):
            client.get_json("/health")


if __name__ == "__main__":
    unittest.main()
