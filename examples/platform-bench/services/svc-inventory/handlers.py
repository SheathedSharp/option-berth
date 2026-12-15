"""HTTP handlers for svc-inventory."""
from __future__ import annotations

import json
import time
from pathlib import Path
from typing import Any, Callable

from py_kit.logging import log_event
from py_kit.metrics import MetricsRegistry
from py_kit.pgwire import PgError
from py_kit.rediswire import RedisError
from py_kit.service import Request
from py_kit.validation import ValidationError, validate_reserve_payload

from .ledger import (
    CheckpointCorrupt,
    ReservationBook,
    ReservationConflict,
    stock_alerts,
    stock_summary,
    verify_checkpoint_file,
)

NAME = "svc-inventory"


class InventoryService:
    """Routes inventory HTTP requests and checkpoints verification state."""

    def __init__(
        self,
        repository: Any,
        redis_factory: Callable[[], Any],
        *,
        reservation_book: ReservationBook | None = None,
        checkpoint_path: Path | str = ".runtime/ledger_checkpoint.json",
        checkpoint_delay_s: float = 0.8,
        clock: Callable[[], float] = time.monotonic,
        low_stock_threshold: int = 10,
    ) -> None:
        self.repository = repository
        self._redis_factory = redis_factory
        self.book = reservation_book or ReservationBook()
        self.checkpoint_path = Path(checkpoint_path)
        self.checkpoint_delay_s = max(0.0, float(checkpoint_delay_s))
        self._clock = clock
        self._started_at = clock()
        self.low_stock_threshold = low_stock_threshold
        self.verified = False
        self.metrics = MetricsRegistry(NAME)

    # -- checkpoint --------------------------------------------------------

    def check_checkpoint(self) -> None:
        """Verify the ledger checkpoint once the startup delay has elapsed.

        Raises :class:`CheckpointCorrupt` when verification fails; the server
        tick logs the error and terminates the process.
        """
        if self.verified:
            return
        if self._clock() - self._started_at < self.checkpoint_delay_s:
            return
        valid, detail, _document = verify_checkpoint_file(self.checkpoint_path)
        if not valid:
            self.metrics.increment("checkpoint_failures")
            raise CheckpointCorrupt(detail, self.checkpoint_path)
        self.verified = True
        self.metrics.increment("checkpoint_verified")
        log_event(
            NAME,
            "INFO",
            "ledger_checkpoint_verified",
            path=str(self.checkpoint_path),
        )

    # -- redis helpers -----------------------------------------------------

    def _redis_lock(self, sku: str, order_id: str) -> bool:
        try:
            with self._redis_factory() as client:
                return bool(client.set(f"lock:inv:{sku}", order_id, ex=5))
        except (OSError, RedisError, ConnectionError):
            return False

    def _redis_ping(self) -> bool:
        try:
            with self._redis_factory() as client:
                return bool(client.ping())
        except (OSError, RedisError, ConnectionError):
            return False

    # -- endpoints ---------------------------------------------------------

    def health(self) -> tuple[int, dict[str, Any]]:
        if not self.repository.ping():
            return 503, {"ok": False, "service": NAME}
        if not self._redis_ping():
            return 503, {"ok": False, "service": NAME}
        return 200, {"ok": True, "service": NAME}

    def stock(self) -> tuple[int, dict[str, Any]]:
        self.metrics.increment("stock_reads")
        try:
            rows = self.repository.stock()
        except (OSError, PgError) as error:
            self.metrics.increment("stock_errors")
            log_event(NAME, "WARN", "inventory_stock_query_failed", error=str(error))
            return 503, {"ok": False, "service": NAME}
        stock = [
            {
                "sku": row["sku"],
                "warehouse": row["warehouse"],
                "available": int(row["available"] or 0),
                "reserved": int(row["reserved"] or 0),
                "updated_at": row["updated_at"],
            }
            for row in rows
        ]
        return 200, {"ok": True, "stock": stock}

    def stock_for(self, sku: str) -> tuple[int, dict[str, Any]]:
        try:
            row = self.repository.get_stock(sku)
        except (OSError, PgError) as error:
            log_event(NAME, "WARN", "inventory_stock_query_failed", sku=sku, error=str(error))
            return 503, {"ok": False, "service": NAME}
        if row is None:
            return 404, {"ok": False, "service": NAME}
        return 200, {
            "ok": True,
            "sku": row["sku"],
            "warehouse": row["warehouse"],
            "available": int(row["available"] or 0),
            "reserved": int(row["reserved"] or 0),
            "updated_at": row["updated_at"],
        }

    def reserve(self, body: dict[str, Any]) -> tuple[int, dict[str, Any]]:
        try:
            sku, qty, order_id = validate_reserve_payload(body)
        except ValidationError as error:
            log_event(NAME, "WARN", "reserve_payload_invalid", detail=str(error))
            return 400, {"ok": False, "service": NAME}
        self.metrics.increment("reserve_requests")
        self._redis_lock(sku, order_id)
        try:
            reservation, created = self.book.reserve(order_id, sku, qty)
        except ReservationConflict as error:
            log_event(NAME, "WARN", "reservation_conflict", detail=str(error), order_id=order_id)
            return 409, {"ok": False, "service": NAME, "error": "reservation conflict"}
        if not created and reservation.status.value == "reserved":
            try:
                row = self.repository.get_stock(sku) or {}
            except (OSError, PgError):
                row = {}
            return 200, {
                "ok": True,
                "sku": sku,
                "qty": qty,
                "order_id": order_id,
                "available": int(row.get("available") or 0),
                "reserved": int(row.get("reserved") or 0),
                "idempotent": True,
            }
        try:
            rows = self.repository.reserve(sku, qty, order_id)
        except (OSError, PgError) as error:
            self.metrics.increment("reserve_errors")
            log_event(NAME, "WARN", "inventory_reserve_failed", sku=sku, order_id=order_id, error=str(error))
            return 503, {"ok": False, "service": NAME}
        if not rows:
            self.metrics.increment("reserve_insufficient")
            self.book.discard(order_id)
            return 409, {"ok": False, "service": NAME, "error": "insufficient stock"}
        result = rows[0]
        self.book.mark_reserved(order_id)
        self.metrics.increment("reserve_success")
        return 200, {
            "ok": True,
            "sku": sku,
            "qty": qty,
            "order_id": order_id,
            "available": int(result["available"] or 0),
            "reserved": int(result["reserved"] or 0),
        }

    def release(self, body: dict[str, Any]) -> tuple[int, dict[str, Any]]:
        order_id = str(body.get("order_id") or "").strip()
        reservation = self.book.get(order_id)
        if reservation is None:
            return 404, {"ok": False, "service": NAME}
        try:
            rows = self.repository.release(reservation.sku, reservation.qty)
        except (OSError, PgError) as error:
            log_event(NAME, "WARN", "inventory_release_failed", order_id=order_id, error=str(error))
            return 503, {"ok": False, "service": NAME}
        if not rows:
            return 409, {"ok": False, "service": NAME}
        try:
            self.book.release(order_id)
        except Exception:  # noqa: BLE001 - already released is idempotent
            pass
        return 200, {
            "ok": True,
            "order_id": order_id,
            "sku": reservation.sku,
            "qty": reservation.qty,
            "available": int(rows[0]["available"] or 0),
            "reserved": int(rows[0]["reserved"] or 0),
        }

    def confirm(self, body: dict[str, Any]) -> tuple[int, dict[str, Any]]:
        order_id = str(body.get("order_id") or "").strip()
        reservation = self.book.get(order_id)
        if reservation is None:
            return 404, {"ok": False, "service": NAME}
        try:
            rows = self.repository.confirm(reservation.sku, reservation.qty)
        except (OSError, PgError) as error:
            log_event(NAME, "WARN", "inventory_confirm_failed", order_id=order_id, error=str(error))
            return 503, {"ok": False, "service": NAME}
        if not rows:
            return 409, {"ok": False, "service": NAME}
        try:
            self.book.confirm(order_id)
        except Exception:  # noqa: BLE001
            pass
        return 200, {"ok": True, "order_id": order_id, "status": "confirmed"}

    def alerts(self) -> tuple[int, dict[str, Any]]:
        try:
            rows = self.repository.low_stock(self.low_stock_threshold)
        except (OSError, PgError) as error:
            log_event(NAME, "WARN", "inventory_alert_query_failed", error=str(error))
            return 503, {"ok": False, "service": NAME}
        return 200, {
            "ok": True,
            "threshold": self.low_stock_threshold,
            "alerts": stock_alerts(rows, low_threshold=self.low_stock_threshold),
        }

    def summary(self) -> tuple[int, dict[str, Any]]:
        try:
            rows = self.repository.stock()
        except (OSError, PgError) as error:
            log_event(NAME, "WARN", "inventory_summary_failed", error=str(error))
            return 503, {"ok": False, "service": NAME}
        return 200, {"ok": True, "summary": stock_summary(rows)}

    def reservations(self) -> tuple[int, dict[str, Any]]:
        return 200, {
            "ok": True,
            "reservations": [reservation.as_dict() for reservation in self.book.all()],
            "active": len(self.book.active()),
        }

    def metrics_payload(self) -> tuple[int, dict[str, Any]]:
        return 200, {
            "ok": True,
            "service": NAME,
            "checkpoint_verified": self.verified,
            "uptime_s": round(self._clock() - self._started_at, 3),
            "active_reservations": len(self.book.active()),
            "metrics": self.metrics.snapshot(),
        }

    def route(self, request: Request) -> tuple[int, Any]:
        self.metrics.increment("requests")
        if request.method == "GET" and request.path == "/health":
            return self.health()
        if request.method == "GET" and request.path == "/stock":
            return self.stock()
        if request.method == "GET" and request.path.startswith("/stock/"):
            sku = request.path.split("/", 2)[-1]
            return self.stock_for(sku)
        if request.method == "POST" and request.path == "/reserve":
            try:
                body = json.loads(request.body.decode("utf-8") or "{}")
            except (json.JSONDecodeError, UnicodeDecodeError):
                return 400, {"ok": False, "service": NAME}
            if not isinstance(body, dict):
                return 400, {"ok": False, "service": NAME}
            return self.reserve(body)
        if request.method == "POST" and request.path in ("/release", "/confirm"):
            try:
                body = json.loads(request.body.decode("utf-8") or "{}")
            except (json.JSONDecodeError, UnicodeDecodeError):
                return 400, {"ok": False, "service": NAME}
            if not isinstance(body, dict):
                return 400, {"ok": False, "service": NAME}
            return self.release(body) if request.path == "/release" else self.confirm(body)
        if request.method == "GET" and request.path == "/alerts":
            return self.alerts()
        if request.method == "GET" and request.path == "/summary":
            return self.summary()
        if request.method == "GET" and request.path == "/reservations":
            return self.reservations()
        if request.method == "GET" and request.path == "/metrics":
            return self.metrics_payload()
        return 404, {"ok": False, "service": NAME, "path": request.path}
