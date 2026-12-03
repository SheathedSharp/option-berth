#!/usr/bin/env python3
"""End-to-end checkout smoke against the store edge."""
from __future__ import annotations

import argparse
import json
import sys
import time
import uuid
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT / "packages"))

from py_kit.service import http_json  # noqa: E402


def read_live_edge() -> str | None:
    live = ROOT / ".runtime" / "live" / "edge-proxy.json"
    if not live.is_file():
        return None
    try:
        document = json.loads(live.read_text(encoding="utf-8"))
    except (OSError, json.JSONDecodeError):
        return None
    port = document.get("port")
    if port is None:
        return None
    return f"http://127.0.0.1:{port}"


def main() -> int:
    parser = argparse.ArgumentParser()
    parser.add_argument("--edge-url")
    parser.add_argument("--promo", default="")
    parser.add_argument("--sku", default="sku-keyboard")
    parser.add_argument("--qty", type=int, default=1)
    args = parser.parse_args()
    base = (args.edge_url or read_live_edge() or "").rstrip("/")
    if not base:
        raise SystemExit("edge URL not provided and .runtime/live/edge-proxy.json missing")

    status, health = http_json(f"{base}/health", timeout=5.0)
    if status != 200 or not health.get("ok"):
        raise SystemExit(f"health check failed: status={status} body={health}")

    status, storefront = http_json(f"{base}/api/store/storefront", timeout=5.0)
    if status != 200:
        raise SystemExit(f"storefront failed: {status}")

    req_order_id = f"smoke-{uuid.uuid4().hex[:12]}"
    checkout_body = {
        "order_id": req_order_id,
        "sku": args.sku,
        "qty": args.qty,
        "promo_code": args.promo,
    }
    checkout_status, checkout = http_json(
        f"{base}/api/store/checkout",
        timeout=5.0,
        method="POST",
        payload=checkout_body,
    )
    if checkout_status not in (200, 201, 202):
        raise SystemExit(f"checkout failed: status={checkout_status} body={checkout}")

    order_id = str(checkout.get("order_id") or checkout.get("id") or req_order_id)
    deadline = time.monotonic() + 10.0
    dashboard: dict = {}
    dash_status = 0
    found = False
    while time.monotonic() < deadline:
        dash_status, dashboard = http_json(f"{base}/api/admin/dashboard", timeout=5.0)
        if dash_status == 200:
            orders = dashboard.get("orders") or []
            for entry in orders:
                if entry.get("id") == order_id:
                    shipment = entry.get("shipment") or (dashboard.get("shipments") or {}).get(order_id)
                    receipt = entry.get("fulfillment_receipt") or (dashboard.get("receipts") or {}).get(order_id)
                    if shipment and receipt:
                        found = True
                        break
        if found:
            break
        time.sleep(0.5)

    summary = {
        "edge_url": base,
        "order_id": order_id,
        "checkout_status": checkout_status,
        "order": checkout,
        "fulfillment_observed": found,
        "storefront_items": len(storefront.get("items") or []),
        "dashboard_ok": bool(dashboard.get("ok", dash_status == 200)),
    }
    print(json.dumps(summary))
    return 0 if found else 1


if __name__ == "__main__":
    raise SystemExit(main())
