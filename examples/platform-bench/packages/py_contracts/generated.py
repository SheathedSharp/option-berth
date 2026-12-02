"""Generated from contracts/domain.json — do not edit."""

CONTRACT_VERSION = 'v1'
DEFAULT_CURRENCY = 'USD'
TAX_RATE_BPS = 825
ORDER_PRIORITIES = ["standard", "express", "wholesale"]
DEFAULT_PRIORITY = 'standard'
NATS_SUBJECTS = {
    "orders_created": "meridian.orders.created",
    "payments_authorized": "meridian.payments.authorized",
    "shipments_dispatched": "meridian.shipments.dispatched"
}
DOMAIN_CONTRACT = {
    "contract_version": "v1",
    "default_currency": "USD",
    "tax_rate_bps": 825,
    "order_priorities": [
        "standard",
        "express",
        "wholesale"
    ],
    "default_priority": "standard",
    "nats_subjects": {
        "orders_created": "meridian.orders.created",
        "payments_authorized": "meridian.payments.authorized",
        "shipments_dispatched": "meridian.shipments.dispatched"
    }
}
