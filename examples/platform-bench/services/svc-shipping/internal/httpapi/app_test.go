package httpapi_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"meridian/services/svc-shipping/internal/events"
	"meridian/services/svc-shipping/internal/httpapi"
	"meridian/services/svc-shipping/internal/repository"
)

func newTestApp(t *testing.T, pgOK, natsOK bool) (*httpapi.App, *repository.MemoryRepository, *events.MemoryPublisher) {
	t.Helper()
	repo := repository.NewMemoryRepository()
	publisher := &events.MemoryPublisher{}
	app, err := httpapi.NewApp(httpapi.Config{
		Repository: repo,
		Publisher:  publisher,
		PostgresOK: func(context.Context) bool { return pgOK },
		NATSOK:     func(context.Context) bool { return natsOK },
	})
	if err != nil {
		t.Fatalf("NewApp: %v", err)
	}
	return app, repo, publisher
}

func post(t *testing.T, handler http.Handler, path string, payload any) *httptest.ResponseRecorder {
	t.Helper()
	var body []byte
	switch typed := payload.(type) {
	case string:
		body = []byte(typed)
	default:
		var err error
		body, err = json.Marshal(typed)
		if err != nil {
			t.Fatal(err)
		}
	}
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

func TestHealthStates(t *testing.T) {
	app, _, _ := newTestApp(t, true, true)
	rec := httptest.NewRecorder()
	app.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/health", nil))
	if rec.Code != 200 {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	var payload map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &payload)
	deps := payload["deps"].(map[string]any)
	if payload["ok"] != true || deps["postgres"] != "ok" || deps["nats"] != "ok" {
		t.Fatalf("payload = %v", payload)
	}
	degraded, _, _ := newTestApp(t, true, false)
	rec = httptest.NewRecorder()
	degraded.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/health", nil))
	if rec.Code != 503 {
		t.Fatalf("degraded status = %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "unavailable") {
		t.Fatalf("degraded body = %s", rec.Body.String())
	}
	rec = httptest.NewRecorder()
	app.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/health", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST health = %d", rec.Code)
	}
}

func TestDispatchCreatesShipmentIdempotentlyAndPublishes(t *testing.T) {
	app, repo, publisher := newTestApp(t, true, true)
	handler := app.Handler()
	rec := post(t, handler, "/dispatch", map[string]any{"order_id": "ord_1", "priority": "express"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	var payload map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &payload)
	if payload["shipment_id"] != "shp-ord_1" || payload["carrier"] != "meridian-express" || payload["fee_cents"].(float64) != 1200 {
		t.Fatalf("payload = %v", payload)
	}
	tracking := payload["tracking_code"].(string)
	if !strings.HasPrefix(tracking, "TRK-") || len(tracking) != 12 {
		t.Fatalf("tracking = %q", tracking)
	}
	if len(publisher.Events) != 1 || publisher.Events[0].OrderID != "ord_1" {
		t.Fatalf("events = %+v", publisher.Events)
	}
	if count, _ := repo.Count(context.Background()); count != 1 {
		t.Fatalf("count = %d", count)
	}
	// Duplicate dispatch reuses stored shipment/tracking.
	rec = post(t, handler, "/dispatch", map[string]any{"order_id": "ord_1"})
	_ = json.Unmarshal(rec.Body.Bytes(), &payload)
	if payload["tracking_code"] != tracking || payload["carrier"] != "meridian-express" {
		t.Fatalf("idempotent payload = %v", payload)
	}
	if count, _ := repo.Count(context.Background()); count != 1 {
		t.Fatalf("duplicate created row: count=%d", count)
	}
	// Validation and method handling.
	rec = post(t, handler, "/dispatch", map[string]any{"order_id": "  "})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("missing order status = %d", rec.Code)
	}
	rec = post(t, handler, "/dispatch", "{bad")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("bad json status = %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/dispatch", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET dispatch = %d", rec.Code)
	}
}

func TestDispatchPersistsFailureAs503(t *testing.T) {
	app, repo, _ := newTestApp(t, true, true)
	repo.SetCreateError(context.DeadlineExceeded)
	rec := post(t, app.Handler(), "/dispatch", map[string]any{"order_id": "ord_fail"})
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d", rec.Code)
	}
}

func TestShipmentsEndpoints(t *testing.T) {
	app, _, _ := newTestApp(t, true, true)
	handler := app.Handler()
	post(t, handler, "/dispatch", map[string]any{"order_id": "ord_a"})
	post(t, handler, "/dispatch", map[string]any{"order_id": "ord_b"})
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/shipments", nil))
	if rec.Code != 200 {
		t.Fatalf("list status = %d", rec.Code)
	}
	var payload struct {
		OK        bool                     `json:"ok"`
		Shipments []map[string]any `json:"shipments"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &payload)
	if !payload.OK || len(payload.Shipments) != 2 || payload.Shipments[0]["order_id"] != "ord_b" {
		t.Fatalf("shipments = %+v", payload)
	}
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/shipments/shp-ord_a", nil))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "shp-ord_a") {
		t.Fatalf("get by id = %d %s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/shipments/shp-missing", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("missing id = %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/shipments/shp-ord_a/label?destination=US-CA", nil))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "MER|SHP-ORD_A") {
		t.Fatalf("label = %d %s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/shipments/", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("empty id = %d", rec.Code)
	}
}

func TestRateEstimateAndMetrics(t *testing.T) {
	app, _, _ := newTestApp(t, true, true)
	handler := app.Handler()
	rec := post(t, handler, "/rates/estimate", map[string]any{
		"region": "US-CA", "priority": "express", "weight_grams": 1200,
		"length_cm": 30, "width_cm": 20, "height_cm": 15, "declared_cents": 12900,
	})
	if rec.Code != 200 {
		t.Fatalf("estimate status = %d body=%s", rec.Code, rec.Body.String())
	}
	var payload map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &payload)
	selected := payload["selected"].(map[string]any)
	if selected["carrier"] != "meridian-express" {
		t.Fatalf("selected = %v", selected)
	}
	if _, ok := payload["weight"]; !ok {
		t.Fatal("missing weight explain")
	}
	rec = post(t, handler, "/rates/estimate", map[string]any{"weight_grams": -5, "length_cm": 1, "width_cm": 1, "height_cm": 1})
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("invalid estimate = %d", rec.Code)
	}
	rec = post(t, handler, "/rates/estimate", "{bad")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("bad estimate json = %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "carrier_count") {
		t.Fatalf("metrics = %d %s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/metrics", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST metrics = %d", rec.Code)
	}
	if _, err := httpapi.NewApp(httpapi.Config{}); err == nil {
		t.Fatal("NewApp without repository should fail")
	}
}
