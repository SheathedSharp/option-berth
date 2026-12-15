"""Schema and field validation helpers for Python services."""
from __future__ import annotations

import json
import re
from dataclasses import dataclass, field
from typing import Any

SKU_PATTERN = re.compile(r"^[a-z0-9][a-z0-9-]{1,62}$")
REGION_PATTERN = re.compile(r"^[A-Z]{2}(-[A-Z0-9]{1,3})?$")
CURRENCY_PATTERN = re.compile(r"^[A-Z]{3}$")


class ValidationError(ValueError):
    """Structured field-level validation error."""

    def __init__(self, failures: dict[str, str]) -> None:
        self.failures = dict(failures)
        ordered = "; ".join(f"{key}: {self.failures[key]}" for key in sorted(self.failures))
        super().__init__(ordered or "validation failed")


@dataclass(frozen=True)
class FieldSpec:
    type: str = "string"
    required: bool = False
    minimum: float | None = None
    maximum: float | None = None
    enum: tuple[str, ...] | None = None
    pattern: re.Pattern[str] | None = None
    max_length: int | None = None
    min_length: int | None = None


def _is_int(value: Any) -> bool:
    return isinstance(value, int) and not isinstance(value, bool)


def validate_fields(payload: dict[str, Any], specs: dict[str, FieldSpec]) -> None:
    """Validate ``payload`` against ``specs``, raising ValidationError."""
    failures: dict[str, str] = {}
    for field_name, spec in specs.items():
        if field_name not in payload or payload[field_name] is None:
            if spec.required:
                failures[field_name] = "is required"
            continue
        value = payload[field_name]
        if spec.type == "string":
            if not isinstance(value, str):
                failures[field_name] = "must be a string"
                continue
            text = value.strip()
            if spec.required and not text:
                failures[field_name] = "must not be empty"
                continue
            if spec.enum is not None and text not in spec.enum:
                failures[field_name] = "must be one of " + ", ".join(spec.enum)
                continue
            if spec.pattern is not None and text and not spec.pattern.match(text):
                failures[field_name] = "has an invalid format"
                continue
            if spec.max_length is not None and len(text) > spec.max_length:
                failures[field_name] = f"must be at most {spec.max_length} characters"
                continue
            if spec.min_length is not None and len(text) < spec.min_length:
                failures[field_name] = f"must be at least {spec.min_length} characters"
                continue
        elif spec.type == "int":
            if not _is_int(value):
                failures[field_name] = "must be an integer"
                continue
            if spec.minimum is not None and value < spec.minimum:
                failures[field_name] = f"must be at least {int(spec.minimum)}"
                continue
            if spec.maximum is not None and value > spec.maximum:
                failures[field_name] = f"must be at most {int(spec.maximum)}"
                continue
        elif spec.type == "number":
            if isinstance(value, bool) or not isinstance(value, (int, float)):
                failures[field_name] = "must be a number"
                continue
            if spec.minimum is not None and value < spec.minimum:
                failures[field_name] = f"must be at least {spec.minimum}"
                continue
            if spec.maximum is not None and value > spec.maximum:
                failures[field_name] = f"must be at most {spec.maximum}"
                continue
        elif spec.type == "bool":
            if not isinstance(value, bool):
                failures[field_name] = "must be a boolean"
                continue
        elif spec.type == "object":
            if not isinstance(value, dict):
                failures[field_name] = "must be an object"
                continue
        elif spec.type == "list":
            if not isinstance(value, list):
                failures[field_name] = "must be a list"
                continue
    if failures:
        raise ValidationError(failures)


def parse_json_object(raw: bytes | str, *, max_bytes: int = 1_000_000) -> dict[str, Any]:
    """Decode one JSON object from bytes or text with a size limit."""
    if isinstance(raw, bytes):
        if len(raw) > max_bytes:
            raise ValidationError({"_body": f"must be at most {max_bytes} bytes"})
        try:
            text = raw.decode("utf-8")
        except UnicodeDecodeError as error:
            raise ValidationError({"_body": f"must be utf-8: {error}"}) from error
    else:
        text = raw
    if not text.strip():
        raise ValidationError({"_body": "must not be empty"})
    try:
        document = json.loads(text)
    except json.JSONDecodeError as error:
        raise ValidationError({"_body": f"is not valid json: {error.msg}"}) from error
    if not isinstance(document, dict):
        raise ValidationError({"_body": "must be a json object"})
    return document


def validate_sku(raw: Any) -> str:
    text = raw.strip() if isinstance(raw, str) else ""
    if not SKU_PATTERN.match(text):
        raise ValidationError({"sku": "has an invalid format"})
    return text


def validate_quantity(raw: Any, *, minimum: int = 1, maximum: int = 10_000) -> int:
    if not _is_int(raw) or raw < minimum or raw > maximum:
        raise ValidationError({"qty": f"must be an integer between {minimum} and {maximum}"})
    return int(raw)


def validate_region(raw: Any) -> str:
    text = raw.strip() if isinstance(raw, str) else ""
    if not text:
        return ""
    if not REGION_PATTERN.match(text):
        raise ValidationError({"region": "has an invalid format"})
    return text


def validate_currency(raw: Any) -> str:
    text = raw.strip().upper() if isinstance(raw, str) and raw.strip() else "USD"
    if not CURRENCY_PATTERN.match(text):
        raise ValidationError({"currency": "must be a 3-letter ISO code"})
    return text


@dataclass(frozen=True)
class OrderPayload:
    sku: str
    qty: int
    promo_code: str = ""
    region: str = ""
    priority: str = "standard"
    order_id: str = ""


PROMO_PATTERN = re.compile(r"^[A-Z0-9_-]{0,32}$")


def validate_order_payload(payload: dict[str, Any]) -> OrderPayload:
    validate_fields(payload, {
        "sku": FieldSpec("string", required=True, pattern=SKU_PATTERN),
        "qty": FieldSpec("int", minimum=1, maximum=10_000),
        "promo_code": FieldSpec("string", max_length=32),
        "region": FieldSpec("string", pattern=REGION_PATTERN),
        "priority": FieldSpec("string", enum=("standard", "express", "wholesale")),
    })
    promo = str(payload.get("promo_code", "") or "").strip().upper()
    if not PROMO_PATTERN.match(promo):
        raise ValidationError({"promo_code": "has an invalid format"})
    qty = validate_quantity(payload.get("qty", 1))
    priority = str(payload.get("priority") or "standard").strip().lower()
    if priority not in ("standard", "express", "wholesale"):
        raise ValidationError({"priority": "must be one of standard, express, wholesale"})
    return OrderPayload(
        sku=validate_sku(payload.get("sku")),
        qty=qty,
        promo_code=promo,
        region=validate_region(payload.get("region", "")),
        priority=priority,
        order_id=str(payload.get("order_id") or "").strip(),
    )


def validate_reserve_payload(payload: dict[str, Any]) -> tuple[str, int, str]:
    validate_fields(payload, {
        "sku": FieldSpec("string", required=True, pattern=SKU_PATTERN),
        "qty": FieldSpec("int", required=True, minimum=1, maximum=10_000),
        "order_id": FieldSpec("string", required=True, min_length=1, max_length=128),
    })
    return str(payload["sku"]), int(payload["qty"]), str(payload["order_id"]).strip()


def validate_payment_payload(payload: dict[str, Any]) -> dict[str, Any]:
    validate_fields(payload, {
        "order_ref": FieldSpec("string", required=True, min_length=1, max_length=128),
        "amount_cents": FieldSpec("int", required=True, minimum=1),
        "idempotency_key": FieldSpec("string", required=True, min_length=1, max_length=128),
        "currency": FieldSpec("string", pattern=CURRENCY_PATTERN),
    })
    return {
        "order_ref": str(payload["order_ref"]).strip(),
        "amount_cents": int(payload["amount_cents"]),
        "currency": validate_currency(payload.get("currency", "USD")),
        "idempotency_key": str(payload["idempotency_key"]).strip(),
    }


@dataclass(frozen=True)
class Address:
    line1: str
    city: str
    region: str
    postal_code: str
    country: str = "US"


POSTAL_PATTERNS = {
    "US": re.compile(r"^\d{5}(-\d{4})?$"),
    "DE": re.compile(r"^\d{5}$"),
    "GB": re.compile(r"^[A-Z]{1,2}\d[A-Z\d]? \d[A-Z]{2}$"),
}


def validate_address(raw: dict[str, Any]) -> Address:
    validate_fields(raw, {
        "line1": FieldSpec("string", required=True, min_length=3, max_length=120),
        "city": FieldSpec("string", required=True, min_length=1, max_length=80),
        "region": FieldSpec("string", required=True, pattern=REGION_PATTERN),
        "postal_code": FieldSpec("string", required=True, max_length=16),
        "country": FieldSpec("string", enum=("US", "DE", "GB")),
    })
    country = str(raw.get("country") or "US").upper()
    postal = str(raw["postal_code"]).strip().upper()
    pattern = POSTAL_PATTERNS.get(country)
    if pattern is not None and not pattern.match(postal):
        raise ValidationError({"postal_code": f"is not valid for {country}"})
    return Address(
        line1=str(raw["line1"]).strip(), city=str(raw["city"]).strip(),
        region=str(raw["region"]).strip(), postal_code=postal, country=country,
    )


@dataclass
class ErrorCollector:
    """Collects field errors from multiple validators before raising once."""

    failures: dict[str, str] = field(default_factory=dict)

    def add(self, field_name: str, message: str) -> None:
        if field_name not in self.failures:
            self.failures[field_name] = message

    def capture(self, fn, *args: Any, **kwargs: Any) -> Any:
        try:
            return fn(*args, **kwargs)
        except ValidationError as error:
            for field_name, message in error.failures.items():
                self.add(field_name, message)
            return None

    def raise_if_any(self) -> None:
        if self.failures:
            raise ValidationError(self.failures)
