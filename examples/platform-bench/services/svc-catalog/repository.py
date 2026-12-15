"""Postgres repository for catalog reads."""
from __future__ import annotations

from dataclasses import dataclass
from typing import Any, Callable

from py_kit.pgwire import PgClient, PgError, sql_quote

REQUIRED_SCHEMA_MIGRATIONS = 5
ITEM_COLUMNS = "sku, name, category, price_cents, currency, active"
SORT_COLUMNS = {
    "sku": "sku",
    "name": "name",
    "price_asc": "price_cents ASC",
    "price_desc": "price_cents DESC",
    "category": "category",
}


@dataclass(frozen=True)
class CatalogItem:
    sku: str
    name: str
    category: str
    price_cents: int
    currency: str = "USD"
    active: bool = True

    def as_dict(self) -> dict[str, Any]:
        return {
            "sku": self.sku,
            "name": self.name,
            "category": self.category,
            "price_cents": self.price_cents,
            "currency": self.currency,
            "active": self.active,
        }


def row_to_item(row: dict[str, Any]) -> CatalogItem:
    active_raw = row.get("active")
    if isinstance(active_raw, bool):
        active = active_raw
    else:
        active = str(active_raw).lower() in ("t", "true", "1", "yes")
    try:
        price = int(row.get("price_cents") or 0)
    except (TypeError, ValueError):
        price = 0
    return CatalogItem(
        sku=str(row.get("sku") or ""),
        name=str(row.get("name") or ""),
        category=str(row.get("category") or ""),
        price_cents=price,
        currency=str(row.get("currency") or "USD"),
        active=active,
    )


class PgCatalogRepository:
    """Executes catalog queries against Postgres with one connection per call."""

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

    def migrations_ready(self) -> bool:
        try:
            with self._client() as client:
                rows = client.query("SELECT count(*) AS n FROM schema_migrations")
            return int(rows[0]["n"] or 0) >= REQUIRED_SCHEMA_MIGRATIONS
        except (OSError, PgError, ValueError, KeyError, IndexError):
            return False

    def list_items(self) -> list[CatalogItem]:
        with self._client() as client:
            rows = client.query(
                f"SELECT {ITEM_COLUMNS} FROM catalog_items WHERE active = TRUE ORDER BY sku"
            )
        return [row_to_item(row) for row in rows]

    def get_item(self, sku: str) -> CatalogItem | None:
        with self._client() as client:
            rows = client.query(
                f"SELECT {ITEM_COLUMNS} FROM catalog_items "
                f"WHERE sku = {sql_quote(sku)} AND active = TRUE"
            )
        if not rows:
            return None
        return row_to_item(rows[0])

    def facets(self) -> list[dict[str, Any]]:
        with self._client() as client:
            rows = client.query(
                "SELECT category, count(*) AS items, min(price_cents) AS min_price_cents, "
                "max(price_cents) AS max_price_cents FROM catalog_items "
                "WHERE active = TRUE GROUP BY category ORDER BY category"
            )
        out: list[dict[str, Any]] = []
        for row in rows:
            try:
                items = int(row.get("items") or 0)
            except (TypeError, ValueError):
                items = 0
            out.append({
                "category": str(row.get("category") or ""),
                "items": items,
                "min_price_cents": int(row.get("min_price_cents") or 0),
                "max_price_cents": int(row.get("max_price_cents") or 0),
            })
        return out

    def search(
        self,
        query: str = "",
        *,
        category: str = "",
        sort: str = "sku",
        limit: int = 50,
    ) -> list[CatalogItem]:
        """Search active items by name substring and optional category."""
        clauses = ["active = TRUE"]
        if query:
            escaped = query.replace("'", "''").replace("%", "\\%").replace("_", "\\_")
            clauses.append(f"name ILIKE {sql_quote('%' + escaped + '%')}")
        if category:
            clauses.append(f"category = {sql_quote(category)}")
        order = SORT_COLUMNS.get(sort, "sku")
        bounded = max(1, min(int(limit), 200))
        with self._client() as client:
            rows = client.query(
                f"SELECT {ITEM_COLUMNS} FROM catalog_items WHERE {' AND '.join(clauses)} "
                f"ORDER BY {order} LIMIT {bounded}"
            )
        return [row_to_item(row) for row in rows]
