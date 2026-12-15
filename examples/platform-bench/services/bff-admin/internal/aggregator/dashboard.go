package aggregator

import (
	"context"
	"strconv"
	"strings"
	"sync"
	"time"

	"meridian/services/go-shared/pgwire"
)

// RowQuery executes one SQL statement and returns PgWire rows. It is the only
// database dependency the aggregator has, so tests can supply canned rows.
type RowQuery func(sql string) ([]pgwire.Row, error)

// Aggregator combines Postgres order analytics with downstream service reads.
type Aggregator struct {
	Query      RowQuery
	Downstream Downstream
	Version    string
	Now        func() time.Time
}

// OrderRow is the flattened admin order view.
type OrderRow struct {
	ID           string         `json:"id"`
	SKU          string         `json:"sku"`
	Qty          int            `json:"qty"`
	TotalCents   int            `json:"total_cents"`
	Status       string         `json:"status"`
	Priority     string         `json:"priority"`
	CreatedAt    string         `json:"created_at"`
	Shipment     map[string]any `json:"shipment,omitempty"`
	Receipt      map[string]any `json:"fulfillment_receipt,omitempty"`
}

// Dashboard is the response payload of GET /api/dashboard.
type Dashboard struct {
	OK        bool             `json:"ok"`
	Version   string           `json:"version"`
	Orders    []map[string]any `json:"orders"`
	Shipments map[string]any   `json:"shipments"`
	Receipts  map[string]any   `json:"receipts"`
	Counts    map[string]int   `json:"counts"`
}

const dashboardOrdersSQL = "SELECT o.id, o.sku, o.qty, o.total_cents, o.status, o.priority, o.created_at, " +
	"s.id AS shipment_id, s.carrier, s.tracking_code, s.status AS shipment_status, " +
	"f.shipment_id AS receipt_shipment_id, f.worker_pid " +
	"FROM orders o " +
	"LEFT JOIN shipments s ON s.order_id = o.id " +
	"LEFT JOIN fulfillment_receipts f ON f.order_id = o.id " +
	"ORDER BY o.created_at DESC LIMIT 50"

const dashboardCountsSQL = "SELECT " +
	"(SELECT count(*) FROM orders) AS orders, " +
	"(SELECT count(*) FROM shipments) AS shipments, " +
	"(SELECT count(*) FROM fulfillment_receipts) AS receipts, " +
	"(SELECT count(*) FROM webhook_deliveries) AS webhooks, " +
	"(SELECT count(*) FROM inventory_ledger) AS inventory_skus"

// BuildDashboard reproduces the legacy dashboard response shape while reading
// orders and counts concurrently.
func (a *Aggregator) BuildDashboard(ctx context.Context) (Dashboard, error) {
	if a.Query == nil {
		return Dashboard{}, errNoQuery
	}
	var (
		orderRows []pgwire.Row
		countRows []pgwire.Row
		orderErr  error
		countErr  error
		wg        sync.WaitGroup
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		orderRows, orderErr = a.Query(dashboardOrdersSQL)
	}()
	go func() {
		defer wg.Done()
		countRows, countErr = a.Query(dashboardCountsSQL)
	}()
	wg.Wait()
	if orderErr != nil {
		return Dashboard{}, orderErr
	}
	if countErr != nil {
		return Dashboard{}, countErr
	}
	result := Dashboard{
		OK: true, Version: a.Version,
		Orders: make([]map[string]any, 0, len(orderRows)),
		Shipments: map[string]any{}, Receipts: map[string]any{},
		Counts: map[string]int{},
	}
	for _, row := range orderRows {
		orderID := deref(row["id"])
		item := map[string]any{
			"id": orderID, "sku": deref(row["sku"]), "qty": atoi(deref(row["qty"])),
			"total_cents": atoi(deref(row["total_cents"])), "status": deref(row["status"]),
			"priority": deref(row["priority"]), "created_at": deref(row["created_at"]),
		}
		if sid := deref(row["shipment_id"]); sid != "" {
			shipment := map[string]any{
				"id": sid, "carrier": deref(row["carrier"]),
				"tracking_code": deref(row["tracking_code"]), "status": deref(row["shipment_status"]),
			}
			item["shipment"] = shipment
			result.Shipments[orderID] = shipment
		}
		if rid := deref(row["receipt_shipment_id"]); rid != "" {
			receipt := map[string]any{
				"shipment_id": rid, "worker_pid": atoi(deref(row["worker_pid"])),
			}
			item["fulfillment_receipt"] = receipt
			result.Receipts[orderID] = receipt
		}
		result.Orders = append(result.Orders, item)
	}
	if len(countRows) > 0 {
		for key, value := range countRows[0] {
			result.Counts[key] = atoi(deref(value))
		}
	}
	return result, nil
}

// OrderDetail fetches one order with its shipment and receipt.
func (a *Aggregator) OrderDetail(ctx context.Context, orderID string) (map[string]any, error) {
	if a.Query == nil {
		return nil, errNoQuery
	}
	if strings.TrimSpace(orderID) == "" {
		return nil, errEmptyOrderID
	}
	sql := "SELECT o.id, o.sku, o.qty, o.subtotal_cents, o.discount_cents, o.tax_cents, o.total_cents, " +
		"o.currency, o.status, o.priority, o.created_at, o.payment_id, " +
		"s.id AS shipment_id, s.carrier, s.tracking_code, s.status AS shipment_status, " +
		"f.shipment_id AS receipt_shipment_id, f.worker_pid " +
		"FROM orders o " +
		"LEFT JOIN shipments s ON s.order_id = o.id " +
		"LEFT JOIN fulfillment_receipts f ON f.order_id = o.id " +
		"WHERE o.id = " + pgwire.Quote(orderID) + " LIMIT 1"
	rows, err := a.Query(sql)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, ErrNotFound
	}
	row := rows[0]
	item := map[string]any{
		"id": deref(row["id"]), "sku": deref(row["sku"]), "qty": atoi(deref(row["qty"])),
		"subtotal_cents": atoi(deref(row["subtotal_cents"])),
		"discount_cents": atoi(deref(row["discount_cents"])),
		"tax_cents": atoi(deref(row["tax_cents"])),
		"total_cents": atoi(deref(row["total_cents"])),
		"currency": deref(row["currency"]), "status": deref(row["status"]),
		"priority": deref(row["priority"]), "created_at": deref(row["created_at"]),
		"payment_id": deref(row["payment_id"]),
	}
	if sid := deref(row["shipment_id"]); sid != "" {
		item["shipment"] = map[string]any{
			"id": sid, "carrier": deref(row["carrier"]),
			"tracking_code": deref(row["tracking_code"]), "status": deref(row["shipment_status"]),
		}
	}
	if rid := deref(row["receipt_shipment_id"]); rid != "" {
		item["fulfillment_receipt"] = map[string]any{
			"shipment_id": rid, "worker_pid": atoi(deref(row["worker_pid"])),
		}
	}
	return item, nil
}

// Overview sections are filled from parallel reads; a failed section records
// its error without starving the others.
type Overview struct {
	Dashboard      *Dashboard     `json:"dashboard,omitempty"`
	Stock          []map[string]any `json:"stock,omitempty"`
	Deliveries     []map[string]any `json:"deliveries,omitempty"`
	Shipments      []map[string]any `json:"shipments,omitempty"`
	Reconciliation *Reconciliation `json:"reconciliation,omitempty"`
	SLA            *SLAReport     `json:"sla,omitempty"`
	Errors         map[string]string `json:"errors,omitempty"`
}

// Overview fans out to Postgres analytics and the downstream services in
// parallel. It returns partial results with per-source errors.
func (a *Aggregator) Overview(ctx context.Context) Overview {
	var (
		overview Overview
		mu       sync.Mutex
		wg       sync.WaitGroup
	)
	setError := func(source string, err error) {
		if err == nil {
			return
		}
		mu.Lock()
		if overview.Errors == nil {
			overview.Errors = map[string]string{}
		}
		overview.Errors[source] = err.Error()
		mu.Unlock()
	}
	wg.Add(6)
	go func() {
		defer wg.Done()
		dashboard, err := a.BuildDashboard(ctx)
		if err != nil {
			setError("dashboard", err)
			return
		}
		mu.Lock()
		overview.Dashboard = &dashboard
		mu.Unlock()
	}()
	go func() {
		defer wg.Done()
		if a.Downstream == nil {
			return
		}
		stock, err := a.Downstream.Stock(ctx)
		if err != nil {
			setError("inventory", err)
			return
		}
		mu.Lock()
		overview.Stock = stock
		mu.Unlock()
	}()
	go func() {
		defer wg.Done()
		if a.Downstream == nil {
			return
		}
		deliveries, err := a.Downstream.Deliveries(ctx)
		if err != nil {
			setError("webhooks", err)
			return
		}
		mu.Lock()
		overview.Deliveries = deliveries
		mu.Unlock()
	}()
	go func() {
		defer wg.Done()
		if a.Downstream == nil {
			return
		}
		shipments, err := a.Downstream.Shipments(ctx)
		if err != nil {
			setError("shipping", err)
			return
		}
		mu.Lock()
		overview.Shipments = shipments
		mu.Unlock()
	}()
	go func() {
		defer wg.Done()
		reconciliation, err := a.Reconcile(ctx)
		if err != nil {
			setError("reconciliation", err)
			return
		}
		mu.Lock()
		overview.Reconciliation = &reconciliation
		mu.Unlock()
	}()
	go func() {
		defer wg.Done()
		sla, err := a.DetectSLABreaches(ctx)
		if err != nil {
			setError("sla", err)
			return
		}
		mu.Lock()
		overview.SLA = &sla
		mu.Unlock()
	}()
	wg.Wait()
	return overview
}

func deref(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

func atoi(value string) int {
	n, err := strconv.Atoi(strings.TrimSpace(value))
	if err != nil {
		return 0
	}
	return n
}
