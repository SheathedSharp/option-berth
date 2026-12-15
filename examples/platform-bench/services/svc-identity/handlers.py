"""HTTP handlers for svc-identity."""
from __future__ import annotations

import json
import time
from pathlib import Path
from typing import Any, Callable

from py_kit.logging import log_event
from py_kit.metrics import MetricsRegistry
from py_kit.service import Request

from .config_loader import (
    KeyRing,
    SigningConfig,
    SigningConfigError,
    file_digest,
    load_signing_config,
)
from .sessions import SessionStore, SlidingWindowRateLimiter
from .tokens import TokenService, mint_token, verify_token

NAME = "svc-identity"


class IdentityService:
    """Stateful request handler plus key reload bookkeeping."""

    def __init__(
        self,
        keyring: KeyRing,
        redis_factory: Callable[[], Any],
        *,
        signing_path: Path | str = "config/signing_keys.json",
        clock: Callable[[], float] = time.time,
        rate_limiter: SlidingWindowRateLimiter | None = None,
        default_ttl_s: float = 0.0,
    ) -> None:
        self.keyring = keyring
        self.signing_path = Path(signing_path)
        self.clock = clock
        self.sessions = SessionStore(redis_factory)
        self.rate_limiter = rate_limiter or SlidingWindowRateLimiter()
        self.tokens = TokenService(keyring, clock=clock, default_ttl_s=default_ttl_s)
        self.metrics = MetricsRegistry(NAME)
        self._last_digest = keyring.digest or self._safe_digest()
        self._started_at = clock()
        self.reload_count = 0

    def _safe_digest(self) -> str:
        try:
            return file_digest(self.signing_path)
        except OSError:
            return ""

    def update_keyring(self, keyring: KeyRing) -> None:
        self.keyring = keyring
        self.tokens.update_keyring(keyring)
        if keyring.digest:
            self._last_digest = keyring.digest

    def reload_if_changed(self) -> SigningConfigError | None:
        """Check the file digest and hot reload when it changed.

        Returns ``None`` on no-op or successful reload; on failure the caller
        (server tick) decides how to terminate.
        """
        try:
            current = file_digest(self.signing_path)
        except OSError as error:
            return SigningConfigError(
                "E_SIGNING_KEY_MISSING", f"cannot read file: {error.strerror or error}", self.signing_path
            )
        if current == self._last_digest:
            return None
        try:
            config = load_signing_config(
                self.signing_path, grace_seconds=self.keyring.grace_seconds,
            )
        except SigningConfigError as error:
            return error
        if config.digest != current:
            config = config.with_digest(current)
        if self.keyring.replace(config):
            self.tokens.update_keyring(self.keyring)
            self._last_digest = current
            self.reload_count += 1
            self.metrics.increment("key_reloads")
            log_event(
                NAME,
                "INFO",
                "signing_config_reloaded",
                active_kid=config.active_kid,
                keys=config.key_ids(),
            )
        return None

    # -- endpoint handlers -------------------------------------------------

    def health(self) -> tuple[int, dict[str, Any]]:
        ok = self.sessions.ping()
        if not ok:
            return 503, {"ok": False, "service": NAME}
        return 200, {
            "ok": True,
            "service": NAME,
            "active_kid": self.keyring.active_kid,
            "deps": {"redis": "ok"},
        }

    def mint(self, body: dict[str, Any]) -> tuple[int, dict[str, Any]]:
        sub = str(body.get("sub") or "").strip()
        if not sub:
            return 400, {"ok": False, "error": "sub is required"}
        allowed, retry_after = self.rate_limiter.allow(sub)
        if not allowed:
            self.metrics.increment("rate_limited")
            return 429, {
                "ok": False,
                "error": "rate limit exceeded",
                "retry_after_s": round(retry_after, 3),
            }
        minted = self.tokens.mint(sub)
        token = str(minted["token"])
        kid = str(minted["kid"])
        self.sessions.remember(sub, kid)
        self.metrics.increment("tokens_minted")
        return 200, {"ok": True, "token": token, "kid": kid, "sub": sub}

    def verify(self, body: dict[str, Any]) -> tuple[int, dict[str, Any]]:
        token = str(body.get("token") or "")
        outcome = self.tokens.verify(token)
        if not outcome.valid:
            self.metrics.increment("tokens_rejected")
            return 401, {"ok": False, "valid": False, "reason": outcome.reason}
        self.metrics.increment("tokens_verified")
        return 200, {"ok": True, "valid": True, "kid": outcome.kid, "sub": outcome.sub}

    def revoke(self, body: dict[str, Any]) -> tuple[int, dict[str, Any]]:
        sub = str(body.get("sub") or "").strip()
        token = str(body.get("token") or "").strip()
        if not sub and token:
            outcome = self.tokens.verify(token)
            if outcome.valid:
                sub = outcome.sub
        if not sub:
            return 400, {"ok": False, "error": "sub is required"}
        self.tokens.revoke_subject(sub)
        removed = self.sessions.revoke(sub)
        self.metrics.increment("tokens_revoked")
        return 200, {"ok": True, "revoked": True, "sub": sub, "session_removed": removed > 0}

    def introspect(self, body: dict[str, Any]) -> tuple[int, dict[str, Any]]:
        token = str(body.get("token") or "")
        outcome = self.tokens.verify(token)
        claims = self.tokens.claims(token)
        return 200, {
            "ok": True,
            "active": outcome.valid,
            "kid": outcome.kid,
            "sub": outcome.sub,
            "reason": outcome.reason,
            "claims": claims.to_dict() if claims else None,
        }

    def keys(self) -> tuple[int, dict[str, Any]]:
        config = self.keyring.config
        return 200, {
            "ok": True,
            "active_kid": config.active_kid,
            "kids": config.key_ids(),
            "rotated_at": config.rotated_at.isoformat() if config.rotated_at else None,
            "schema_version": config.schema_version,
        }

    def list_sessions(self) -> tuple[int, dict[str, Any]]:
        sessions = self.sessions.local_sessions()
        return 200, {
            "ok": True,
            "sessions": [
                {"sub": sub, "kid": entry["kid"], "expires_at": entry["expires_at"]}
                for sub, entry in sorted(sessions.items())
            ],
        }

    def metrics_payload(self) -> tuple[int, dict[str, Any]]:
        snapshot = self.metrics.snapshot()
        return 200, {
            "ok": True,
            "service": NAME,
            "uptime_s": round(self.clock() - self._started_at, 3),
            "active_kid": self.keyring.active_kid,
            "reload_count": self.reload_count,
            "tokens": self.tokens.stats(),
            "rate_limiter": self.rate_limiter.snapshot(),
            "metrics": snapshot,
        }

    def route(self, request: Request) -> tuple[int, Any]:
        self.metrics.increment("requests")
        if request.method == "GET" and request.path == "/health":
            return self.health()
        if request.method == "POST":
            try:
                body = _decode_body(request.body)
            except ValueError:
                if request.path == "/verify":
                    return 401, {"ok": False, "valid": False}
                return 400, {"ok": False, "valid": False}
            if request.path == "/token":
                return self.mint(body)
            if request.path == "/verify":
                return self.verify(body)
            if request.path == "/revoke":
                return self.revoke(body)
            if request.path == "/introspect":
                return self.introspect(body)
        if request.method == "GET" and request.path == "/keys":
            return self.keys()
        if request.method == "GET" and request.path == "/sessions":
            return self.list_sessions()
        if request.method == "GET" and request.path == "/metrics":
            return self.metrics_payload()
        return 404, {"ok": False, "service": NAME, "path": request.path}


def _decode_body(raw: bytes) -> dict[str, Any]:
    try:
        document = json.loads(raw.decode("utf-8") or "{}")
    except (json.JSONDecodeError, UnicodeDecodeError) as error:
        raise ValueError("invalid json") from error
    if not isinstance(document, dict):
        raise ValueError("body must be a json object")
    return document


def verify_with_entries(token: str, entries: list[dict[str, str]]) -> tuple[bool, str, str]:
    """Compatibility helper re-exporting token verification."""
    return verify_token(token, entries)
