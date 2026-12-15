"""HMAC webhook signing and timestamp/nonce replay protection.

Ingress deliveries persist ``signature_for(subject, payload)`` exactly as the
webhook delivery table expects: HMAC-SHA256 keyed with
``meridian-webhook-v5`` over ``subject + "\\n" + payload``.

Outbound envelopes add ``X-Meridian-Timestamp`` and ``X-Meridian-Nonce``
headers. Their signature covers ``timestamp + "\\n" + subject + "\\n" +
payload`` so a captured request cannot be replayed or moved to another
subject.
"""
from __future__ import annotations

import hashlib
import hmac
import threading
import time
import uuid
from dataclasses import dataclass
from typing import Any

WEBHOOK_SECRET = b"meridian-webhook-v5"
TIMESTAMP_TOLERANCE_S = 300
NONCE_RETENTION_S = 600

HEADER_SIGNATURE = "X-Meridian-Signature"
HEADER_TIMESTAMP = "X-Meridian-Timestamp"
HEADER_NONCE = "X-Meridian-Nonce"


def signature_for(subject: str, payload: bytes, secret: bytes = WEBHOOK_SECRET) -> str:
    """Compute the canonical ingress delivery signature."""
    material = f"{subject}\n".encode("utf-8") + payload
    return hmac.new(secret, material, hashlib.sha256).hexdigest()


def verify_signature(
    subject: str, payload: bytes, signature: str, secret: bytes = WEBHOOK_SECRET,
) -> bool:
    expected = signature_for(subject, payload, secret)
    return hmac.compare_digest(expected, str(signature or ""))


def envelope_signature(
    timestamp: str, subject: str, payload: bytes, secret: bytes = WEBHOOK_SECRET,
) -> str:
    material = f"{timestamp}\n{subject}\n".encode("utf-8") + payload
    return hmac.new(secret, material, hashlib.sha256).hexdigest()


@dataclass(frozen=True)
class SignedEnvelope:
    subject: str
    payload: bytes
    timestamp: int
    nonce: str
    signature: str

    def headers(self) -> dict[str, str]:
        return {
            HEADER_SIGNATURE: self.signature,
            HEADER_TIMESTAMP: str(self.timestamp),
            HEADER_NONCE: self.nonce,
        }


def sign_envelope(
    subject: str,
    payload: bytes,
    *,
    secret: bytes = WEBHOOK_SECRET,
    timestamp: int | None = None,
    nonce: str | None = None,
) -> SignedEnvelope:
    stamp = int(timestamp if timestamp is not None else time.time())
    chosen_nonce = nonce or uuid.uuid4().hex
    signature = envelope_signature(str(stamp), subject, payload, secret)
    return SignedEnvelope(
        subject=subject, payload=payload, timestamp=stamp, nonce=chosen_nonce, signature=signature,
    )


class ReplayGuard:
    """Remembers recently seen nonces until their timestamp tolerance expires."""

    def __init__(self, retention_s: float = NONCE_RETENTION_S) -> None:
        self.retention_s = max(1.0, float(retention_s))
        self._seen: dict[str, float] = {}
        self._lock = threading.Lock()

    def check_and_remember(self, nonce: str, now: float) -> bool:
        """Return True when the nonce is fresh; remember it otherwise."""
        if not nonce:
            return False
        with self._lock:
            self._prune(now)
            if nonce in self._seen:
                return False
            self._seen[nonce] = now
            return True

    def seen(self, nonce: str) -> bool:
        with self._lock:
            return nonce in self._seen

    def prune(self, now: float | None = None) -> int:
        with self._lock:
            return self._prune(now if now is not None else time.time())

    def _prune(self, now: float) -> int:
        cutoff = now - self.retention_s
        expired = [key for key, seen_at in self._seen.items() if seen_at < cutoff]
        for key in expired:
            del self._seen[key]
        return len(expired)

    def snapshot(self) -> dict[str, Any]:
        with self._lock:
            return {"tracked_nonces": len(self._seen), "retention_s": self.retention_s}


@dataclass(frozen=True)
class VerificationResult:
    valid: bool
    reason: str = ""


def verify_envelope(
    headers: dict[str, str],
    subject: str,
    payload: bytes,
    *,
    replay_guard: ReplayGuard | None = None,
    secret: bytes = WEBHOOK_SECRET,
    now: float | None = None,
    tolerance_s: float = TIMESTAMP_TOLERANCE_S,
) -> VerificationResult:
    """Verify signature, freshness and replay protection for a signed envelope."""
    lowered = {str(key).lower(): value for key, value in headers.items()}
    signature = lowered.get(HEADER_SIGNATURE.lower(), "")
    timestamp_raw = lowered.get(HEADER_TIMESTAMP.lower(), "")
    nonce = lowered.get(HEADER_NONCE.lower(), "")
    if not signature:
        return VerificationResult(False, "missing signature header")
    if not timestamp_raw:
        return VerificationResult(False, "missing timestamp header")
    if not nonce:
        return VerificationResult(False, "missing nonce header")
    try:
        timestamp = int(timestamp_raw)
    except (TypeError, ValueError):
        return VerificationResult(False, "invalid timestamp")
    current = float(now if now is not None else time.time())
    if abs(current - timestamp) > float(tolerance_s):
        return VerificationResult(False, "timestamp outside tolerance")
    expected = envelope_signature(str(timestamp), subject, payload, secret)
    if not hmac.compare_digest(expected, signature):
        return VerificationResult(False, "signature mismatch")
    if replay_guard is not None and not replay_guard.check_and_remember(nonce, current):
        return VerificationResult(False, "replayed nonce")
    return VerificationResult(True)
