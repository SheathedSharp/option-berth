#!/usr/bin/env python3
"""Generate language bindings from contracts/domain.json."""
from __future__ import annotations

import fcntl
import json
import os
from pathlib import Path
from typing import Any

ROOT = Path(__file__).resolve().parents[1]
DOMAIN_PATH = ROOT / "contracts" / "domain.json"
LOCK_PATH = ROOT / ".runtime" / "codegen.lock"

PY_INIT = ROOT / "packages" / "py_contracts" / "__init__.py"
PY_GEN = ROOT / "packages" / "py_contracts" / "generated.py"
JS_GEN = ROOT / "packages" / "js-contracts" / "generated.mjs"
GO_GEN = ROOT / "services" / "go-shared" / "contracts" / "generated.go"


def load_domain() -> dict[str, Any]:
    return json.loads(DOMAIN_PATH.read_text(encoding="utf-8"))


def render_py(domain: dict[str, Any]) -> str:
    subjects = domain["nats_subjects"]
    return f'''"""Generated from contracts/domain.json — do not edit."""

CONTRACT_VERSION = {domain["contract_version"]!r}
DEFAULT_CURRENCY = {domain["default_currency"]!r}
TAX_RATE_BPS = {int(domain["tax_rate_bps"])}
ORDER_PRIORITIES = {json.dumps(domain["order_priorities"])}
DEFAULT_PRIORITY = {domain["default_priority"]!r}
NATS_SUBJECTS = {json.dumps(subjects, indent=4)}
DOMAIN_CONTRACT = {json.dumps(domain, indent=4)}
'''


def render_js(domain: dict[str, Any]) -> str:
    subjects = domain["nats_subjects"]
    return f'''// Generated from contracts/domain.json — do not edit.

export const CONTRACT_VERSION = {json.dumps(domain["contract_version"])};
export const DEFAULT_CURRENCY = {json.dumps(domain["default_currency"])};
export const TAX_RATE_BPS = {int(domain["tax_rate_bps"])};
export const ORDER_PRIORITIES = {json.dumps(domain["order_priorities"])};
export const DEFAULT_PRIORITY = {json.dumps(domain["default_priority"])};
export const NATS_SUBJECTS = {json.dumps(subjects, indent=2)};
export const DOMAIN_CONTRACT = {json.dumps(domain, indent=2)};
'''


def render_go(domain: dict[str, Any]) -> str:
    subjects = domain["nats_subjects"]
    priorities = domain["order_priorities"]
    prio_lines = "\n".join(f'\t"{p}",' for p in priorities)
    return f'''// Code generated from contracts/domain.json; DO NOT EDIT.

package contracts

const (
\tContractVersion = "{domain["contract_version"]}"
\tDefaultCurrency = "{domain["default_currency"]}"
\tTaxRateBps      = {int(domain["tax_rate_bps"])}
\tDefaultPriority = "{domain["default_priority"]}"
)

var OrderPriorities = []string{{
{prio_lines}
}}

const (
\tSubjectOrdersCreated      = "{subjects["orders_created"]}"
\tSubjectPaymentsAuthorized = "{subjects["payments_authorized"]}"
\tSubjectShipmentsDispatched = "{subjects["shipments_dispatched"]}"
)
'''


def atomic_write(path: Path, content: str) -> bool:
    path.parent.mkdir(parents=True, exist_ok=True)
    existing = path.read_bytes() if path.is_file() else None
    encoded = content.encode("utf-8")
    if existing == encoded:
        return False
    temporary = path.with_suffix(path.suffix + ".tmp")
    temporary.write_bytes(encoded)
    os.replace(temporary, path)
    return True


def main() -> int:
    LOCK_PATH.parent.mkdir(parents=True, exist_ok=True)
    with LOCK_PATH.open("w", encoding="utf-8") as lock_file:
        fcntl.flock(lock_file.fileno(), fcntl.LOCK_EX)
        domain = load_domain()
        py_body = render_py(domain)
        js_body = render_js(domain)
        go_body = render_go(domain)
        changed = [
            atomic_write(PY_GEN, py_body),
            atomic_write(JS_GEN, js_body),
            atomic_write(GO_GEN, go_body),
        ]
        init_body = '''"""Generated contract constants."""

from py_contracts.generated import (
    CONTRACT_VERSION,
    DEFAULT_CURRENCY,
    DEFAULT_PRIORITY,
    DOMAIN_CONTRACT,
    NATS_SUBJECTS,
    ORDER_PRIORITIES,
    TAX_RATE_BPS,
)

__all__ = [
    "CONTRACT_VERSION",
    "DEFAULT_CURRENCY",
    "TAX_RATE_BPS",
    "ORDER_PRIORITIES",
    "DEFAULT_PRIORITY",
    "NATS_SUBJECTS",
    "DOMAIN_CONTRACT",
]
'''
        if atomic_write(PY_INIT, init_body):
            changed.append(True)
    print(json.dumps({"codegen": "ok", "changed_files": sum(1 for item in changed if item)}))
    return 0


if __name__ == "__main__":
    raise SystemExit(main())