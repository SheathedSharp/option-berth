"""HTTP handlers and NATS ingestion for svc-webhooks."""
from __future__ import annotations

import json
import time
from typing import Any, Callable

from py_kit.logging import log_event
from py_kit.metrics import MetricsRegistry
from py_kit.natswire import NatsClient, NatsError
from py_kit.pgwire import PgError
from py_kit.service import Request, http_ok

from .dispatcher import WebhookDispatcher
from .repository import PgWebhookRepository
from .signer import ReplayGuard, signature_for, verify_signature

NAME = "svc-webhooks"
SUBJECTS = ("meridian.orders.created", "meridian.shipments.dispatched")


def order_id_from_payload(payload: bytes) -> str:
    try:
        record = json.loads(payload.decode("utf-8"))
        if isinstance(record, dict):
            return str(record.get("order_id") or "")
        return ""
    except (json.JSONDecodeError, UnicodeDecodeError):
        return ""


class WebhookService:
    """Ingests NATS events into Postgres and serves webhook inspection endpoints."""

    def __init__(
        self,
        repository: PgWebhookRepository,
        nats_factory: Callable[[], NatsClient],
        *,
        nats_probe: Callable[[], bool] | None = None,
        identity_url: str = "",
        subjects: tuple[str, ...] = SUBJECTS,
        http_ok_fn: Callable[[str], tuple[bool, str]] = http_ok,
        clock: Callable[[], float] = time.monotonic,
        dispatcher: WebhookDispatcher | None = None,
    ) -> None:
        self.repository = repository
        self._nats_factory = nats_factory
        self._nats_probe = nats_probe
        self.identity_url = identity_url.rstrip("/")
        self.subjects = subjects
        self._http_ok = http_ok_fn
        self._clock = clock
        self._started_at = clock()
        self.metrics = MetricsRegistry(NAME)
        self.dispatcher = dispatcher or WebhookDispatcher()
        self.replay_guard = ReplayGuard()
        self._nats_client: Any = None
        self._connected = False

    # -- NATS ingestion ----------------------------------------------------

    def ensure_nats(self) -> Any:
        if self._nats_client is not None and self._connected:
            return self._nats_client
        try:
            client = self._nats_factory()
            for index, subject in enumerate(self.subjects, start=1):
                client.subscribe(subject, sid=str(index))
            self._nats_client = client
            self._connected = True
            self.metrics.increment("nats_connects")
            return client
        except (OSError, NatsError, ConnectionError) as error:
            self._connected = False
            log_event(NAME, "WARN", "nats_subscribe_failed", error=str(error))
            return None

    def _drop_nats(self, error: BaseException | None = None) -> None:
        self._connected = False
        client, self._nats_client = self._nats_client, None
        if client is not None:
            try:
                client.close()
            except OSError:
                pass
        if error is not None:
            log_event(NAME, "WARN", "nats_connection_dropped", error=str(error))

    def persist_delivery(self, subject: str, payload: bytes) -> str:
        order_id = order_id_from_payload(payload)
        signature = signature_for(subject, payload)
        self.repository.persist_delivery(subject, order_id, signature, "delivered")
        self.metrics.increment("deliveries_persisted")
        return signature

    def poll_nats(self, max_messages: int = 8) -> int:
        """Drain up to ``max_messages`` events from the subscribed subjects."""
        client = self.ensure_nats()
        if client is None:
            return 0
        processed = 0
        for _ in range(max_messages):
            try:
                message = client.next_message(timeout=0.05)
            except (OSError, NatsError, ConnectionError) as error:
                self._drop_nats(error)
                return processed
            if message is None:
                break
            subject, payload = message
            try:
                self.persist_delivery(subject, payload)
                processed += 1
            except (PgError, OSError) as error:
                self.metrics.increment("delivery_persist_errors")
                log_event(NAME, "WARN", "delivery persist failed", error=str(error))
        return processed

    # -- endpoints ---------------------------------------------------------

    def _probe_nats(self) -> bool:
        if self._nats_probe is not None:
            try:
                return bool(self._nats_probe())
            except (OSError, NatsError, ConnectionError):
                return False
        try:
            with self._nats_factory() as probe:
                return bool(probe.ping())
        except (OSError, NatsError, ConnectionError):
            return False

    def health(self) -> tuple[int, dict[str, Any]]:
        if not self.repository.ping():
            return 503, {"ok": False, "service": NAME}
        if not self._probe_nats():
            return 503, {"ok": False, "service": NAME}
        identity_ok, _ = self._http_ok(f"{self.identity_url}/health")
        if not identity_ok:
            return 503, {"ok": False, "service": NAME}
        return 200, {"ok": True, "service": NAME}

    def list_deliveries(self, limit: int = 50) -> tuple[int, dict[str, Any]]:
        self.metrics.increment("deliveries_read")
        try:
            rows = self.repository.deliveries(limit)
        except (OSError, PgError) as error:
            self.metrics.increment("delivery_read_errors")
            log_event(NAME, "WARN", "deliveries_query_failed", error=str(error))
            return 503, {"ok": False, "service": NAME}
        deliveries = [
            {
                "id": int(row.get("id") or 0),
                "event_subject": row.get("event_subject"),
                "order_id": row.get("order_id"),
                "signature": row.get("signature"),
                "status": row.get("status"),
                "delivered_at": row.get("delivered_at"),
            }
            for row in rows
        ]
        return 200, {"ok": True, "deliveries": deliveries}

    def verify_signature(self, body: dict[str, Any]) -> tuple[int, dict[str, Any]]:
        subject = str(body.get("subject") or "")
        payload_raw = body.get("payload")
        payload = payload_raw.encode("utf-8") if isinstance(payload_raw, str) else b""
        signature = str(body.get("signature") or "")
        valid = verify_signature(subject, payload, signature)
        return 200, {"ok": True, "valid": valid}

    def stats(self) -> tuple[int, dict[str, Any]]:
        try:
            rows = self.repository.stats()
        except (OSError, PgError) as error:
            log_event(NAME, "WARN", "webhook_stats_failed", error=str(error))
            return 503, {"ok": False, "service": NAME}
        counts = {str(row.get("status")): int(row.get("n") or 0) for row in rows}
        return 200, {
            "ok": True,
            "by_status": counts,
            "dispatch": self.dispatcher.snapshot(),
            "replay_guard": self.replay_guard.snapshot(),
        }

    def plan_dispatch(self, body: dict[str, Any]) -> tuple[int, dict[str, Any]]:
        delivery_id = str(body.get("delivery_id") or "").strip()
        target_url = str(body.get("target_url") or "").strip()
        subject = str(body.get("subject") or self.subjects[0]).strip()
        if not delivery_id or not target_url:
            return 400, {"ok": False, "service": NAME}
        attempt = self.dispatcher.plan_delivery(delivery_id, target_url, subject)
        return 200, {"ok": True, "attempt": attempt.as_dict()}

    def record_dispatch_result(self, body: dict[str, Any]) -> tuple[int, dict[str, Any]]:
        delivery_id = str(body.get("delivery_id") or "").strip()
        if not delivery_id:
            return 400, {"ok": False, "service": NAME}
        status_code = body.get("status_code")
        error = body.get("error")
        result = self.dispatcher.record_result(
            delivery_id,
            status_code=int(status_code) if status_code is not None else None,
            error=str(error) if error else None,
        )
        return 200, {
            "ok": True,
            "result": {
                "delivery_id": result.delivery_id,
                "attempt_number": result.attempt_number,
                "outcome": result.outcome,
                "status_code": result.status_code,
                "next_attempt_at": result.next_attempt_at,
                "delay_s": result.delay_s,
                "dead_lettered": result.dead_lettered,
            },
        }

    def dead_letters(self) -> tuple[int, dict[str, Any]]:
        return 200, {"ok": True, "entries": self.dispatcher.dlq.list()}

    def metrics_payload(self) -> tuple[int, dict[str, Any]]:
        return 200, {
            "ok": True,
            "service": NAME,
            "uptime_s": round(self._clock() - self._started_at, 3),
            "nats_connected": self._connected,
            "dispatch": self.dispatcher.snapshot(),
            "metrics": self.metrics.snapshot(),
        }

    def route(self, request: Request) -> tuple[int, Any]:
        self.metrics.increment("requests")
        if request.method == "GET" and request.path == "/health":
            return self.health()
        if request.method == "GET" and request.path == "/deliveries":
            return self.list_deliveries()
        if request.method == "POST" and request.path == "/signature/verify":
            try:
                body = json.loads(request.body.decode("utf-8") or "{}")
            except (json.JSONDecodeError, UnicodeDecodeError):
                return 400, {"ok": False, "service": NAME}
            if not isinstance(body, dict):
                return 400, {"ok": False, "service": NAME}
            return self.verify_signature(body)
        if request.method == "GET" and request.path == "/stats":
            return self.stats()
        if request.method == "POST" and request.path == "/dispatch/plan":
            try:
                body = json.loads(request.body.decode("utf-8") or "{}")
            except (json.JSONDecodeError, UnicodeDecodeError):
                return 400, {"ok": False, "service": NAME}
            if not isinstance(body, dict):
                return 400, {"ok": False, "service": NAME}
            return self.plan_dispatch(body)
        if request.method == "POST" and request.path == "/dispatch/result":
            try:
                body = json.loads(request.body.decode("utf-8") or "{}")
            except (json.JSONDecodeError, UnicodeDecodeError):
                return 400, {"ok": False, "service": NAME}
            if not isinstance(body, dict):
                return 400, {"ok": False, "service": NAME}
            return self.record_dispatch_result(body)
        if request.method == "GET" and request.path == "/dispatch/dead-letter":
            return self.dead_letters()
        if request.method == "GET" and request.path == "/metrics":
            return self.metrics_payload()
        return 404, {"ok": False, "service": NAME, "path": request.path}
