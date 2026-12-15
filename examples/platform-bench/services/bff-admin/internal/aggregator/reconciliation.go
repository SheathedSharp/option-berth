package aggregator

import (
	"context"
	"math"
)

// Reconciliation compares the order ledger against payment authorizations to
// flag money that was ordered but not authorized (or authorized without an
// order).
type Reconciliation struct {
	OK                bool                 `json:"ok"`
	OrdersTotalCents  int                  `json:"orders_total_cents"`
	PaymentsTotalCents int                 `json:"payments_total_cents"`
	DifferenceCents   int                  `json:"difference_cents"`
	OrdersCount       int                  `json:"orders_count"`
	PaymentsCount     int                  `json:"payments_count"`
	Balanced          bool                 `json:"balanced"`
	Anomalies         []ReconciliationItem `json:"anomalies"`
}

// ReconciliationItem is one discrepancy row.
type ReconciliationItem struct {
	Kind      string `json:"kind"`
	Reference string `json:"reference"`
	AmountCents int  `json:"amount_cents"`
	Detail    string `json:"detail"`
}

const reconciliationSQL = "SELECT " +
	"(SELECT coalesce(sum(total_cents), 0) FROM orders) AS orders_total_cents, " +
	"(SELECT count(*) FROM orders) AS orders_count, " +
	"(SELECT coalesce(sum(amount_cents), 0) FROM payment_authorizations WHERE status = 'authorized') AS payments_total_cents, " +
	"(SELECT count(*) FROM payment_authorizations WHERE status = 'authorized') AS payments_count"

const orphanPaymentsSQL = "SELECT p.order_ref, p.amount_cents, p.id FROM payment_authorizations p " +
	"WHERE p.status = 'authorized' AND NOT EXISTS (SELECT 1 FROM orders o WHERE o.id = p.order_ref) LIMIT 50"

const unpaidOrdersSQL = "SELECT o.id, o.total_cents FROM orders o " +
	"WHERE o.payment_id = '' OR o.payment_id IS NULL LIMIT 50"

// Reconcile builds the settlement reconciliation summary.
func (a *Aggregator) Reconcile(ctx context.Context) (Reconciliation, error) {
	if a.Query == nil {
		return Reconciliation{}, errNoQuery
	}
	report := Reconciliation{OK: true, Anomalies: []ReconciliationItem{}}
	totals, err := a.Query(reconciliationSQL)
	if err != nil {
		return Reconciliation{}, err
	}
	if len(totals) > 0 {
		row := totals[0]
		report.OrdersTotalCents = atoi(deref(row["orders_total_cents"]))
		report.OrdersCount = atoi(deref(row["orders_count"]))
		report.PaymentsTotalCents = atoi(deref(row["payments_total_cents"]))
		report.PaymentsCount = atoi(deref(row["payments_count"]))
	}
	report.DifferenceCents = report.OrdersTotalCents - report.PaymentsTotalCents
	report.Balanced = report.DifferenceCents == 0

	orphans, err := a.Query(orphanPaymentsSQL)
	if err != nil {
		return Reconciliation{}, err
	}
	for _, row := range orphans {
		report.Anomalies = append(report.Anomalies, ReconciliationItem{
			Kind: "orphan_payment", Reference: deref(row["order_ref"]),
			AmountCents: atoi(deref(row["amount_cents"])),
			Detail:      "authorized payment has no matching order",
		})
	}
	unpaid, err := a.Query(unpaidOrdersSQL)
	if err != nil {
		return Reconciliation{}, err
	}
	for _, row := range unpaid {
		report.Anomalies = append(report.Anomalies, ReconciliationItem{
			Kind: "order_without_payment", Reference: deref(row["id"]),
			AmountCents: atoi(deref(row["total_cents"])),
			Detail:      "order row carries no payment_id",
		})
	}
	return report, nil
}

// SettlementReport groups order totals by currency and status for exports.
type SettlementReport struct {
	OK      bool                   `json:"ok"`
	Buckets []SettlementBucket     `json:"buckets"`
	TotalCents int                 `json:"total_cents"`
}

// SettlementBucket is one currency/status aggregate.
type SettlementBucket struct {
	Currency string `json:"currency"`
	Status   string `json:"status"`
	Count    int    `json:"count"`
	Cents    int    `json:"total_cents"`
}

const settlementSQL = "SELECT currency, status, count(*) AS n, coalesce(sum(total_cents), 0) AS total_cents " +
	"FROM orders GROUP BY currency, status ORDER BY currency, status"

// Settlement aggregates orders by currency and status.
func (a *Aggregator) Settlement(ctx context.Context) (SettlementReport, error) {
	if a.Query == nil {
		return SettlementReport{}, errNoQuery
	}
	rows, err := a.Query(settlementSQL)
	if err != nil {
		return SettlementReport{}, err
	}
	report := SettlementReport{OK: true, Buckets: make([]SettlementBucket, 0, len(rows))}
	for _, row := range rows {
		bucket := SettlementBucket{
			Currency: deref(row["currency"]), Status: deref(row["status"]),
			Count: atoi(deref(row["n"])), Cents: atoi(deref(row["total_cents"])),
		}
		report.Buckets = append(report.Buckets, bucket)
		report.TotalCents += bucket.Cents
	}
	return report, nil
}

// RoundCurrency returns a 2-decimal presentation string helper without
// floating point surprises for exports.
func RoundCurrency(cents int) float64 {
	negative := cents < 0
	if negative {
		cents = -cents
	}
	value := float64(cents/100) + float64(cents%100)/100
	if negative {
		return -value
	}
	return value
}

// BalancedWithin tolerates sub-cent float noise when comparing totals.
func BalancedWithin(differenceCents, toleranceCents int) bool {
	return math.Abs(float64(differenceCents)) <= float64(toleranceCents)
}
