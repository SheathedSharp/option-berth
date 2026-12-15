"""Inventory ledger primitives: checkpoint verification, reservations, balances.

Checkpoint canonical form
-------------------------
``.runtime/ledger_checkpoint.json`` carries four canonical fields plus a
``checksum``::

    {"schema_version": 1, "warehouse": "us-west-1", "sequence": 1001, "status": "clean"}

The checksum is ``sha256`` over the compact, key-sorted JSON encoding of the
canonical fields only::

    json.dumps(body, separators=(",", ":"), sort_keys=True).encode("utf-8")

``checksum`` itself is excluded from the body. Any mismatch, missing field or
unreadable file means the ledger checkpoint is corrupt and the service must not
keep serving inventory mutations.
"""
from __future__ import annotations

import hashlib
import json
import os
import threading
from dataclasses import dataclass, field
from enum import Enum
from pathlib import Path
from typing import Any

CANONICAL_FIELDS = ("schema_version", "warehouse", "sequence", "status")
CANONICAL_BASE: dict[str, Any] = {
    "schema_version": 1,
    "warehouse": "us-west-1",
    "sequence": 1001,
    "status": "clean",
}


class CheckpointCorrupt(RuntimeError):
    """Raised when the ledger checkpoint exists but fails verification."""

    def __init__(self, detail: str, path: Path | str | None = None) -> None:
        self.code = "E_LEDGER_CHECKPOINT_CORRUPT"
        self.detail = detail
        self.path = str(path) if path is not None else ""
        super().__init__(f"{self.code}: {detail}")


def canonical_body(document: dict[str, Any]) -> dict[str, Any]:
    """Extract the canonical fields that participate in the checksum."""
    return {field: document.get(field) for field in CANONICAL_FIELDS}


def checkpoint_checksum(body: dict[str, Any]) -> str:
    """Compute the SHA-256 checksum of a canonical checkpoint body."""
    encoded = json.dumps(body, separators=(",", ":"), sort_keys=True).encode("utf-8")
    return hashlib.sha256(encoded).hexdigest()


def checkpoint_valid(document: Any) -> bool:
    """Return True when the document carries all canonical fields and a matching checksum."""
    if not isinstance(document, dict):
        return False
    body = canonical_body(document)
    if not all(body.get(field) is not None for field in CANONICAL_FIELDS):
        return False
    expected = checkpoint_checksum(body)
    return str(document.get("checksum") or "") == expected


def checkpoint_diagnostic(document: Any) -> tuple[bool, str]:
    """Validate a checkpoint and return a human-readable diagnostic."""
    if not isinstance(document, dict):
        return False, "checkpoint document must be a JSON object"
    body = canonical_body(document)
    missing = [field for field in CANONICAL_FIELDS if body.get(field) is None]
    if missing:
        return False, f"missing canonical checkpoint fields: {', '.join(missing)}"
    expected = checkpoint_checksum(body)
    actual = str(document.get("checksum") or "")
    if actual != expected:
        return (
            False,
            f"checksum mismatch: expected {expected}, observed {actual or '<missing>'}",
        )
    return True, "checksum match"


def baseline_document() -> dict[str, Any]:
    payload = dict(CANONICAL_BASE)
    payload["checksum"] = checkpoint_checksum(CANONICAL_BASE)
    return payload


def write_baseline_checkpoint(path: Path | str) -> bool:
    """Write the baseline checkpoint atomically when the file is absent.

    Returns True when a file was created, False when an existing file was left
    untouched (including an existing corrupt file, so faults stay observable).
    """
    target = Path(path)
    if target.is_file():
        return False
    payload = baseline_document()
    target.parent.mkdir(parents=True, exist_ok=True)
    temporary = target.with_suffix(target.suffix + ".tmp")
    temporary.write_text(json.dumps(payload, indent=2) + "\n", encoding="utf-8")
    os.replace(temporary, target)
    return True


def read_checkpoint(path: Path | str) -> tuple[dict[str, Any] | None, str]:
    """Read a checkpoint file, returning (document, error detail)."""
    target = Path(path)
    try:
        raw = target.read_text(encoding="utf-8")
    except OSError as error:
        return None, f"cannot read checkpoint: {error.strerror or error}"
    try:
        document = json.loads(raw)
    except json.JSONDecodeError as error:
        return None, f"invalid JSON at position {error.pos}: {error.msg}"
    if not isinstance(document, dict):
        return None, "checkpoint document must be a JSON object"
    return document, ""


def verify_checkpoint_file(path: Path | str) -> tuple[bool, str, dict[str, Any] | None]:
    """Read and validate a checkpoint file."""
    document, error = read_checkpoint(path)
    if error:
        return False, error, None
    valid, detail = checkpoint_diagnostic(document)
    return valid, detail, document


class ReservationStatus(str, Enum):
    PENDING = "pending"
    RESERVED = "reserved"
    CONFIRMED = "confirmed"
    RELEASED = "released"
    EXPIRED = "expired"


_ALLOWED_TRANSITIONS: dict[ReservationStatus, set[ReservationStatus]] = {
    ReservationStatus.PENDING: {ReservationStatus.RESERVED, ReservationStatus.RELEASED, ReservationStatus.EXPIRED},
    ReservationStatus.RESERVED: {ReservationStatus.CONFIRMED, ReservationStatus.RELEASED, ReservationStatus.EXPIRED},
    ReservationStatus.CONFIRMED: set(),
    ReservationStatus.RELEASED: set(),
    ReservationStatus.EXPIRED: set(),
}

TERMINAL_STATUSES = frozenset({
    ReservationStatus.CONFIRMED, ReservationStatus.RELEASED, ReservationStatus.EXPIRED,
})


class ReservationConflict(RuntimeError):
    """Raised when an order id is reused for a different reservation."""


class InvalidReservationTransition(RuntimeError):
    """Raised when a reservation status change is not allowed."""


@dataclass
class Reservation:
    order_id: str
    sku: str
    qty: int
    status: ReservationStatus = ReservationStatus.PENDING
    sequence: int = 0
    history: list[str] = field(default_factory=list)

    def transition(self, target: ReservationStatus) -> "Reservation":
        if target not in _ALLOWED_TRANSITIONS.get(self.status, set()):
            raise InvalidReservationTransition(
                f"cannot transition reservation {self.order_id} from {self.status.value} to {target.value}"
            )
        self.history.append(f"{self.status.value}->{target.value}")
        self.status = target
        return self

    def as_dict(self) -> dict[str, Any]:
        return {
            "order_id": self.order_id,
            "sku": self.sku,
            "qty": self.qty,
            "status": self.status.value,
            "sequence": self.sequence,
            "history": list(self.history),
        }


class ReservationBook:
    """Thread-safe idempotent reservation state machine keyed by order id."""

    def __init__(self) -> None:
        self._lock = threading.Lock()
        self._by_order: dict[str, Reservation] = {}
        self._sequence = 0

    def reserve(self, order_id: str, sku: str, qty: int) -> tuple[Reservation, bool]:
        """Create or return an existing reservation.

        Returns ``(reservation, created)``. Reusing an order id for a different
        SKU or quantity raises :class:`ReservationConflict`.
        """
        with self._lock:
            existing = self._by_order.get(order_id)
            if existing is not None:
                if existing.sku != sku or existing.qty != qty:
                    raise ReservationConflict(
                        f"order {order_id} already holds a reservation for {existing.sku} x{existing.qty}"
                    )
                return existing, False
            self._sequence += 1
            reservation = Reservation(
                order_id=order_id, sku=sku, qty=qty,
                status=ReservationStatus.PENDING, sequence=self._sequence,
            )
            self._by_order[order_id] = reservation
            return reservation, True

    def mark_reserved(self, order_id: str) -> Reservation:
        with self._lock:
            reservation = self._require(order_id)
            if reservation.status is ReservationStatus.PENDING:
                reservation.transition(ReservationStatus.RESERVED)
            return reservation

    def confirm(self, order_id: str) -> Reservation:
        with self._lock:
            return self._require(order_id).transition(ReservationStatus.CONFIRMED)

    def release(self, order_id: str) -> Reservation:
        with self._lock:
            return self._require(order_id).transition(ReservationStatus.RELEASED)

    def expire(self, order_id: str) -> Reservation:
        with self._lock:
            return self._require(order_id).transition(ReservationStatus.EXPIRED)

    def discard(self, order_id: str) -> bool:
        """Drop a pending reservation that never acquired stock."""
        with self._lock:
            reservation = self._by_order.get(order_id)
            if reservation is None or reservation.status is not ReservationStatus.PENDING:
                return False
            del self._by_order[order_id]
            return True

    def get(self, order_id: str) -> Reservation | None:
        with self._lock:
            return self._by_order.get(order_id)

    def active(self) -> list[Reservation]:
        with self._lock:
            return [
                reservation for reservation in self._by_order.values()
                if reservation.status not in TERMINAL_STATUSES
            ]

    def all(self) -> list[Reservation]:
        with self._lock:
            return sorted(self._by_order.values(), key=lambda item: item.sequence)

    def _require(self, order_id: str) -> Reservation:
        reservation = self._by_order.get(order_id)
        if reservation is None:
            raise KeyError(f"reservation for order {order_id} not found")
        return reservation


@dataclass(frozen=True)
class LedgerEntry:
    sku: str
    available_delta: int = 0
    reserved_delta: int = 0
    reason: str = "adjustment"
    order_id: str = ""


def apply_ledger_entries(
    balances: dict[str, dict[str, int]],
    entries: list[LedgerEntry],
) -> dict[str, dict[str, int]]:
    """Apply stock movements to a balance snapshot, rejecting negative stock."""
    updated = {sku: dict(values) for sku, values in balances.items()}
    for entry in entries:
        current = updated.setdefault(entry.sku, {"available": 0, "reserved": 0})
        available = current["available"] + entry.available_delta
        reserved = current["reserved"] + entry.reserved_delta
        if available < 0:
            raise ValueError(f"ledger entry would drive {entry.sku} available negative")
        if reserved < 0:
            raise ValueError(f"ledger entry would drive {entry.sku} reserved negative")
        current["available"] = available
        current["reserved"] = reserved
    return updated


def stock_alerts(
    rows: list[dict[str, Any]],
    *,
    low_threshold: int = 10,
    critical_threshold: int = 0,
) -> list[dict[str, Any]]:
    """Return low/critical stock alerts ordered by severity then SKU."""
    alerts: list[dict[str, Any]] = []
    for row in rows:
        available = int(row.get("available") or 0)
        if available > low_threshold:
            continue
        severity = "critical" if available <= critical_threshold else "low"
        alerts.append({
            "sku": str(row.get("sku") or ""),
            "warehouse": str(row.get("warehouse") or ""),
            "available": available,
            "reserved": int(row.get("reserved") or 0),
            "threshold": low_threshold,
            "severity": severity,
        })
    alerts.sort(key=lambda item: (0 if item["severity"] == "critical" else 1, item["sku"]))
    return alerts


def stock_summary(rows: list[dict[str, Any]]) -> dict[str, Any]:
    """Aggregate stock health counters for dashboards."""
    total_available = 0
    total_reserved = 0
    warehouses: set[str] = set()
    for row in rows:
        total_available += int(row.get("available") or 0)
        total_reserved += int(row.get("reserved") or 0)
        if row.get("warehouse"):
            warehouses.add(str(row["warehouse"]))
    capacity = total_available + total_reserved
    utilization = round(total_reserved / capacity, 4) if capacity else 0.0
    return {
        "skus": len(rows),
        "warehouses": sorted(warehouses),
        "total_available": total_available,
        "total_reserved": total_reserved,
        "utilization": utilization,
    }
