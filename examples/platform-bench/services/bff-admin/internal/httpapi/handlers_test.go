package httpapi_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"meridian/services/bff-admin/internal/aggregator"
	"meridian/services/bff-admin/internal/httpapi"
	"meridian/services/go-shared/pgwire"
)

func ptr(value string) *string { return &value }

type fakeDownstream struct {
	healthErr error
	stock     []map[string]any
	deliveries []map[string]any
	shipments []map[string]any
}

func (f *fakeDownstream) Health(context.Context, string) error { return f.healthErr }
func (f *fakeDownstream) Stock(context.Context) ([]map[string]any, error) { return f.stock, nil }
func (f *fakeDownstream) Deliveries(context.Context) ([]map[string]any, error) { return f.deliveries, nil }
func (f *fakeDownstream) Shipments(context.Context) ([]map[string]any, error) { return f.shipments, nil }
func (f *fakeDownstream) InventoryHealth(context.Context) (map[string]any, error) {
	return map[string]any{"ok": true}, nil
}

func testAggregator() *aggregator.Aggregator {
	return &aggregator.Aggregator{
		Version: "meridian-admin-v5.0",
		Now:     func() time.Time { return time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC) },
		Query: func(sql string) ([]pgwire.Row, error) {
			switch {
			case strings.Contains(sql, "SELECT count(*)"):
				return []pgwire.Row{{"orders": ptr("1"), "shipments": ptr("1"), "receipts": ptr("1"), "webhooks": ptr("1"), "inventory_skus": ptr("6")}}, nil
			case strings.Contains(sql, "WHERE o.id = 'ord_missing'"):
				return nil, nil
			case strings.Contains(sql, "WHERE o.id ="):
				return []pgwire.Row{{
					"id": ptr("ord_1"), "sku": ptr("sku-keyboard"), "qty": ptr("2"),
					"subtotal_cents": ptr("25800"), "discount_cents": ptr("0"), "tax_cents": ptr("2128"),
					"total_cents": ptr("27928"), "currency": ptr("USD"), "status": ptr("created"),
					"priority": ptr("standard"), "created_at": ptr("2026-03-01T10:00:00Z"),
					"payment_id": ptr("pay_1"), "shipment_id": ptr("shp-ord_1"),
					"carrier": ptr("meridian-ground"), "tracking_code": ptr("TRK-ABCDEFGH"),
					"shipment_status": ptr("dispatched"), "receipt_shipment_id": nil, "worker_pid": nil,
				}}, nil
			case strings.Contains(sql, "LEFT JOIN shipments"):
				return []pgwire.Row{{
					"id": ptr("ord_1"), "sku": ptr("sku-keyboard"), "qty": ptr("2"),
					"total_cents": ptr("27928"), "status": ptr("created"), "priority": ptr("standard"),
					"created_at": ptr("2026-03-01T10:00:00Z"), "shipment_id": ptr("shp-ord_1"),
					"carrier": ptr("meridian-ground"), "tracking_code": ptr("TRK-ABCDEFGH"),
					"shipment_status": ptr("dispatched"), "receipt_shipment_id": nil, "worker_pid": nil,
				}}, nil
			case strings.Contains(sql, "sum(total_cents)"):
				return []pgwire.Row{{"orders_total_cents": ptr("27928"), "orders_count": ptr("1"), "payments_total_cents": ptr("27928"), "payments_count": ptr("1")}}, nil
			case strings.Contains(sql, "GROUP BY"):
				return []pgwire.Row{{"currency": ptr("USD"), "status": ptr("created"), "n": ptr("1"), "total_cents": ptr("27928")}}, nil
			default:
				return nil, nil
			}
		},
	}
}

func newApp(t *testing.T, downstream *fakeDownstream, pgErr error) *httpapi.App {
	t.Helper()
	agg := testAggregator()
	agg.Downstream = downstream
	app, err := httpapi.NewApp(httpapi.Config{
		Version:    "meridian-admin-v5.0",
		Aggregator: agg,
		Downstream: downstream,
		CheckPostgres: func(context.Context) error { return pgErr },
	})
	if err != nil {
		t.Fatalf("NewApp: %v", err)
	}
	return app
}

func TestHealthAndVersion(t *testing.T) {
	downstream := &fakeDownstream{}
	app := newApp(t, downstream, nil)
	rec := httptest.NewRecorder()
	app.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/health", nil))
	if rec.Code != 200 {
		t.Fatalf("health status = %d body=%s", rec.Code, rec.Body.String())
	}
	var payload map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &payload)
	if payload["ok"] != true || payload["version"] != "meridian-admin-v5.0" || payload["service"] != "bff-admin" {
		t.Fatalf("health = %v", payload)
	}

	unhealthy := &fakeDownstream{healthErr: errors.New("connection refused")}
	app = newApp(t, unhealthy, errors.New("pg down"))
	rec = httptest.NewRecorder()
	app.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/health", nil))
	if rec.Code != 503 {
		t.Fatalf("degraded health = %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "pg down") {
		t.Fatalf("degraded body = %s", rec.Body.String())
	}

	rec = httptest.NewRecorder()
	app.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/version", nil))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "meridian-admin-v5.0") {
		t.Fatalf("version = %d %s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	app.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/version", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST version = %d", rec.Code)
	}
}

func TestDashboardAndOrderDetailEndpoints(t *testing.T) {
	app := newApp(t, &fakeDownstream{}, nil)
	rec := httptest.NewRecorder()
	app.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/dashboard", nil))
	if rec.Code != 200 {
		t.Fatalf("dashboard = %d %s", rec.Code, rec.Body.String())
	}
	var dashboard map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &dashboard)
	if dashboard["version"] != "meridian-admin-v5.0" || len(dashboard["orders"].([]any)) != 1 {
		t.Fatalf("dashboard = %v", dashboard)
	}

	rec = httptest.NewRecorder()
	app.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/orders/ord_1", nil))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "TRK-ABCDEFGH") {
		t.Fatalf("order detail = %d %s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	app.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/orders/ord_missing", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("missing order = %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	app.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/orders/", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("empty order id = %d", rec.Code)
	}
}

func TestOverviewSLAReconciliationSettlement(t *testing.T) {
	downstream := &fakeDownstream{
		stock: []map[string]any{{"sku": "sku-keyboard", "warehouse": "us-west-1", "available": 50, "reserved": 0}},
		deliveries: []map[string]any{{"id": 1}},
		shipments: []map[string]any{{"id": "shp-ord_1", "order_id": "ord_1", "carrier": "meridian-ground", "tracking_code": "TRK-ABCDEFGH", "status": "dispatched"}},
	}
	app := newApp(t, downstream, nil)
	for _, path := range []string{"/api/overview", "/api/sla", "/api/reconciliation", "/api/settlement", "/api/inventory", "/metrics"} {
		rec := httptest.NewRecorder()
		app.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != 200 {
			t.Fatalf("%s status = %d body=%s", path, rec.Code, rec.Body.String())
		}
	}
	rec := httptest.NewRecorder()
	app.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/inventory", nil))
	if !strings.Contains(rec.Body.String(), "sku-keyboard") {
		t.Fatalf("inventory = %s", rec.Body.String())
	}
	rec = httptest.NewRecorder()
	app.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/metrics", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST metrics = %d", rec.Code)
	}
}

func TestLedgerAndWebhooksProxy(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/stock":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true,"stock":[{"sku":"sku-keyboard"}]}`))
		case "/deliveries":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true,"deliveries":[]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer upstream.Close()
	agg := testAggregator()
	app, err := httpapi.NewApp(httpapi.Config{
		Version: "meridian-admin-v5.0", Aggregator: agg,
		Downstream: &fakeDownstream{},
		Endpoints:  aggregator.Endpoints{Inventory: upstream.URL, Webhooks: upstream.URL},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/api/ledger", "/api/webhooks"} {
		rec := httptest.NewRecorder()
		app.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"ok":true`) {
			t.Fatalf("%s -> %d %s", path, rec.Code, rec.Body.String())
		}
	}
	rec := httptest.NewRecorder()
	app.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/ledger", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST ledger = %d", rec.Code)
	}
	broken, _ := httpapi.NewApp(httpapi.Config{
		Aggregator: agg, Downstream: &fakeDownstream{},
		Endpoints: aggregator.Endpoints{Inventory: "http://127.0.0.1:1", Webhooks: "http://127.0.0.1:1"},
	})
	rec = httptest.NewRecorder()
	broken.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/ledger", nil))
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("broken proxy = %d", rec.Code)
	}
}

func TestExportCSVJSONAndValidation(t *testing.T) {
	downstream := &fakeDownstream{
		stock: []map[string]any{{"sku": "sku-keyboard", "warehouse": "us-west-1", "available": 50, "reserved": 0}},
		shipments: []map[string]any{{"id": "shp-ord_1", "order_id": "ord_1", "carrier": "meridian-ground", "tracking_code": "TRK-ABCDEFGH", "status": "dispatched"}},
	}
	app := newApp(t, downstream, nil)
	handler := app.Handler()

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/export?resource=orders&format=csv", nil))
	if rec.Code != 200 {
		t.Fatalf("orders csv = %d %s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/csv") {
		t.Fatalf("content type = %q", ct)
	}
	lines := strings.Split(strings.TrimSpace(rec.Body.String()), "\n")
	if len(lines) != 2 || !strings.HasPrefix(lines[0], "id,sku,qty,total_cents") {
		t.Fatalf("csv = %q", rec.Body.String())
	}

	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/export?resource=shipments&format=json", nil))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"resource":"shipments"`) {
		t.Fatalf("shipments json = %d %s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/export?resource=stock&format=csv", nil))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "sku-keyboard") {
		t.Fatalf("stock csv = %d %s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/export?resource=bogus", nil))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown resource = %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/export?format=xml", nil))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown format = %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/export", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST export = %d", rec.Code)
	}
	if _, err := httpapi.NewApp(httpapi.Config{}); err == nil {
		t.Fatal("NewApp without aggregator should fail")
	}
}

func TestExportHelpers(t *testing.T) {
	rows := []map[string]any{
		{"id": "b", "sku": "=cmd()", "qty": 2, "total_cents": 100, "status": "created", "priority": "standard", "created_at": "t"},
		{"id": "a", "sku": "sku-keyboard", "qty": float64(1), "total_cents": float64(200), "status": "created", "priority": "standard", "created_at": "t"},
	}
	sorted := httpapi.SortRowsByKey(rows, "id")
	if sorted[0]["id"] != "a" || sorted[1]["id"] != "b" {
		t.Fatalf("sorted = %v", sorted)
	}
	var buffer strings.Builder
	if err := httpapi.WriteCSV(&buffer, httpapi.OrderColumns(), rows); err != nil {
		t.Fatalf("WriteCSV: %v", err)
	}
	if !strings.Contains(buffer.String(), "'=cmd()") {
		t.Fatalf("formula not neutralized: %q", buffer.String())
	}
	document := httpapi.BuildExportDocument("orders", nil, time.Unix(0, 0))
	if !document.OK || document.Count != 0 || document.Rows == nil {
		t.Fatalf("document = %+v", document)
	}
	if _, err := httpapi.EncodeJSON(map[string]any{"ok": true}); err != nil {
		t.Fatal(err)
	}
}
