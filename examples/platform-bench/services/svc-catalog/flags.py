"""Strict feature-flag schema validation and rollout evaluation.

``config/feature_flags.json`` schema (version >= 2)::

    {
      "schema_version": 2,
      "enable_promo_codes": true,
      "enable_express_shipping": true,
      "catalog_cache_ttl_s": 30,
      "rollouts": {"express_checkout": 25},
      "segments": [
        {"name": "beta-testers", "match": {"channel": "beta"}, "flags": {"enable_express_shipping": true}}
      ]
    }

* ``enable_promo_codes`` is required and must be a boolean.
* ``enable_express_shipping`` is boolean when present (defaults to False).
* ``catalog_cache_ttl_s`` is an integer in [1, 3600] when present (default 30).
* ``rollouts`` maps flag names to integer percentages in [0, 100].
* ``segments`` is a list of rules whose ``match`` map is compared against the
  evaluation context; the first matching segment's boolean flags override the
  base values.
"""
from __future__ import annotations

import hashlib
import json
from dataclasses import dataclass, field
from pathlib import Path
from typing import Any

CODE_INVALID = "E_FEATURE_FLAGS_INVALID"
ALLOWED_TOP_LEVEL = frozenset({
    "schema_version", "enable_promo_codes", "enable_express_shipping",
    "catalog_cache_ttl_s", "rollouts", "segments",
})
BOOLEAN_FLAGS = ("enable_promo_codes", "enable_express_shipping")


class FlagsError(RuntimeError):
    """Raised when the flags file is missing or fails schema validation."""

    def __init__(self, detail: str, path: Path | str | None = None) -> None:
        self.code = CODE_INVALID
        self.detail = detail
        self.path = str(path) if path is not None else ""
        super().__init__(f"{CODE_INVALID}: {detail}")


@dataclass(frozen=True)
class SegmentRule:
    name: str
    match: dict[str, str] = field(default_factory=dict)
    flags: dict[str, bool] = field(default_factory=dict)

    def matches(self, context: dict[str, Any] | None) -> bool:
        if not context:
            return False
        for key, expected in self.match.items():
            if str(context.get(key, "")) != expected:
                return False
        return True


@dataclass(frozen=True)
class FeatureFlags:
    schema_version: int
    enable_promo_codes: bool
    enable_express_shipping: bool
    catalog_cache_ttl_s: int
    rollouts: dict[str, int] = field(default_factory=dict)
    segments: tuple[SegmentRule, ...] = field(default_factory=tuple)

    @property
    def cache_ttl(self) -> int:
        return self.catalog_cache_ttl_s

    def as_dict(self) -> dict[str, Any]:
        document: dict[str, Any] = {
            "schema_version": self.schema_version,
            "enable_promo_codes": self.enable_promo_codes,
            "enable_express_shipping": self.enable_express_shipping,
            "catalog_cache_ttl_s": self.catalog_cache_ttl_s,
        }
        if self.rollouts:
            document["rollouts"] = dict(self.rollouts)
        if self.segments:
            document["segments"] = [
                {"name": segment.name, "match": dict(segment.match), "flags": dict(segment.flags)}
                for segment in self.segments
            ]
        return document

    def flag_enabled(
        self, name: str, context: dict[str, Any] | None = None, *, subject: str = "anonymous",
    ) -> bool:
        """Evaluate a boolean flag with segment overrides and percentage rollouts."""
        if name in BOOLEAN_FLAGS:
            value = bool(getattr(self, name))
        else:
            value = name in self.rollouts
        for segment in self.segments:
            if segment.matches(context) and name in segment.flags:
                value = bool(segment.flags[name])
                break
        if name in self.rollouts:
            value = value and self._in_rollout(name, subject)
        return value

    def _rollout_bucket(self, name: str, subject: str) -> int:
        digest = hashlib.sha256(f"{name}:{subject}".encode("utf-8")).hexdigest()
        return int(digest[:8], 16) % 100

    def _in_rollout(self, name: str, subject: str) -> bool:
        percentage = self.rollouts.get(name)
        if percentage is None:
            return False
        if percentage <= 0:
            return False
        if percentage >= 100:
            return True
        return self._rollout_bucket(name, subject) < percentage


def _fail(detail: str, path: Path | str | None) -> FlagsError:
    return FlagsError(detail, path)


def parse_feature_flags(document: Any, *, path: Path | str | None = None) -> FeatureFlags:
    """Validate a decoded JSON document and build FeatureFlags."""
    if not isinstance(document, dict):
        raise _fail("document root must be a JSON object", path)
    unknown = sorted(set(document) - ALLOWED_TOP_LEVEL)
    if unknown:
        raise _fail(f"unknown keys: {', '.join(unknown)}", path)
    version = document.get("schema_version")
    if isinstance(version, bool) or not isinstance(version, int) or version < 2:
        raise _fail("schema_version must be an integer >= 2", path)
    promo = document.get("enable_promo_codes")
    if not isinstance(promo, bool):
        raise _fail("enable_promo_codes must be a boolean", path)
    express = document.get("enable_express_shipping", False)
    if not isinstance(express, bool):
        raise _fail("enable_express_shipping must be a boolean", path)
    ttl = document.get("catalog_cache_ttl_s", 30)
    if isinstance(ttl, bool) or not isinstance(ttl, int) or ttl < 1 or ttl > 3600:
        raise _fail("catalog_cache_ttl_s must be an integer in [1, 3600]", path)
    rollouts_raw = document.get("rollouts", {})
    if not isinstance(rollouts_raw, dict):
        raise _fail("rollouts must be an object mapping flag names to percentages", path)
    rollouts: dict[str, int] = {}
    for name, raw in rollouts_raw.items():
        if not isinstance(name, str) or not name.strip():
            raise _fail("rollout flag name must be a non-empty string", path)
        if isinstance(raw, bool) or not isinstance(raw, int) or raw < 0 or raw > 100:
            raise _fail(f"rollout {name!r} percentage must be an integer in [0, 100]", path)
        rollouts[name] = raw
    segments_raw = document.get("segments", [])
    if not isinstance(segments_raw, list):
        raise _fail("segments must be a list", path)
    segments: list[SegmentRule] = []
    for index, item in enumerate(segments_raw):
        if not isinstance(item, dict):
            raise _fail(f"segments[{index}] must be an object", path)
        name = item.get("name")
        if not isinstance(name, str) or not name.strip():
            raise _fail(f"segments[{index}].name must be a non-empty string", path)
        match = item.get("match", {})
        if not isinstance(match, dict) or any(
            not isinstance(k, str) or not isinstance(v, str) for k, v in match.items()
        ):
            raise _fail(f"segments[{index}].match must map strings to strings", path)
        flags_raw = item.get("flags", {})
        if not isinstance(flags_raw, dict) or any(
            not isinstance(k, str) or not isinstance(v, bool) for k, v in flags_raw.items()
        ):
            raise _fail(f"segments[{index}].flags must map flag names to booleans", path)
        segments.append(SegmentRule(name=name, match=dict(match), flags=dict(flags_raw)))
    return FeatureFlags(
        schema_version=version,
        enable_promo_codes=promo,
        enable_express_shipping=express,
        catalog_cache_ttl_s=ttl,
        rollouts=rollouts,
        segments=tuple(segments),
    )


def load_feature_flags_text(raw: bytes | str, *, path: Path | str | None = None) -> FeatureFlags:
    if isinstance(raw, bytes):
        try:
            text = raw.decode("utf-8")
        except UnicodeDecodeError as error:
            raise FlagsError(f"file is not valid utf-8: {error}", path) from error
    else:
        text = raw
    try:
        document = json.loads(text)
    except json.JSONDecodeError as error:
        raise FlagsError(f"invalid JSON at position {error.pos}: {error.msg}", path) from error
    return parse_feature_flags(document, path=path)


def load_feature_flags(path: Path | str) -> FeatureFlags:
    target = Path(path)
    try:
        raw = target.read_bytes()
    except OSError as error:
        raise FlagsError(f"cannot read file: {error.strerror or error}", target) from error
    return load_feature_flags_text(raw, path=target)
