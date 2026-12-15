"""HMAC-SHA256 token minting and verification.

Wire format is ``<kid>.<sub>.<hex-signature>`` where the signature is
HMAC-SHA256 over ``<kid>.<sub>`` using the key material for ``kid``. The
format is intentionally compact and dependency-free so every service can
verify tokens with the standard library.
"""
from __future__ import annotations

import hashlib
import hmac
import threading
import time
from dataclasses import dataclass
from typing import Callable, Iterable

from .config_loader import KeyRing, SigningConfig


def _sign(kid: str, sub: str, material: str) -> str:
    body = f"{kid}.{sub}"
    return hmac.new(material.encode("utf-8"), body.encode("utf-8"), hashlib.sha256).hexdigest()


def mint_token(sub: str, kid: str, material: str) -> str:
    """Mint a token in the canonical three-part format."""
    body = f"{kid}.{sub}"
    signature = hmac.new(material.encode("utf-8"), body.encode("utf-8"), hashlib.sha256).hexdigest()
    return f"{body}.{signature}"


def parse_token(token: str) -> tuple[str, str, str] | None:
    """Split a token into (kid, sub, signature) or None when malformed."""
    if not isinstance(token, str):
        return None
    parts = token.split(".")
    if len(parts) != 3:
        return None
    kid, sub, signature = parts
    if not kid or not sub or len(signature) != 64:
        return None
    return kid, sub, signature


def verify_token(token: str, entries: Iterable[dict[str, str]]) -> tuple[bool, str, str]:
    """Verify a token against key entries, returning (valid, kid, sub)."""
    parsed = parse_token(token)
    if parsed is None:
        return False, "", ""
    kid, sub, signature = parsed
    for row in entries:
        if row.get("kid") != kid:
            continue
        expected = _sign(kid, sub, row.get("material", ""))
        if hmac.compare_digest(expected, signature):
            return True, kid, sub
    return False, "", ""


@dataclass(frozen=True)
class TokenClaims:
    kid: str
    sub: str
    issued_at: float
    expires_at: float | None = None

    def expired(self, now: float) -> bool:
        return self.expires_at is not None and now >= self.expires_at

    def to_dict(self) -> dict[str, object]:
        return {
            "kid": self.kid,
            "sub": self.sub,
            "issued_at": self.issued_at,
            "expires_at": self.expires_at,
        }


@dataclass(frozen=True)
class VerifyOutcome:
    valid: bool
    kid: str = ""
    sub: str = ""
    reason: str = ""


class TokenService:
    """Mints and verifies tokens against a KeyRing with revocation and TTL."""

    def __init__(
        self,
        keyring: KeyRing,
        *,
        clock: Callable[[], float] = time.time,
        default_ttl_s: float = 0.0,
    ) -> None:
        self._keyring = keyring
        self._clock = clock
        self._default_ttl_s = max(0.0, default_ttl_s)
        self._lock = threading.Lock()
        self._revoked_subjects: set[str] = set()
        self._claims: dict[str, TokenClaims] = {}

    def update_keyring(self, keyring: KeyRing) -> None:
        with self._lock:
            self._keyring = keyring

    def _token_key(self, token: str) -> str:
        return hashlib.sha256(token.encode("utf-8")).hexdigest()

    def mint(self, sub: str, *, ttl_s: float | None = None) -> dict[str, object]:
        key = self._keyring.active_key()
        token = mint_token(sub, key.kid, key.material)
        now = self._clock()
        effective_ttl = self._default_ttl_s if ttl_s is None else max(0.0, float(ttl_s))
        expires_at = now + effective_ttl if effective_ttl > 0 else None
        with self._lock:
            self._claims[self._token_key(token)] = TokenClaims(
                kid=key.kid, sub=sub, issued_at=now, expires_at=expires_at,
            )
        return {
            "token": token,
            "kid": key.kid,
            "sub": sub,
            "expires_at": expires_at,
            "expires_in": int(effective_ttl) if effective_ttl > 0 else None,
        }

    def verify(self, token: str) -> VerifyOutcome:
        entries = self._keyring.verify_entries()
        valid, kid, sub = verify_token(token, entries)
        if not valid:
            return VerifyOutcome(valid=False, reason="invalid signature or unknown key")
        with self._lock:
            revoked = sub in self._revoked_subjects
            claims = self._claims.get(self._token_key(token))
        if revoked:
            return VerifyOutcome(valid=False, kid=kid, sub=sub, reason="subject revoked")
        if claims is not None and claims.expired(self._clock()):
            return VerifyOutcome(valid=False, kid=kid, sub=sub, reason="token expired")
        return VerifyOutcome(valid=True, kid=kid, sub=sub)

    def revoke_subject(self, sub: str) -> None:
        if not sub:
            return
        with self._lock:
            self._revoked_subjects.add(sub)
            for key in list(self._claims):
                if self._claims[key].sub == sub:
                    del self._claims[key]

    def is_revoked(self, sub: str) -> bool:
        with self._lock:
            return sub in self._revoked_subjects

    def claims(self, token: str) -> TokenClaims | None:
        with self._lock:
            return self._claims.get(self._token_key(token))

    def prune_expired(self) -> int:
        now = self._clock()
        removed = 0
        with self._lock:
            for key in list(self._claims):
                if self._claims[key].expired(now):
                    del self._claims[key]
                    removed += 1
        return removed

    def stats(self) -> dict[str, int]:
        with self._lock:
            return {
                "tracked_claims": len(self._claims),
                "revoked_subjects": len(self._revoked_subjects),
            }


def signing_material(config: SigningConfig) -> str:
    return config.active_key().material
