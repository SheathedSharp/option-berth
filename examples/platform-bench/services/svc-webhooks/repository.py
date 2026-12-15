"""Postgres persistence for webhook deliveries."""
from __future__ import annotations

import threading
from typing import Any, Callable

from py_kit.pgwire import PgClient, PgError, sql_quote


class PgWebhookRepository:
    """Stores ingested webhook deliveries in ``webhook_deliveries``."""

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

    def persist_delivery(self, subject: str, order_id: str, signature: str, status: str = "delivered") -> str:
        with self._client() as client:
            return client.execute(
                "INSERT INTO webhook_deliveries (event_subject, order_id, signature, status) VALUES ("
                f"{sql_quote(subject)}, {sql_quote(order_id)}, {sql_quote(signature)}, {sql_quote(status)})"
            )

    def deliveries(self, limit: int = 50) -> list[dict[str, Any]]:
        bounded = max(1, min(int(limit), 500))
        with self._client() as client:
            return client.query(
                "SELECT id, event_subject, order_id, signature, status, delivered_at "
                f"FROM webhook_deliveries ORDER BY delivered_at DESC LIMIT {bounded}"
            )

    def stats(self) -> list[dict[str, Any]]:
        with self._client() as client:
            return client.query(
                "SELECT status, count(*) AS n FROM webhook_deliveries GROUP BY status ORDER BY status"
            )

    def deliveries_for_order(self, order_id: str) -> list[dict[str, Any]]:
        with self._client() as client:
            return client.query(
                "SELECT id, event_subject, order_id, signature, status, delivered_at "
                "FROM webhook_deliveries "
                f"WHERE order_id = {sql_quote(order_id)} ORDER BY delivered_at DESC LIMIT 50"
            )


class MemoryWebhookRepository:
    """In-memory repository mirroring the Postgres API for tests."""

    def __init__(self) -> None:
        self._lock = threading.Lock()
        self._rows: list[dict[str, Any]] = []
        self._next_id = 1
        self.ping_ok = True
        self.fail_with: Exception | None = None

    def _check(self) -> None:
        if self.fail_with is not None:
            raise self.fail_with

    def ping(self) -> bool:
        return self.ping_ok

    def persist_delivery(self, subject: str, order_id: str, signature: str, status: str = "delivered") -> str:
        self._check()
        with self._lock:
            row = {
                "id": self._next_id,
                "event_subject": subject,
                "order_id": order_id,
                "signature": signature,
                "status": status,
                "delivered_at": f"2026-01-01T00:00:{self._next_id:02d}Z",
            }
            self._next_id += 1
            self._rows.append(row)
        return "INSERT 0 1"

    def deliveries(self, limit: int = 50) -> list[dict[str, Any]]:
        self._check()
        with self._lock:
            rows = sorted(self._rows, key=lambda row: row["id"], reverse=True)
            return [dict(row) for row in rows[: max(1, limit)]]

    def stats(self) -> list[dict[str, Any]]:
        self._check()
        counts: dict[str, int] = {}
        with self._lock:
            for row in self._rows:
                counts[row["status"]] = counts.get(row["status"], 0) + 1
        return [{"status": status, "n": str(count)} for status, count in sorted(counts.items())]

    def deliveries_for_order(self, order_id: str) -> list[dict[str, Any]]:
        self._check()
        with self._lock:
            return [dict(row) for row in self._rows if row["order_id"] == order_id]
