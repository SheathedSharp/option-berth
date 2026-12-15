"""Postgres persistence for the inventory stock ledger."""
from __future__ import annotations

import threading
from typing import Any, Callable

from py_kit.pgwire import PgClient, PgError, sql_quote


class PgInventoryRepository:
    """Stock ledger queries against Postgres with one connection per call."""

    def __init__(
        self,
        host: str = "127.0.0.1",
        port: int = 5432,
        database: str = "plat_main",
        *,
        timeout: float = 2.0,
        client_factory: Callable[[], PgClient] | None = None,
    ) -> None:
        self.host = host
        self.port = int(port)
        self.database = database
        self.timeout = float(timeout)
        self._client_factory = client_factory

    def _client(self) -> PgClient:
        if self._client_factory is not None:
            return self._client_factory()
        return PgClient(self.host, self.port, user="plat", database=self.database, timeout=self.timeout)

    def ping(self) -> bool:
        try:
            with self._client() as client:
                return bool(client.ping())
        except (OSError, PgError, ConnectionError):
            return False

    def stock(self) -> list[dict[str, Any]]:
        with self._client() as client:
            return client.query(
                "SELECT sku, warehouse, available, reserved, updated_at "
                "FROM inventory_ledger ORDER BY sku"
            )

    def get_stock(self, sku: str) -> dict[str, Any] | None:
        with self._client() as client:
            rows = client.query(
                "SELECT sku, warehouse, available, reserved, updated_at "
                f"FROM inventory_ledger WHERE sku = {sql_quote(sku)}"
            )
        return rows[0] if rows else None

    def reserve(self, sku: str, qty: int, order_id: str) -> dict[str, Any] | None:
        with self._client() as client:
            rows = client.query(
                "UPDATE inventory_ledger "
                f"SET available = available - {int(qty)}, reserved = reserved + {int(qty)}, updated_at = now() "
                f"WHERE sku = {sql_quote(sku)} AND available >= {int(qty)} "
                "RETURNING available, reserved"
            )
        return rows[0] if rows else None

    def release(self, sku: str, qty: int) -> dict[str, Any] | None:
        with self._client() as client:
            rows = client.query(
                "UPDATE inventory_ledger "
                f"SET available = available + {int(qty)}, reserved = reserved - {int(qty)}, updated_at = now() "
                f"WHERE sku = {sql_quote(sku)} AND reserved >= {int(qty)} "
                "RETURNING available, reserved"
            )
        return rows[0] if rows else None

    def confirm(self, sku: str, qty: int) -> dict[str, Any] | None:
        with self._client() as client:
            rows = client.query(
                "UPDATE inventory_ledger "
                f"SET reserved = reserved - {int(qty)}, updated_at = now() "
                f"WHERE sku = {sql_quote(sku)} AND reserved >= {int(qty)} "
                "RETURNING available, reserved"
            )
        return rows[0] if rows else None

    def adjust(self, sku: str, available_delta: int) -> dict[str, Any] | None:
        with self._client() as client:
            rows = client.query(
                "UPDATE inventory_ledger "
                f"SET available = available + ({int(available_delta)}), updated_at = now() "
                f"WHERE sku = {sql_quote(sku)} AND available + ({int(available_delta)}) >= 0 "
                "RETURNING available, reserved"
            )
        return rows[0] if rows else None

    def low_stock(self, threshold: int) -> list[dict[str, Any]]:
        with self._client() as client:
            return client.query(
                "SELECT sku, warehouse, available, reserved, updated_at "
                f"FROM inventory_ledger WHERE available <= {int(threshold)} ORDER BY available, sku"
            )


class MemoryInventoryRepository:
    """In-memory repository implementing the same ledger semantics for tests."""

    def __init__(self, initial: dict[str, dict[str, Any]] | None = None) -> None:
        self._lock = threading.Lock()
        self._rows: dict[str, dict[str, Any]] = {}
        for sku, row in (initial or {}).items():
            self._rows[sku] = {
                "sku": sku,
                "warehouse": row.get("warehouse", "us-west-1"),
                "available": int(row.get("available", 0)),
                "reserved": int(row.get("reserved", 0)),
                "updated_at": row.get("updated_at", "2026-01-01T00:00:00Z"),
            }
        self.ping_ok = True
        self.fail_with: Exception | None = None

    def ping(self) -> bool:
        return self.ping_ok

    def _check(self) -> None:
        if self.fail_with is not None:
            raise self.fail_with

    def stock(self) -> list[dict[str, Any]]:
        self._check()
        with self._lock:
            return [dict(self._rows[sku]) for sku in sorted(self._rows)]

    def get_stock(self, sku: str) -> dict[str, Any] | None:
        self._check()
        with self._lock:
            row = self._rows.get(sku)
            return dict(row) if row else None

    def reserve(self, sku: str, qty: int, order_id: str) -> list[dict[str, Any]] | None:
        self._check()
        with self._lock:
            row = self._rows.get(sku)
            if row is None or row["available"] < qty:
                return None
            row["available"] -= qty
            row["reserved"] += qty
            return [{"available": row["available"], "reserved": row["reserved"]}]

    def release(self, sku: str, qty: int) -> list[dict[str, Any]] | None:
        self._check()
        with self._lock:
            row = self._rows.get(sku)
            if row is None or row["reserved"] < qty:
                return None
            row["available"] += qty
            row["reserved"] -= qty
            return [{"available": row["available"], "reserved": row["reserved"]}]

    def confirm(self, sku: str, qty: int) -> list[dict[str, Any]] | None:
        self._check()
        with self._lock:
            row = self._rows.get(sku)
            if row is None or row["reserved"] < qty:
                return None
            row["reserved"] -= qty
            return [{"available": row["available"], "reserved": row["reserved"]}]

    def adjust(self, sku: str, available_delta: int) -> list[dict[str, Any]] | None:
        self._check()
        with self._lock:
            row = self._rows.get(sku)
            if row is None or row["available"] + available_delta < 0:
                return None
            row["available"] += available_delta
            return [{"available": row["available"], "reserved": row["reserved"]}]

    def low_stock(self, threshold: int) -> list[dict[str, Any]]:
        self._check()
        with self._lock:
            rows = [
                dict(row) for row in self._rows.values() if row["available"] <= threshold
            ]
        rows.sort(key=lambda row: (row["available"], row["sku"]))
        return rows
