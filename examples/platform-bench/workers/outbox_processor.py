"""Outbox batch claim/publish/dead-letter processor for worker-outbox."""
from __future__ import annotations

import json
import time
from dataclasses import dataclass
from typing import Any, Callable

from py_kit.logging import log_event
from py_kit.natswire import NatsError
from py_kit.pgwire import PgError

NAME = "worker-outbox"


@dataclass
class OutboxRow:
    id: int
    subject: str
    payload: str
    attempts: int = 0

    def payload_bytes(self) -> bytes:
        return self.payload.encode("utf-8")


class OutboxProcessor:
    """Claims unpublished outbox rows, publishes them and tracks failures.

    The base schema (migration 004) exposes ``id, subject, payload,
    published_at``. Migration 006 adds ``attempts, last_error,
    dead_lettered_at``; the processor detects the extended schema once and
    falls back to in-memory attempt bookkeeping when it is not present yet.
    """

    def __init__(
        self,
        pg_factory: Callable[[], Any],
        *,
        batch_size: int = 20,
        max_attempts: int = 5,
        logger: Callable[..., None] = log_event,
    ) -> None:
        self._pg_factory = pg_factory
        self.batch_size = max(1, int(batch_size))
        self.max_attempts = max(1, int(max_attempts))
        self._log = logger
        self._extended_schema: bool | None = None
        self._memory_attempts: dict[int, int] = {}
        self._memory_dead_letters: set[int] = set()
        self.stats = {"claimed": 0, "published": 0, "failed": 0, "dead_lettered": 0, "batches": 0}

    def _query(self, sql: str) -> list[dict[str, Any]]:
        with self._pg_factory() as client:
            return client.query(sql)

    def _execute(self, sql: str) -> str:
        with self._pg_factory() as client:
            return client.execute(sql)

    def claim_batch(self) -> list[OutboxRow]:
        if self._extended_schema is not False:
            sql = (
                "SELECT id, subject, payload, attempts FROM outbox_events "
                "WHERE published_at IS NULL AND dead_lettered_at IS NULL "
                f"AND attempts < {self.max_attempts} ORDER BY id ASC LIMIT {self.batch_size}"
            )
            try:
                rows = self._query(sql)
                self._extended_schema = True
            except PgError as error:
                if "column" not in str(error).lower() and "42703" not in str(error):
                    raise
                self._extended_schema = False
                rows = None
            if rows is not None:
                return [self._row(row) for row in rows]
        sql = (
            "SELECT id, subject, payload FROM outbox_events "
            f"WHERE published_at IS NULL ORDER BY id ASC LIMIT {self.batch_size}"
        )
        rows = self._query(sql)
        claimed: list[OutboxRow] = []
        for row in rows:
            row_id = int(row["id"])
            if row_id in self._memory_dead_letters:
                continue
            claimed.append(OutboxRow(
                id=row_id, subject=str(row["subject"] or ""), payload=str(row["payload"] or ""),
                attempts=self._memory_attempts.get(row_id, 0),
            ))
        return claimed

    def _row(self, row: dict[str, Any]) -> OutboxRow:
        try:
            attempts = int(row.get("attempts") or 0)
        except (TypeError, ValueError):
            attempts = 0
        return OutboxRow(
            id=int(row["id"]), subject=str(row.get("subject") or ""),
            payload=str(row.get("payload") or ""), attempts=attempts,
        )

    def mark_published(self, row: OutboxRow) -> None:
        if self._extended_schema:
            self._execute(
                "UPDATE outbox_events SET published_at = now(), attempts = attempts + 1 "
                f"WHERE id = {int(row.id)}"
            )
            return
        self._execute(f"UPDATE outbox_events SET published_at = now() WHERE id = {int(row.id)}")

    def record_failure(self, row: OutboxRow, error: Exception) -> bool:
        """Record a publish failure; returns True when the row is dead-lettered."""
        attempts = row.attempts + 1
        dead_letter = attempts >= self.max_attempts
        message = f"{type(error).__name__}: {error}"
        if self._extended_schema:
            if dead_letter:
                self._execute(
                    "UPDATE outbox_events SET attempts = attempts + 1, "
                    f"last_error = {_sql_quote(message)}, dead_lettered_at = now() WHERE id = {int(row.id)}"
                )
            else:
                self._execute(
                    "UPDATE outbox_events SET attempts = attempts + 1, "
                    f"last_error = {_sql_quote(message)} WHERE id = {int(row.id)}"
                )
        else:
            self._memory_attempts[row.id] = attempts
            if dead_letter:
                self._memory_dead_letters.add(row.id)
        self.stats["failed"] += 1
        if dead_letter:
            self.stats["dead_lettered"] += 1
            self._log(
                NAME, "WARN", "outbox event dead-lettered",
                event_id=row.id, subject=row.subject, attempts=attempts, error=message,
                code="W_OUTBOX_DEAD_LETTER",
            )
        return dead_letter

    def publish_batch(self, nats: Any) -> dict[str, int]:
        """Claim one batch and publish each row; returns per-batch counters."""
        rows = self.claim_batch()
        result = {"claimed": len(rows), "published": 0, "failed": 0, "dead_lettered": 0}
        self.stats["claimed"] += len(rows)
        self.stats["batches"] += 1
        for row in rows:
            try:
                nats.publish(row.subject, row.payload_bytes())
                self.mark_published(row)
            except (OSError, NatsError, PgError, ConnectionError) as error:
                if isinstance(error, NatsError) or isinstance(error, (OSError, ConnectionError)):
                    # A connection-level failure affects the whole batch; let
                    # the worker reconnect before trying further rows.
                    self.record_failure(row, error)
                    result["failed"] += 1
                    raise
                dead = self.record_failure(row, error)
                result["failed"] += 1
                if dead:
                    result["dead_lettered"] += 1
                continue
            result["published"] += 1
            self.stats["published"] += 1
        return result

    def decode_dead_letter_preview(self) -> list[dict[str, Any]]:
        """Return rows currently skipped as dead letters in fallback mode."""
        return [
            {"event_id": event_id, "attempts": self._memory_attempts.get(event_id, 0)}
            for event_id in sorted(self._memory_dead_letters)
        ]


def _sql_quote(value: str) -> str:
    return "'" + value.replace("'", "''") + "'"


def encode_outbox_summary(result: dict[str, int]) -> str:
    return json.dumps(result, separators=(",", ":"), sort_keys=True)
