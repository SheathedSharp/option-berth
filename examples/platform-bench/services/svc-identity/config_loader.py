"""Signing-key configuration loader and policy checks for svc-identity.

The signing key file is a JSON object::

    {
      "schema_version": 1,
      "active_kid": "mer-key-2026-01",
      "rotated_at": "2026-01-01T00:00:00Z",
      "keys": [
        {"kid": "mer-key-2026-01", "material": "..."}
      ]
    }

Policy rules enforced at load and hot reload:

* ``schema_version`` is an integer >= 1.
* ``keys`` is a non-empty list of objects with unique non-empty ``kid`` and
  non-empty ``material`` strings. Optional per-key ``status`` is one of
  ``active``, ``standby`` or ``retired``; optional ``retired_at`` is an
  ISO-8601 timestamp.
* ``active_kid`` names one of the configured keys. If it does not, the policy
  is considered drifted and the service refuses to mint tokens.
* Retired keys remain usable for verifying tokens until ``retired_at`` plus
  the configured rotation grace window elapses.
"""
from __future__ import annotations

import hashlib
import json
import os
from dataclasses import dataclass, field
from datetime import datetime, timedelta, timezone
from pathlib import Path
from typing import Any

CODES = {
    "missing": "E_SIGNING_KEY_MISSING",
    "drift": "E_KEY_POLICY_DRIFT",
}

VALID_KEY_STATUSES = ("active", "standby", "retired")


class SigningConfigError(RuntimeError):
    """Raised when the signing configuration is missing or violates policy."""

    def __init__(self, code: str, detail: str, path: Path | str | None = None) -> None:
        self.code = code
        self.detail = detail
        self.path = str(path) if path is not None else ""
        location = f" in {self.path}" if self.path else ""
        super().__init__(f"{code}: {detail}{location}")


@dataclass(frozen=True)
class SigningKey:
    kid: str
    material: str
    status: str = "active"
    retired_at: datetime | None = None

    def is_usable_for_verify(self, now: datetime, grace_seconds: float) -> bool:
        if self.status != "retired":
            return True
        if self.retired_at is None:
            return True
        if grace_seconds <= 0:
            return False
        return now <= self.retired_at + timedelta(seconds=grace_seconds)


@dataclass(frozen=True)
class SigningConfig:
    schema_version: int
    active_kid: str
    rotated_at: datetime | None
    keys: tuple[SigningKey, ...] = field(default_factory=tuple)
    digest: str = ""

    def active_key(self) -> SigningKey:
        for key in self.keys:
            if key.kid == self.active_kid:
                return key
        # parse_signing_document prevents this state; keep a defensive error.
        raise SigningConfigError(CODES["drift"], f"active_kid {self.active_kid!r} not found in key ring")

    def key_ids(self) -> list[str]:
        return [key.kid for key in self.keys]

    def verify_entries(self, now: datetime | None = None, grace_seconds: float = 0.0) -> list[dict[str, str]]:
        current = now or datetime.now(timezone.utc)
        return [
            {"kid": key.kid, "material": key.material}
            for key in self.keys
            if key.is_usable_for_verify(current, grace_seconds)
        ]

    def with_digest(self, digest: str) -> "SigningConfig":
        return SigningConfig(
            schema_version=self.schema_version,
            active_kid=self.active_kid,
            rotated_at=self.rotated_at,
            keys=self.keys,
            digest=digest,
        )


def utc_now() -> datetime:
    return datetime.now(timezone.utc)


def parse_iso8601(raw: str, *, field_name: str, path: Path | str) -> datetime:
    text = raw.strip()
    if text.endswith("Z"):
        text = text[:-1] + "+00:00"
    try:
        parsed = datetime.fromisoformat(text)
    except ValueError as error:
        raise SigningConfigError(
            CODES["missing"], f"{field_name} must be an ISO-8601 timestamp: {raw!r}", path
        ) from error
    if parsed.tzinfo is None:
        parsed = parsed.replace(tzinfo=timezone.utc)
    return parsed.astimezone(timezone.utc)


def _require_string(value: Any, field_name: str, path: Path | str) -> str:
    if not isinstance(value, str) or not value.strip():
        raise SigningConfigError(CODES["missing"], f"{field_name} must be a non-empty string", path)
    return value.strip()


def parse_signing_document(
    raw: bytes | str,
    *,
    path: Path | str = "config/signing_keys.json",
    grace_seconds: float | None = None,
) -> SigningConfig:
    """Parse and validate signing material from JSON text.

    Structural problems raise ``E_SIGNING_KEY_MISSING``; a structurally valid
    document whose ``active_kid`` is absent from the key ring raises
    ``E_KEY_POLICY_DRIFT``.
    """
    if isinstance(raw, bytes):
        try:
            text = raw.decode("utf-8")
        except UnicodeDecodeError as error:
            raise SigningConfigError(CODES["missing"], f"file is not valid utf-8: {error}", path) from error
    else:
        text = raw
    try:
        document = json.loads(text)
    except json.JSONDecodeError as error:
        raise SigningConfigError(
            CODES["missing"], f"invalid JSON at position {error.pos}: {error.msg}", path
        ) from error
    if not isinstance(document, dict):
        raise SigningConfigError(CODES["missing"], "document root must be a JSON object", path)
    version = document.get("schema_version")
    if isinstance(version, bool) or not isinstance(version, int) or version < 1:
        raise SigningConfigError(CODES["missing"], "schema_version must be an integer >= 1", path)
    raw_keys = document.get("keys")
    if not isinstance(raw_keys, list) or not raw_keys:
        raise SigningConfigError(CODES["missing"], "keys must be a non-empty list", path)
    keys: list[SigningKey] = []
    seen: set[str] = set()
    for index, item in enumerate(raw_keys):
        if not isinstance(item, dict):
            raise SigningConfigError(CODES["missing"], f"keys[{index}] must be an object", path)
        kid = _require_string(item.get("kid"), f"keys[{index}].kid", path)
        material = _require_string(item.get("material"), f"keys[{index}].material", path)
        if kid in seen:
            raise SigningConfigError(CODES["missing"], f"duplicate key id {kid!r} in keys", path)
        seen.add(kid)
        status = item.get("status", "active")
        if not isinstance(status, str) or status not in VALID_KEY_STATUSES:
            raise SigningConfigError(
                CODES["missing"],
                f"keys[{index}].status must be one of {', '.join(VALID_KEY_STATUSES)}",
                path,
            )
        retired_at = None
        if item.get("retired_at") is not None:
            retired_at = parse_iso8601(str(item["retired_at"]), field_name=f"keys[{index}].retired_at", path=path)
        keys.append(SigningKey(kid=kid, material=material, status=status, retired_at=retired_at))
    rotated_at = None
    if document.get("rotated_at") is not None:
        rotated_at = parse_iso8601(str(document["rotated_at"]), field_name="rotated_at", path=path)
    active_kid = document.get("active_kid")
    if not isinstance(active_kid, str) or not active_kid.strip():
        raise SigningConfigError(CODES["drift"], "active_kid must be a non-empty string", path)
    active_kid = active_kid.strip()
    if active_kid not in seen:
        raise SigningConfigError(
            CODES["drift"],
            "active_kid "
            f"{active_kid!r} is not present in keys (known kids: {', '.join(sorted(seen))}); "
            "active_kid must resolve to a configured key",
            path,
        )
    grace = resolve_rotation_grace_seconds(grace_seconds)
    active_keys = [key for key in keys if key.kid == active_kid]
    if active_keys and active_keys[0].status == "retired":
        now = utc_now()
        if not active_keys[0].is_usable_for_verify(now, grace):
            raise SigningConfigError(
                CODES["drift"],
                f"active_kid {active_kid!r} is marked retired outside the rotation grace window",
                path,
            )
    return SigningConfig(
        schema_version=version,
        active_kid=active_kid,
        rotated_at=rotated_at,
        keys=tuple(keys),
    )


def resolve_rotation_grace_seconds(raw: float | None = None) -> float:
    if raw is not None:
        try:
            return max(0.0, float(raw))
        except (TypeError, ValueError):
            return 0.0
    env_value = os.environ.get("KEY_ROTATION_GRACE_S", "0").strip()
    if not env_value:
        return 0.0
    try:
        return max(0.0, float(env_value))
    except ValueError:
        return 0.0


def resolve_bench_path(
    bench_root: Path,
    env_name: str,
    default_rel: str,
    environ: dict[str, str] | None = None,
) -> Path:
    """Resolve an env-named path relative to bench_root."""
    source = environ if environ is not None else os.environ
    raw = (source.get(env_name) or "").strip()
    path = Path(raw) if raw else Path(default_rel)
    return path if path.is_absolute() else bench_root / path


def file_digest(path: Path) -> str:
    return hashlib.sha256(path.read_bytes()).hexdigest()


def load_signing_config(
    path: Path | str,
    *,
    grace_seconds: float | None = None,
) -> SigningConfig:
    """Read and validate the signing key file at ``path``."""
    target = Path(path)
    try:
        raw = target.read_bytes()
    except OSError as error:
        raise SigningConfigError(
            CODES["missing"], f"cannot read file: {error.strerror or error}", target
        ) from error
    document = parse_signing_document(raw, path=target, grace_seconds=grace_seconds)
    return document.with_digest(hashlib.sha256(raw).hexdigest())


class KeyRing:
    """Mutable holder around a validated SigningConfig for hot reloads."""

    def __init__(self, config: SigningConfig, *, grace_seconds: float | None = None) -> None:
        self._config = config
        self._grace_seconds = resolve_rotation_grace_seconds(grace_seconds)

    @property
    def config(self) -> SigningConfig:
        return self._config

    @property
    def active_kid(self) -> str:
        return self._config.active_kid

    @property
    def digest(self) -> str:
        return self._config.digest

    @property
    def grace_seconds(self) -> float:
        return self._grace_seconds

    def active_key(self) -> SigningKey:
        return self._config.active_key()

    def verify_entries(self, now: datetime | None = None) -> list[dict[str, str]]:
        return self._config.verify_entries(now, self._grace_seconds)

    def replace(self, config: SigningConfig) -> bool:
        if config.digest and config.digest == self._config.digest:
            return False
        self._config = config
        return True

    def reload_from_file(self, path: Path | str, *, digest: str | None = None) -> bool:
        config = load_signing_config(path, grace_seconds=self._grace_seconds)
        if digest is not None:
            config = config.with_digest(digest)
        return self.replace(config)
