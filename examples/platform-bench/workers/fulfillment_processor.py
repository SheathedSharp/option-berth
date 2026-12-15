"""Fulfillment processor: decode order events, dispatch shipments, record receipts."""
from __future__ import annotations

import json
import os
import time
from dataclasses import dataclass
from typing import Any, Callable

from py_kit.logging import log_event
from py_kit.pgwire import PgError, sql_quote

NAME = "worker-fulfillment"
SUBJECT = "meridian.orders.created"
ALLOWED_PRIORITIES = ("standard", "express", "wholesale")


class OrderEventError(ValueError):
    """Raised when an orders.created payload cannot be decoded."""


@dataclass(frozen=True)
class OrderEvent:
    order_id: str
    priority: str = "standard"
    sku: str = ""
    qty: int = 0
    total_cents: int = 0


def decode_order_event(payload: bytes) -> OrderEvent:
    try:
        record = json.loads(payload.decode("utf-8"))
    except (json.JSONDecodeError, UnicodeDecodeError) as error:
        raise OrderEventError(f"invalid json payload: {error}") from error
    if not isinstance(record, dict):
        raise OrderEventError("payload must be a JSON object")
    order_id = str(record.get("order_id") or "").strip()
    if not order_id:
        raise OrderEventError("order_id is required")
    priority = str(record.get("priority") or "standard").strip().lower()
    if priority not in ALLOWED_PRIORITIES:
        priority = "standard"
    try:
        qty = int(record.get("qty") or 0)
    except (TypeError, ValueError):
        qty = 0
    try:
        total = int(record.get("total_cents") or 0)
    except (TypeError, ValueError):
        total = 0
    return OrderEvent(
        order_id=order_id, priority=priority, sku=str(record.get("sku") or ""),
        qty=qty, total_cents=total,
    )


class FulfillmentProcessor:
    """Calls svc-shipping /dispatch and persists an idempotent receipt."""

    def __init__(
        self,
        pg_factory: Callable[[], Any],
        http_json: Callable[..., tuple[int, Any]],
        shipping_url: str,
        *,
        max_attempts: int = 3,
        base_delay_s: float = 0.05,
        sleep: Callable[[float], None] = time.sleep,
        logger: Callable[..., None] = log_event,
        pid: int | None = None,
    ) -> None:
        self._pg_factory = pg_factory
        self._http_json = http_json
        self.shipping_url = shipping_url.rstrip("/")
        self.max_attempts = max(1, int(max_attempts))
        self.base_delay_s = max(0.0, float(base_delay_s))
        self._sleep = sleep
        self._log = logger
        self._pid = os.getpid() if pid is None else pid
        self.stats = {"processed": 0, "failed": 0, "dispatch_retries": 0}

    def dispatch(self, order_id: str, priority: str) -> dict[str, Any]:
        """Call shipping dispatch with retry on transient failures."""
        last_error: Exception | None = None
        for attempt in range(1, self.max_attempts + 1):
            try:
                status, body = self._http_json(
                    f"{self.shipping_url}/dispatch",
                    method="POST",
                    payload={"order_id": order_id, "priority": priority or "standard"},
                    timeout=3.0,
                )
            except OSError as error:
                last_error = error
                status, body = 0, {}
            if status in (200, 201):
                if not isinstance(body, dict) or not body.get("shipment_id"):
                    raise RuntimeError("shipping response missing shipment_id")
                return body
            if status == 400:
                raise RuntimeError("shipping rejected dispatch: status 400")
            if status != 409 and status < 500 and status != 0:
                raise RuntimeError(f"shipping answered {status}")
            last_error = RuntimeError(f"shipping answered {status}")
            if attempt < self.max_attempts:
                self.stats["dispatch_retries"] += 1
                self._sleep(self.base_delay_s * attempt)
        assert last_error is not None
        raise RuntimeError(str(last_error))

    def record_receipt(self, order_id: str, shipment_id: str) -> None:
        with self._pg_factory() as client:
            client.execute(
                "INSERT INTO fulfillment_receipts (order_id, shipment_id, worker_pid) VALUES ("
                f"{sql_quote(order_id)}, {sql_quote(shipment_id)}, {int(self._pid)}) "
                "ON CONFLICT (order_id) DO NOTHING"
            )

    def fulfill(self, order_id: str, priority: str) -> str:
        body = self.dispatch(order_id, priority)
        shipment_id = str(body.get("shipment_id") or "")
        self.record_receipt(order_id, shipment_id)
        self.stats["processed"] += 1
        return shipment_id

    def process_message(self, subject: str, payload: bytes) -> str | None:
        if subject != SUBJECT:
            return None
        event = decode_order_event(payload)
        try:
            shipment_id = self.fulfill(event.order_id, event.priority)
        except (RuntimeError, PgError, OSError) as error:
            self.stats["failed"] += 1
            self._log(NAME, "WARN", "fulfillment failed", order_id=event.order_id, error=str(error))
            return None
        return event.order_id

    def summary(self) -> dict[str, int]:
        return dict(self.stats)
