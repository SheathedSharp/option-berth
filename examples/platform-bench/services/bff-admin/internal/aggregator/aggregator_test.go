package aggregator_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"meridian/services/bff-admin/internal/aggregator"
	"meridian/services/go-shared/pgwire"
)

func strPtr(value string) *string { return &value }

type fakeDownstream struct {
	mu             sync.Mutex
	healthErr      map[string]error
	stock          []map[string]any
	deliveries     []map[string]any
	shipments      []map[string]any
	inventoryHealth map[string]any
}

func (f *fakeDownstream) Health(_ context.Context, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.healthErr[name]; err != nil {
		return err
	}
	return nil
}

func (f *fakeDownstream) Stock(context.Context) ([]map[string]any, error) { return f.stock, nil }
func (f *fakeDownstream) Deliveries(context.Context) ([]map[string]any, error) { return f.deliveries, nil }
func (f *fakeDownstream) Shipments(context.Context) ([]map[string]any, error) { return f.shipments, nil }
func (f *fakeDownstream) InventoryHealth(context.Context) (map[string]any, error) {
	return f.inventoryHealth, nil
}

func orderRow() pgwire.Row {
	return pgwire.Row{
		"id": strPtr("ord_1"), "sku": strPtr("sku-keyboard"), "qty": strPtr("2"),
		"total_cents": strPtr("25135"), "status": strPtr("created"), "priority": strPtr("standard"),
		"created_at": strPtr("2026-03-01T10:00:00Z"), "shipment_id": strPtr("shp-ord_1"),
		"carrier": strPtr("meridian-ground"), "tracking_code": strPtr("TRK-ABCDEFGH"),
		"shipment_status": strPtr("dispatched"), "receipt_shipment_id": strPtr("shp-ord_1"),
		"worker_pid": strPtr("4242"),
	}
}

func TestBuildDashboardMatchesLegacyShape(t *testing.T) {
	agg := &aggregator.Aggregator{
		Version: "meridian-admin-v5.0",
		Query: func(sql string) ([]pgwire.Row, error) {
			if strings.Contains(sql, "SELECT count(*)") {
				return []pgwire.Row{{
					"orders": strPtr("1"), "shipments": strPtr("1"), "receipts": strPtr("1"),
					"webhooks": strPtr("2"), "inventory_skus": strPtr("6"),
				}}, nil
			}
			return []pgwire.Row{orderRow()}, nil
		},
	}
	dashboard, err := agg.BuildDashboard(context.Background())
	if err != nil {
		t.Fatalf("BuildDashboard: %v", err)
	}
	if !dashboard.OK || dashboard.Version != "meridian-admin-v5.0" || len(dashboard.Orders) != 1 {
		t.Fatalf("dashboard = %+v", dashboard)
	}
	order := dashboard.Orders[0]
	if order["id"] != "ord_1" || order["qty"].(int) != 2 || order["total_cents"].(int) != 25135 {
		t.Fatalf("order = %v", order)
	}
	shipments, ok := order["shipment"].(map[string]any)
	if !ok || shipments["tracking_code"] != "TRK-ABCDEFGH" {
		t.Fatalf("shipment = %v", order["shipment"])
	}
	if _, ok := dashboard.Shipments["ord_1"]; !ok {
		t.Fatalf("shipments map = %v", dashboard.Shipments)
	}
	if receipt := dashboard.Receipts["ord_1"].(map[string]any); receipt["worker_pid"].(int) != 4242 {
		t.Fatalf("receipt = %v", receipt)
	}
	if dashboard.Counts["inventory_skus"] != 6 {
		t.Fatalf("counts = %v", dashboard.Counts)
	}
}

func TestBuildDashboardHandlesErrors(t *testing.T) {
	if _, err := (&aggregator.Aggregator{}).BuildDashboard(context.Background()); err == nil {
		t.Fatal("missing query should fail")
	}
	agg := &aggregator.Aggregator{Query: func(string) ([]pgwire.Row, error) {
		return nil, errors.New("db down")
	}}
	if _, err := agg.BuildDashboard(context.Background()); err == nil {
		t.Fatal("query error should surface")
	}
}

func TestOrderDetailFoundAndMissing(t *testing.T) {
	agg := &aggregator.Aggregator{Query: func(sql string) ([]pgwire.Row, error) {
		if strings.Contains(sql, "ord_missing") {
			return nil, nil
		}
		return []pgwire.Row{{
			"id": strPtr("ord_1"), "sku": strPtr("sku-keyboard"), "qty": strPtr("2"),
			"subtotal_cents": strPtr("25800"), "discount_cents": strPtr("2580"),
			"tax_cents": strPtr("1915"), "total_cents": strPtr("25135"),
			"currency": strPtr("USD"), "status": strPtr("created"), "priority": strPtr("standard"),
			"created_at": strPtr("2026-03-01T10:00:00Z"), "payment_id": strPtr("pay_1"),
			"shipment_id": nil, "receipt_shipment_id": nil,
		}}, nil
	}}
	detail, err := agg.OrderDetail(context.Background(), "ord_1")
	if err != nil || detail["total_cents"].(int) != 25135 {
		t.Fatalf("detail = %v, %v", detail, err)
	}
	if _, err := agg.OrderDetail(context.Background(), "ord_missing"); !errors.Is(err, aggregator.ErrNotFound) {
		t.Fatalf("missing err = %v", err)
	}
	if _, err := agg.OrderDetail(context.Background(), " "); err == nil {
		t.Fatal("empty order id should fail")
	}
}

func TestOverviewFansOutAndToleratesPartialErrors(t *testing.T) {
	downstream := &fakeDownstream{
		stock: []map[string]any{{"sku": "sku-keyboard"}},
		deliveries: []map[string]any{{"id": 1}},
		shipments: []map[string]any{{"id": "shp-ord_1"}},
	}
	agg := &aggregator.Aggregator{
		Version: "v5.0", Downstream: downstream,
		Now: func() time.Time { return time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC) },
		Query: func(sql string) ([]pgwire.Row, error) {
			switch {
			case strings.Contains(sql, "SELECT count(*)"):
				return []pgwire.Row{{"orders": strPtr("1"), "shipments": strPtr("1"), "receipts": strPtr("1"), "webhooks": strPtr("1"), "inventory_skus": strPtr("6")}}, nil
			case strings.Contains(sql, "FROM orders o LEFT JOIN shipments"):
				return []pgwire.Row{{
					"id": strPtr("ord_1"), "priority": strPtr("express"), "status": strPtr("created"),
					"created_at": strPtr("2026-03-01T08:00:00Z"), "shipment_id": strPtr("shp-ord_1"),
					"shipment_status": strPtr("dispatched"), "shipment_created_at": strPtr("2026-03-01T09:00:00Z"),
				}}, nil
			case strings.Contains(sql, "sum(total_cents)"):
				return []pgwire.Row{{"orders_total_cents": strPtr("1000"), "orders_count": strPtr("1"), "payments_total_cents": strPtr("1000"), "payments_count": strPtr("1")}}, nil
			default:
				return nil, nil
			}
		},
	}
	overview := agg.Overview(context.Background())
	if len(overview.Errors) != 0 {
		t.Fatalf("unexpected errors: %v", overview.Errors)
	}
	if overview.Dashboard == nil || len(overview.Stock) != 1 || len(overview.Deliveries) != 1 || len(overview.Shipments) != 1 {
		t.Fatalf("overview = %+v", overview)
	}
	if overview.Reconciliation == nil || !overview.Reconciliation.Balanced {
		t.Fatalf("reconciliation = %+v", overview.Reconciliation)
	}
	if overview.SLA == nil || overview.SLA.Checked != 1 {
		t.Fatalf("sla = %+v", overview.SLA)
	}
	// Without a query the dashboard/reconciliation/SLA sections fail but the
	// downstream sections still populate.
	partial := (&aggregator.Aggregator{Downstream: downstream}).Overview(context.Background())
	if len(partial.Errors) != 3 || partial.Dashboard != nil {
		t.Fatalf("partial = %+v", partial.Errors)
	}
	if partial.Errors["dashboard"] == "" || partial.Errors["sla"] == "" {
		t.Fatalf("missing errors: %v", partial.Errors)
	}
}

func TestSLADetection(t *testing.T) {
	agg := &aggregator.Aggregator{
		Now: func() time.Time { return time.Date(2026, 3, 2, 10, 0, 0, 0, time.UTC) },
		Query: func(string) ([]pgwire.Row, error) {
			return []pgwire.Row{
				{ // 26h old express order, not shipped -> breach (threshold 24)
					"id": strPtr("ord_late"), "priority": strPtr("express"), "status": strPtr("created"),
					"created_at": strPtr("2026-03-01T08:00:00Z"), "shipment_id": nil,
					"shipment_status": nil, "shipment_created_at": nil,
				},
				{ // standard order 10h old -> fine
					"id": strPtr("ord_ok"), "priority": strPtr("standard"), "status": strPtr("created"),
					"created_at": strPtr("2026-03-02T00:00:00Z"), "shipment_id": nil,
					"shipment_status": nil, "shipment_created_at": nil,
				},
				{ // shipped express in transit 60h -> breach (threshold 48)
					"id": strPtr("ord_transit"), "priority": strPtr("express"), "status": strPtr("created"),
					"created_at": strPtr("2026-02-28T00:00:00Z"), "shipment_id": strPtr("shp-t"),
					"shipment_status": strPtr("dispatched"), "shipment_created_at": strPtr("2026-02-27T22:00:00Z"),
				},
				{ // delivered shipment never breaches
					"id": strPtr("ord_done"), "priority": strPtr("express"), "status": strPtr("created"),
					"created_at": strPtr("2026-02-20T00:00:00Z"), "shipment_id": strPtr("shp-d"),
					"shipment_status": strPtr("delivered"), "shipment_created_at": strPtr("2026-02-20T00:00:00Z"),
				},
				{ // unparseable timestamp is skipped
					"id": strPtr("ord_bad"), "priority": strPtr("standard"), "status": strPtr("created"),
					"created_at": strPtr("not-a-date"), "shipment_id": nil,
				},
			}, nil
		},
	}
	report, err := agg.DetectSLABreaches(context.Background())
	if err != nil {
		t.Fatalf("DetectSLABreaches: %v", err)
	}
	if report.Checked != 5 || len(report.Breaches) != 2 {
		t.Fatalf("report = %+v", report)
	}
	if report.Breaches[0].OverageHours <= 0 || report.Breaches[1].OverageHours <= 0 {
		t.Fatalf("overage = %+v", report.Breaches)
	}
	if !aggregator.SLAFit("standard", 10) || aggregator.SLAFit("express", 30) {
		t.Fatal("SLAFit mismatch")
	}
}

func TestReconciliationAndSettlement(t *testing.T) {
	agg := &aggregator.Aggregator{Query: func(sql string) ([]pgwire.Row, error) {
		switch {
		case strings.Contains(sql, "GROUP BY"):
			return []pgwire.Row{{"currency": strPtr("USD"), "status": strPtr("created"), "n": strPtr("2"), "total_cents": strPtr("5000")}}, nil
		case strings.Contains(sql, "sum(total_cents)"):
			return []pgwire.Row{{"orders_total_cents": strPtr("5000"), "orders_count": strPtr("2"), "payments_total_cents": strPtr("4500"), "payments_count": strPtr("1")}}, nil
		case strings.Contains(sql, "NOT EXISTS"):
			return []pgwire.Row{{"order_ref": strPtr("ord_orphan"), "amount_cents": strPtr("4500"), "id": strPtr("pay_1")}}, nil
		case strings.Contains(sql, "payment_id"):
			return []pgwire.Row{{"id": strPtr("ord_unpaid"), "total_cents": strPtr("500")}}, nil
		default:
			return nil, nil
		}
	}}
	report, err := agg.Reconcile(context.Background())
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if report.Balanced || report.DifferenceCents != 500 || len(report.Anomalies) != 2 {
		t.Fatalf("reconciliation = %+v", report)
	}
	settlement, err := agg.Settlement(context.Background())
	if err != nil || len(settlement.Buckets) != 1 || settlement.TotalCents != 5000 {
		t.Fatalf("settlement = %+v, %v", settlement, err)
	}
	if aggregator.RoundCurrency(25135) != 251.35 || !aggregator.BalancedWithin(0, 0) {
		t.Fatal("money helper mismatch")
	}
	if _, err := (&aggregator.Aggregator{}).Reconcile(context.Background()); err == nil {
		t.Fatal("missing query should fail")
	}
}

func TestHTTPClientAgainstMockServers(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/health":
			_, _ = w.Write([]byte(`{"ok":true}`))
		case "/stock":
			_, _ = w.Write([]byte(`{"ok":true,"stock":[{"sku":"sku-keyboard","available":50}]}`))
		case "/deliveries":
			_, _ = w.Write([]byte(`{"ok":true,"deliveries":[{"id":1,"status":"delivered"}]}`))
		case "/shipments":
			_, _ = w.Write([]byte(`{"ok":true,"shipments":[{"id":"shp-ord_1"}]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	client := aggregator.NewHTTPClient(aggregator.Endpoints{
		Inventory: server.URL, Payments: server.URL, Shipping: server.URL, Webhooks: server.URL,
	}, time.Second)
	ctx := context.Background()
	if err := client.Health(ctx, "inventory"); err != nil {
		t.Fatalf("Health: %v", err)
	}
	if err := client.Health(ctx, "unknown"); err == nil {
		t.Fatal("unknown dependency should fail")
	}
	stock, err := client.Stock(ctx)
	if err != nil || len(stock) != 1 {
		t.Fatalf("Stock = %v, %v", stock, err)
	}
	if _, err := client.InventoryHealth(ctx); err != nil {
		t.Fatalf("InventoryHealth: %v", err)
	}
	deliveries, err := client.Deliveries(ctx)
	if err != nil || len(deliveries) != 1 {
		t.Fatalf("Deliveries = %v, %v", deliveries, err)
	}
	shipments, err := client.Shipments(ctx)
	if err != nil || len(shipments) != 1 {
		t.Fatalf("Shipments = %v, %v", shipments, err)
	}
	probes := aggregator.ProbeAll(ctx, client, "inventory", "payments")
	if len(probes) != 2 || !probes[0].OK || !probes[1].OK {
		t.Fatalf("probes = %+v", probes)
	}
	if err := aggregator.FetchJSON(ctx, server.Client(), server.URL+"/missing", &map[string]any{}); err == nil {
		t.Fatal("404 should fail FetchJSON")
	}
}
