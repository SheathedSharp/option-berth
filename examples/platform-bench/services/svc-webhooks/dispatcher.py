"""Outbound webhook delivery attempts, backoff schedule and DLQ classification."""
from __future__ import annotations

import threading
import time
from dataclasses import dataclass, field
from typing import Any

BACKOFF_SCHEDULE_S = (1, 5, 30, 120, 600)
MAX_ATTEMPTS = len(BACKOFF_SCHEDULE_S) + 1

OUTCOME_DELIVERED = "delivered"
OUTCOME_RETRY = "retry"
OUTCOME_DEAD_LETTER = "dead_letter"

PERMANENT_STATUS_CODES = frozenset({400, 401, 403, 404, 405, 410, 413, 422})
TRANSIENT_STATUS_CODES = frozenset({408, 425, 429})


def classify_status(status_code: int | None, error: Exception | None = None) -> str:
    """Classify one delivery attempt outcome.

    2xx is delivered; 408/425/429 and 5xx are transient retries; other 4xx are
    permanent failures that go straight to the dead-letter queue. Network
    errors (``error`` provided without a status) are retried.
    """
    if status_code is not None:
        if 200 <= status_code < 300:
            return OUTCOME_DELIVERED
        if status_code in PERMANENT_STATUS_CODES:
            return OUTCOME_DEAD_LETTER
        if status_code in TRANSIENT_STATUS_CODES or status_code >= 500:
            return OUTCOME_RETRY
        if 400 <= status_code < 500:
            return OUTCOME_DEAD_LETTER
    if error is not None:
        return OUTCOME_RETRY
    return OUTCOME_DEAD_LETTER


def backoff_delay(attempt_number: int) -> int:
    """Return the delay before the next attempt after ``attempt_number`` (1-based).

    After attempt 1 the first schedule step applies, and so on. An attempt
    index past the schedule returns 0 (no further retry).
    """
    if attempt_number < 1:
        return BACKOFF_SCHEDULE_S[0]
    index = attempt_number - 1
    if index >= len(BACKOFF_SCHEDULE_S):
        return 0
    return BACKOFF_SCHEDULE_S[index]


@dataclass
class DeliveryAttempt:
    delivery_id: str
    target_url: str
    event_subject: str
    attempt_number: int = 1
    scheduled_at: float = 0.0
    status_code: int | None = None
    outcome: str = "scheduled"
    error: str = ""
    completed_at: float | None = None

    def as_dict(self) -> dict[str, Any]:
        return {
            "delivery_id": self.delivery_id,
            "target_url": self.target_url,
            "event_subject": self.event_subject,
            "attempt_number": self.attempt_number,
            "scheduled_at": self.scheduled_at,
            "status_code": self.status_code,
            "outcome": self.outcome,
            "error": self.error,
            "completed_at": self.completed_at,
        }


@dataclass
class AttemptResult:
    delivery_id: str
    attempt_number: int
    outcome: str
    status_code: int | None
    next_attempt_at: float | None
    delay_s: int
    dead_lettered: bool


class DeadLetterQueue:
    """In-memory bounded queue of deliveries that exhausted retries or failed permanently."""

    def __init__(self, max_entries: int = 1000) -> None:
        self.max_entries = max(1, max_entries)
        self._entries: list[dict[str, Any]] = []
        self._lock = threading.Lock()

    def add(
        self, delivery_id: str, target_url: str, subject: str,
        *, reason: str, status_code: int | None = None, attempts: int = 1,
    ) -> dict[str, Any]:
        entry = {
            "delivery_id": delivery_id,
            "target_url": target_url,
            "event_subject": subject,
            "reason": reason,
            "status_code": status_code,
            "attempts": attempts,
            "dead_lettered_at": time.time(),
        }
        with self._lock:
            self._entries.append(entry)
            if len(self._entries) > self.max_entries:
                self._entries = self._entries[-self.max_entries:]
        return entry

    def list(self, limit: int = 50) -> list[dict[str, Any]]:
        with self._lock:
            return list(self._entries[-max(1, limit):])

    def count(self) -> int:
        with self._lock:
            return len(self._entries)

    def purge_before(self, cutoff_epoch: float) -> int:
        with self._lock:
            before = len(self._entries)
            self._entries = [item for item in self._entries if item["dead_lettered_at"] >= cutoff_epoch]
            return before - len(self._entries)

    def clear(self) -> None:
        with self._lock:
            self._entries.clear()


class WebhookDispatcher:
    """Tracks outbound delivery attempts and routes exhausted ones to the DLQ."""

    def __init__(self, *, max_attempts: int = MAX_ATTEMPTS, dlq: DeadLetterQueue | None = None) -> None:
        self.max_attempts = max(1, int(max_attempts))
        self.dlq = dlq or DeadLetterQueue()
        self._attempts: dict[str, DeliveryAttempt] = {}
        self._history: dict[str, list[dict[str, Any]]] = {}
        self._lock = threading.Lock()
        self._scheduled = 0
        self._delivered = 0
        self._retried = 0
        self._dead_lettered = 0

    def plan_delivery(
        self, delivery_id: str, target_url: str, subject: str, *, now: float | None = None,
    ) -> DeliveryAttempt:
        attempt = DeliveryAttempt(
            delivery_id=delivery_id, target_url=target_url, event_subject=subject,
            attempt_number=1, scheduled_at=float(now if now is not None else time.time()),
        )
        with self._lock:
            self._attempts[delivery_id] = attempt
            self._history.setdefault(delivery_id, []).append(attempt.as_dict())
            self._scheduled += 1
        return attempt

    def record_result(
        self,
        delivery_id: str,
        *,
        status_code: int | None,
        error: Exception | str | None = None,
        now: float | None = None,
    ) -> AttemptResult:
        timestamp = float(now if now is not None else time.time())
        with self._lock:
            attempt = self._attempts.get(delivery_id)
            if attempt is None:
                attempt = DeliveryAttempt(
                    delivery_id=delivery_id, target_url="", event_subject="", attempt_number=1,
                )
                self._attempts[delivery_id] = attempt
            error_obj = error if isinstance(error, Exception) else None
            outcome = classify_status(status_code, error_obj if status_code is None else None)
            if outcome == OUTCOME_RETRY and attempt.attempt_number >= self.max_attempts:
                outcome = OUTCOME_DEAD_LETTER
            attempt.status_code = status_code
            attempt.outcome = outcome
            attempt.error = str(error) if error is not None else ""
            attempt.completed_at = timestamp
            self._history.setdefault(delivery_id, []).append(attempt.as_dict())
            if outcome == OUTCOME_DELIVERED:
                self._delivered += 1
                return AttemptResult(delivery_id, attempt.attempt_number, outcome, status_code, None, 0, False)
            if outcome == OUTCOME_DEAD_LETTER:
                self._dead_lettered += 1
                self.dlq.add(
                    delivery_id, attempt.target_url, attempt.event_subject,
                    reason=attempt.error or f"status {status_code}", status_code=status_code,
                    attempts=attempt.attempt_number,
                )
                return AttemptResult(delivery_id, attempt.attempt_number, outcome, status_code, None, 0, True)
            delay = backoff_delay(attempt.attempt_number)
            next_at = timestamp + delay
            self._retried += 1
            next_attempt = DeliveryAttempt(
                delivery_id=delivery_id, target_url=attempt.target_url,
                event_subject=attempt.event_subject, attempt_number=attempt.attempt_number + 1,
                scheduled_at=next_at,
            )
            self._attempts[delivery_id] = next_attempt
            return AttemptResult(
                delivery_id, attempt.attempt_number, outcome, status_code, next_at, delay, False,
            )

    def attempt(self, delivery_id: str) -> DeliveryAttempt | None:
        with self._lock:
            return self._attempts.get(delivery_id)

    def history(self, delivery_id: str) -> list[dict[str, Any]]:
        with self._lock:
            return list(self._history.get(delivery_id, []))

    def snapshot(self) -> dict[str, Any]:
        with self._lock:
            return {
                "scheduled": self._scheduled,
                "delivered": self._delivered,
                "retried": self._retried,
                "dead_lettered": self._dead_lettered,
                "in_flight": len(self._attempts),
                "max_attempts": self.max_attempts,
                "dlq_depth": self.dlq.count(),
            }
