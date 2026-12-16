"""Unit tests for svc-inventory."""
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

from .handlers import InventoryService  # noqa: E402
from .ledger import (  # noqa: E402
    CANONICAL_BASE,
    CheckpointCorrupt,
    InvalidReservationTransition,
    LedgerEntry,
    ReservationBook,
    ReservationConflict,
    ReservationStatus,
    apply_ledger_entries,
    baseline_document,
    canonical_body,
    checkpoint_checksum,
    checkpoint_diagnostic,
    checkpoint_valid,
    read_checkpoint,
    stock_alerts,
    stock_summary,
    verify_checkpoint_file,
    write_baseline_checkpoint,
)
from .repository import MemoryInventoryRepository, PgInventoryRepository  # noqa: E402


def write_checkpoint(path: Path, document: dict) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(json.dumps(document, indent=2) + "\n", encoding="utf-8")


class FakeRedis:
    def __init__(self) -> None:
        self.store: dict[str, str] = {}
        self.ttls: dict[str, int] = {}
        self.fail = False
        self.ping_ok = True

    def __enter__(self) -> "FakeRedis":
        if self.fail:
            raise OSError("redis down")
        return self

    def __exit__(self, *_: object) -> None:
        return None

    def ping(self) -> bool:
        if self.fail:
            raise RedisError("ERR down")
        return self.ping_ok

    def set(self, key: str, value: str, ex: int | None = None) -> bool:
        if self.fail:
            raise OSError("redis down")
        self.store[key] = value
        if ex is not None:
            self.ttls[key] = ex
        return True

    def delete(self, key: str) -> int:
        return 1 if self.store.pop(key, None) is not None else 0


class CheckpointTests(unittest.TestCase):
    def test_canonical_checksum_and_validity(self) -> None:
        document = baseline_document()
        self.assertEqual(document["checksum"], checkpoint_checksum(CANONICAL_BASE))
        self.assertTrue(checkpoint_valid(document))
        self.assertEqual(checkpoint_diagnostic(document), (True, "checksum match"))
        self.assertEqual(canonical_body(document), CANONICAL_BASE)

    def test_invalid_checkpoint_diagnostics(self) -> None:
        cases = [
            (None, "JSON object"),
            ({}, "missing canonical"),
            ({"schema_version": 1, "warehouse": "us-west-1", "sequence": 1001, "status": "clean", "checksum": "bad"}, "checksum mismatch"),
        ]
        for document, needle in cases:
            valid, detail = checkpoint_diagnostic(document)
            self.assertFalse(valid)
            self.assertIn(needle, detail)
        self.assertFalse(checkpoint_valid("not a dict"))
        tampered = baseline_document()
        tampered["sequence"] = 1002
        self.assertFalse(checkpoint_valid(tampered))
        valid, detail = checkpoint_diagnostic(tampered)
        self.assertFalse(valid)
        self.assertIn("checksum mismatch", detail)

    def test_write_baseline_is_idempotent_and_preserves_existing(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp) / ".runtime" / "ledger_checkpoint.json"
            self.assertTrue(write_baseline_checkpoint(path))
            original = path.read_text(encoding="utf-8")
            self.assertFalse(write_baseline_checkpoint(path))
            self.assertEqual(path.read_text(encoding="utf-8"), original)
            ok, detail, document = verify_checkpoint_file(path)
            self.assertTrue(ok, detail)
            self.assertEqual(document["sequence"], 1001)  # type: ignore[index]
            # Corrupt existing file must not be overwritten by baseline writer.
            path.write_text('{"schema_version": 1, "checksum": "corrupt"}', encoding="utf-8")
            self.assertFalse(write_baseline_checkpoint(path))
            ok, detail, _ = verify_checkpoint_file(path)
            self.assertFalse(ok)
            self.assertIn("missing canonical", detail)

    def test_read_checkpoint_errors(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp) / "missing.json"
            ok, detail, _ = verify_checkpoint_file(path)
            self.assertFalse(ok)
            self.assertIn("cannot read", detail)
            path.write_text("not json", encoding="utf-8")
            ok, detail, _ = verify_checkpoint_file(path)
            self.assertFalse(ok)
            self.assertIn("invalid JSON", detail)
            path.write_text("[]", encoding="utf-8")
            document, error = read_checkpoint(path)
            self.assertIsNone(document)
            self.assertIn("JSON object", error)


class ReservationTests(unittest.TestCase):
    def test_reservation_state_machine(self) -> None:
        book = ReservationBook()
        reservation, created = book.reserve("ord_1", "sku-keyboard", 2)
        self.assertTrue(created)
        self.assertEqual(reservation.status, ReservationStatus.PENDING)
        again, created_again = book.reserve("ord_1", "sku-keyboard", 2)
        self.assertFalse(created_again)
        self.assertEqual(again.sequence, reservation.sequence)
        with self.assertRaises(ReservationConflict):
            book.reserve("ord_1", "sku-monitor", 1)
        marked = book.mark_reserved("ord_1")
        self.assertEqual(marked.status, ReservationStatus.RESERVED)
        confirmed = book.confirm("ord_1")
        self.assertEqual(confirmed.status, ReservationStatus.CONFIRMED)
        self.assertEqual(confirmed.history, ["pending->reserved", "reserved->confirmed"])
        with self.assertRaises(InvalidReservationTransition):
            confirmed.transition(ReservationStatus.RELEASED)

    def test_release_expire_discard_and_queries(self) -> None:
        book = ReservationBook()
        book.reserve("ord_1", "sku-keyboard", 1)
        book.mark_reserved("ord_1")
        released = book.release("ord_1")
        self.assertEqual(released.status, ReservationStatus.RELEASED)
        book.reserve("ord_2", "sku-dock", 1)
        expired = book.expire("ord_2")
        self.assertEqual(expired.status, ReservationStatus.EXPIRED)
        book.reserve("ord_3", "sku-stand", 1)
        self.assertEqual(len(book.active()), 1)
        self.assertTrue(book.discard("ord_3"))
        self.assertFalse(book.discard("ord_3"))
        self.assertEqual(book.all(), sorted(book.all(), key=lambda item: item.sequence))
        self.assertEqual(book.get("ord_1").status.value, "released")  # type: ignore[union-attr]
        self.assertIsNone(book.get("missing"))
        with self.assertRaises(KeyError):
            book.confirm("missing")
        data = book.get("ord_1").as_dict()  # type: ignore[union-attr]
        self.assertEqual(data["sku"], "sku-keyboard")
        self.assertEqual(len(data["history"]), 2)

    def test_ledger_entries_and_alerts(self) -> None:
        balances = {"sku-keyboard": {"available": 5, "reserved": 2}}
        updated = apply_ledger_entries(balances, [
            LedgerEntry(sku="sku-keyboard", available_delta=-2, reserved_delta=2, order_id="ord_1"),
            LedgerEntry(sku="sku-dock", available_delta=10),
        ])
        self.assertEqual(updated["sku-keyboard"], {"available": 3, "reserved": 4})
        self.assertEqual(updated["sku-dock"], {"available": 10, "reserved": 0})
        self.assertEqual(balances["sku-keyboard"]["available"], 5)
        with self.assertRaises(ValueError):
            apply_ledger_entries(balances, [LedgerEntry(sku="sku-keyboard", available_delta=-6)])
        with self.assertRaises(ValueError):
            apply_ledger_entries(balances, [LedgerEntry(sku="sku-keyboard", reserved_delta=-3)])
        rows = [
            {"sku": "b", "warehouse": "w", "available": 0, "reserved": 5},
            {"sku": "a", "warehouse": "w", "available": 5, "reserved": 0},
            {"sku": "c", "warehouse": "w", "available": 50, "reserved": 0},
        ]
        alerts = stock_alerts(rows, low_threshold=10)
        self.assertEqual([alert["sku"] for alert in alerts], ["b", "a"])
        self.assertEqual(alerts[0]["severity"], "critical")
        self.assertEqual(alerts[1]["severity"], "low")
        summary = stock_summary(rows)
        self.assertEqual(summary["skus"], 3)
        self.assertEqual(summary["total_available"], 55)
        self.assertEqual(summary["total_reserved"], 5)
        self.assertEqual(summary["utilization"], 0.0833)


class RepositoryTests(unittest.TestCase):
    def test_memory_repository_operations(self) -> None:
        repo = MemoryInventoryRepository({
            "sku-keyboard": {"available": 5, "reserved": 1},
            "sku-dock": {"available": 50},
        })
        self.assertTrue(repo.ping())
        self.assertEqual(len(repo.stock()), 2)
        self.assertEqual(repo.get_stock("sku-keyboard")["available"], 5)  # type: ignore[index]
        self.assertIsNone(repo.get_stock("missing"))
        self.assertEqual(repo.reserve("sku-keyboard", 3, "ord_1"), {"available": 2, "reserved": 4})
        self.assertIsNone(repo.reserve("sku-keyboard", 99, "ord_2"))
        self.assertEqual(repo.release("sku-keyboard", 1), {"available": 3, "reserved": 3})
        self.assertEqual(repo.confirm("sku-keyboard", 1), {"available": 3, "reserved": 2})
        self.assertEqual(repo.adjust("sku-dock", -10), {"available": 40, "reserved": 0})
        self.assertIsNone(repo.adjust("sku-dock", -100))
        self.assertEqual([row["sku"] for row in repo.low_stock(3)], ["sku-keyboard"])
        repo.fail_with = OSError("db down")
        with self.assertRaises(OSError):
            repo.stock()

    def test_pg_repository_sql_and_ping(self) -> None:
        class FakeClient:
            def __init__(self) -> None:
                self.queries: list[str] = []
                self.next_rows: list[dict] = []

            def __enter__(self) -> "FakeClient":
                return self

            def __exit__(self, *_: object) -> None:
                return None

            def ping(self) -> bool:
                return True

            def query(self, sql: str) -> list[dict]:
                self.queries.append(sql)
                return list(self.next_rows)

        client = FakeClient()
        repo = PgInventoryRepository(client_factory=lambda: client)
        self.assertTrue(repo.ping())
        client.next_rows = [{"sku": "sku-keyboard", "warehouse": "us-west-1", "available": "2", "reserved": "3", "updated_at": "now"}]
        self.assertEqual(repo.reserve("sku-keyboard", 2, "ord_1"), client.next_rows[0])
        self.assertIn("available = available - 2", client.queries[-1])
        self.assertIn("RETURNING available, reserved", client.queries[-1])
        self.assertEqual(repo.release("sku-keyboard", 1), client.next_rows[0])
        self.assertIn("available = available + 1", client.queries[-1])
        self.assertEqual(repo.confirm("sku-keyboard", 1), client.next_rows[0])
        self.assertEqual(repo.adjust("sku-keyboard", -3), client.next_rows[0])
        self.assertIn("available + (-3) >= 0", client.queries[-1])
        self.assertEqual(repo.get_stock("sku-keyboard"), client.next_rows[0])
        self.assertEqual(repo.low_stock(5), client.next_rows)
        client.next_rows = []
        self.assertIsNone(repo.reserve("sku-keyboard", 2, "ord_1"))
        self.assertIsNone(repo.get_stock("sku-keyboard"))

        class BrokenClient(FakeClient):
            def ping(self) -> bool:
                raise PgError({"S": "ERROR", "C": "57P01", "M": "shutting down"})

        broken = PgInventoryRepository(client_factory=lambda: BrokenClient())
        self.assertFalse(broken.ping())


class HandlerTests(unittest.TestCase):
    def build_service(self, clock_value: float = 0.0) -> tuple[InventoryService, MemoryInventoryRepository, FakeRedis, Path]:
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        path = Path(tmp.name) / "ledger_checkpoint.json"
        write_checkpoint(path, baseline_document())
        repo = MemoryInventoryRepository({
            "sku-keyboard": {"available": 50, "reserved": 0},
            "sku-dock": {"available": 5, "reserved": 1},
        })
        redis = FakeRedis()
        now = [clock_value]
        service = InventoryService(
            repo, lambda: redis, checkpoint_path=path,
            checkpoint_delay_s=0.8, clock=lambda: now[0],
        )
        self._now = now
        return service, repo, redis, path

    def test_reserve_release_confirm_over_pg_repository_row_shape(self) -> None:
        """The service must work with the row shape PgInventoryRepository returns."""

        class ReturningClient:
            def __init__(self) -> None:
                self.rows: list[dict] = []

            def __enter__(self) -> "ReturningClient":
                return self

            def __exit__(self, *_: object) -> None:
                return None

            def query(self, sql: str) -> list[dict]:
                return list(self.rows)

        client = ReturningClient()
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        path = Path(tmp.name) / "ledger_checkpoint.json"
        write_checkpoint(path, baseline_document())
        service = InventoryService(
            PgInventoryRepository(client_factory=lambda: client), lambda: FakeRedis(),
            checkpoint_path=path, checkpoint_delay_s=0.8, clock=lambda: 0.0,
        )
        client.rows = [{"available": "48", "reserved": "2"}]
        status, reserved = service.reserve({"sku": "sku-keyboard", "qty": 2, "order_id": "ord_pg"})
        self.assertEqual(status, 200, reserved)
        self.assertEqual((reserved["available"], reserved["reserved"]), (48, 2))
        client.rows = [{"available": "50", "reserved": "0"}]
        status, released = service.release({"order_id": "ord_pg"})
        self.assertEqual(status, 200, released)
        self.assertEqual((released["available"], released["reserved"]), (50, 0))
        client.rows = [{"available": "48", "reserved": "2"}]
        self.assertEqual(service.reserve({"sku": "sku-keyboard", "qty": 2, "order_id": "ord_pg2"})[0], 200)
        client.rows = [{"available": "48", "reserved": "0"}]
        self.assertEqual(service.confirm({"order_id": "ord_pg2"})[0], 200)
        client.rows = []
        self.assertEqual(service.reserve({"sku": "sku-keyboard", "qty": 999, "order_id": "ord_pg3"})[0], 409)

    def test_checkpoint_verification_delay_and_failure(self) -> None:
        service, _, _, path = self.build_service()
        service.check_checkpoint()  # not due yet
        self.assertFalse(service.verified)
        self._now[0] = 1.0
        service.check_checkpoint()
        self.assertTrue(service.verified)
        service.check_checkpoint()  # idempotent once verified
        # Corrupt checkpoint triggers CheckpointCorrupt once due.
        write_checkpoint(path, {**CANONICAL_BASE, "checksum": "corrupt"})
        failing = InventoryService(
            MemoryInventoryRepository(), lambda: FakeRedis(), checkpoint_path=path,
            checkpoint_delay_s=0.0, clock=lambda: 0.0,
        )
        with self.assertRaises(CheckpointCorrupt) as raised:
            failing.check_checkpoint()
        self.assertEqual(raised.exception.code, "E_LEDGER_CHECKPOINT_CORRUPT")
        self.assertIn("checksum mismatch", raised.exception.detail)

    def test_stock_reserve_duplicate_and_insufficient(self) -> None:
        service, _, redis, _ = self.build_service()
        status, stock = service.stock()
        self.assertEqual(status, 200)
        self.assertEqual(stock["stock"][0]["sku"], "sku-dock")
        self.assertEqual(stock["stock"][0]["available"], 5)
        status, row = service.stock_for("sku-keyboard")
        self.assertEqual(status, 200)
        self.assertEqual(row["available"], 50)
        self.assertEqual(service.stock_for("missing")[0], 404)

        status, reserved = service.reserve({"sku": "sku-keyboard", "qty": 2, "order_id": "ord_1"})
        self.assertEqual(status, 200)
        self.assertEqual(reserved["available"], 48)
        self.assertEqual(reserved["reserved"], 2)
        self.assertEqual(redis.store["lock:inv:sku-keyboard"], "ord_1")
        # Duplicate reservation returns current stock without decrementing again.
        status, duplicate = service.reserve({"sku": "sku-keyboard", "qty": 2, "order_id": "ord_1"})
        self.assertEqual(status, 200)
        self.assertEqual(duplicate["available"], 48)
        self.assertTrue(duplicate["idempotent"])
        # Conflict on reused order id.
        status, conflict = service.reserve({"sku": "sku-keyboard", "qty": 3, "order_id": "ord_1"})
        self.assertEqual(status, 409)
        self.assertEqual(conflict["error"], "reservation conflict")
        # Insufficient stock.
        status, insufficient = service.reserve({"sku": "sku-dock", "qty": 99, "order_id": "ord_2"})
        self.assertEqual(status, 409)
        self.assertEqual(insufficient["error"], "insufficient stock")
        self.assertIsNone(service.book.get("ord_2"))
        # Invalid payload.
        status, invalid = service.reserve({"sku": "BAD SKU", "qty": 0, "order_id": ""})
        self.assertEqual(status, 400)

    def test_release_confirm_alerts_summary_reservations_metrics(self) -> None:
        service, repo, _, _ = self.build_service()
        service.reserve({"sku": "sku-keyboard", "qty": 2, "order_id": "ord_1"})
        status, released = service.release({"order_id": "ord_1"})
        self.assertEqual(status, 200)
        self.assertEqual(released["available"], 50)
        self.assertEqual(service.release({"order_id": "missing"})[0], 404)
        service.reserve({"sku": "sku-keyboard", "qty": 1, "order_id": "ord_2"})
        status, confirmed = service.confirm({"order_id": "ord_2"})
        self.assertEqual(status, 200)
        self.assertEqual(confirmed["status"], "confirmed")
        self.assertEqual(service.confirm({"order_id": "missing"})[0], 404)
        status, alerts = service.alerts()
        self.assertEqual(status, 200)
        self.assertEqual(alerts["alerts"][0]["sku"], "sku-dock")
        status, summary = service.summary()
        self.assertEqual(status, 200)
        self.assertEqual(summary["summary"]["skus"], 2)
        status, reservations = service.reservations()
        self.assertEqual(status, 200)
        self.assertEqual(len(reservations["reservations"]), 2)
        status, metrics = service.metrics_payload()
        self.assertEqual(status, 200)
        self.assertEqual(metrics["service"], "svc-inventory")

    def test_route_dispatch_and_errors(self) -> None:
        service, repo, redis, _ = self.build_service()
        status, _ = service.route(Request("GET", "/health", {}, b"", {}))
        self.assertEqual(status, 200)
        redis.ping_ok = False
        self.assertEqual(service.health()[0], 503)
        redis.ping_ok = True
        repo.ping_ok = False
        self.assertEqual(service.health()[0], 503)
        repo.ping_ok = True
        status, body = service.route(Request("GET", "/stock/sku-keyboard", {}, b"", {}))
        self.assertEqual(status, 200)
        status, body = service.route(Request("POST", "/reserve", {}, json.dumps({"sku": "sku-keyboard", "qty": 1, "order_id": "ord_9"}).encode(), {}))
        self.assertEqual(status, 200)
        status, body = service.route(Request("POST", "/reserve", {}, b"{bad", {}))
        self.assertEqual(status, 400)
        status, body = service.route(Request("POST", "/reserve", {}, b"[]", {}))
        self.assertEqual(status, 400)
        status, body = service.route(Request("POST", "/release", {}, b"{bad", {}))
        self.assertEqual(status, 400)
        status, body = service.route(Request("POST", "/release", {}, json.dumps({"order_id": "ord_9"}).encode(), {}))
        self.assertEqual(status, 200)
        status, body = service.route(Request("POST", "/confirm", {}, b"[]", {}))
        self.assertEqual(status, 400)
        status, body = service.route(Request("POST", "/confirm", {}, json.dumps({"order_id": "missing"}).encode(), {}))
        self.assertEqual(status, 404)
        status, body = service.route(Request("GET", "/alerts", {}, b"", {}))
        self.assertEqual(status, 200)
        status, body = service.route(Request("GET", "/metrics", {}, b"", {}))
        self.assertEqual(status, 200)
        status, body = service.route(Request("GET", "/nope", {}, b"", {}))
        self.assertEqual(status, 404)

        # Persistence failures surface as 503.
        repo.fail_with = OSError("db down")
        self.assertEqual(service.stock()[0], 503)
        self.assertEqual(service.stock_for("sku-keyboard")[0], 503)
        self.assertEqual(service.reserve({"sku": "sku-keyboard", "qty": 1, "order_id": "ord_10"})[0], 503)
        self.assertEqual(service.alerts()[0], 503)
        self.assertEqual(service.summary()[0], 503)
        repo.fail_with = None
        service.reserve({"sku": "sku-keyboard", "qty": 1, "order_id": "ord_11"})
        repo.fail_with = OSError("db down")
        self.assertEqual(service.release({"order_id": "ord_11"})[0], 503)
        self.assertEqual(service.confirm({"order_id": "ord_11"})[0], 503)
        repo.fail_with = None
        service.book.mark_reserved("ord_11")
        # Redis failures are non-fatal for reserve path.
        redis.fail = True
        self.assertFalse(service._redis_lock("sku-keyboard", "ord_x"))
        self.assertFalse(service._redis_ping())


if __name__ == "__main__":
    unittest.main()
