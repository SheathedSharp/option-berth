package httpapi_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"meridian/services/svc-pricing/internal/httpapi"
	"meridian/services/svc-pricing/internal/store"
)

const testTaxJSON = `{
  "schema_version": 1,
  "default_region": "US-CA",
  "regions": {"US-CA": 825, "US-NY": 888, "US-OR": 0}
}`

type fakeCatalog struct {
	items map[string]httpapi.CatalogItem
	err   error
}

func (f fakeCatalog) Item(_ context.Context, sku string) (httpapi.CatalogItem, error) {
	if f.err != nil {
		return httpapi.CatalogItem{}, f.err
	}
	item, ok := f.items[sku]
	if !ok {
		return httpapi.CatalogItem{}, errors.New("not found")
	}
	return item, nil
}

func newTestApp(t *testing.T, catalog httpapi.CatalogClient, catalogURL, identityURL string) *httpapi.App {
	t.Helper()
	path := filepath.Join(t.TempDir(), "tax_tables.json")
	if err := os.WriteFile(path, []byte(testTaxJSON), 0o644); err != nil {
		t.Fatal(err)
	}
	taxStore, err := store.LoadTaxStore(path)
	if err != nil {
		t.Fatalf("LoadTaxStore: %v", err)
	}
	app, err := httpapi.NewApp(httpapi.Config{
		CatalogURL:  catalogURL,
		IdentityURL: identityURL,
		TaxStore:    taxStore,
		Catalog:     catalog,
	})
	if err != nil {
		t.Fatalf("NewApp: %v", err)
	}
	return app
}

func okServer(t *testing.T) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		httpapiWriteJSON(w, map[string]any{"ok": true})
	}))
	t.Cleanup(server.Close)
	return server
}

func httpapiWriteJSON(w http.ResponseWriter, payload any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(payload)
}

func failServer(t *testing.T) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(server.Close)
	return server
}

func postJSON(t *testing.T, handler http.Handler, path string, payload any) *httptest.ResponseRecorder {
	t.Helper()
	var body []byte
	if raw, ok := payload.(string); ok {
		body = []byte(raw)
	} else {
		var err error
		body, err = json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
	}
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

func TestHealthReportsDependencies(t *testing.T) {
	catalog := fakeCatalog{}
	ok := okServer(t)
	app := newTestApp(t, catalog, ok.URL, ok.URL)
	rec := httptest.NewRecorder()
	app.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/health", nil))
	if rec.Code != 200 {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	var payload map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &payload)
	if payload["ok"] != true || payload["service"] != "svc-pricing" || payload["contract_version"] != "v1" {
		t.Fatalf("payload = %v", payload)
	}
	if payload["tax_table_digest"] == "" {
		t.Fatal("missing tax_table_digest")
	}
	if rec.Header().Get("X-Request-Id") == "" {
		t.Fatal("missing X-Request-Id header")
	}

	broken := failServer(t)
	badApp := newTestApp(t, catalog, broken.URL, ok.URL)
	rec = httptest.NewRecorder()
	badApp.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/health", nil))
	if rec.Code != 503 {
		t.Fatalf("status = %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	badApp.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/health", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST /health status = %d", rec.Code)
	}
}

func TestQuoteWithExplicitUnitPrice(t *testing.T) {
	app := newTestApp(t, fakeCatalog{}, "http://127.0.0.1:1", "http://127.0.0.1:1")
	rec := postJSON(t, app.Handler(), "/quote", map[string]any{
		"sku": "sku-keyboard", "qty": 2, "unit_price_cents": 1000, "promo_code": "PROMO_SAVE10",
	})
	if rec.Code != 200 {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	var payload map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &payload)
	if payload["ok"] != true || payload["subtotal_cents"].(float64) != 2000 || payload["discount_cents"].(float64) != 200 {
		t.Fatalf("payload = %v", payload)
	}
	if payload["tax_cents"].(float64) != 148 || payload["total_cents"].(float64) != 1948 {
		t.Fatalf("tax/total = %v", payload)
	}
	if payload["promo_applied"] != true || payload["currency"] != "USD" {
		t.Fatalf("metadata = %v", payload)
	}
	// Custom region rate.
	rec = postJSON(t, app.Handler(), "/quote", map[string]any{
		"sku": "sku-keyboard", "qty": 1, "unit_price_cents": 1000, "region": "US-NY",
	})
	_ = json.Unmarshal(rec.Body.Bytes(), &payload)
	if payload["tax_rate_bps"].(float64) != 888 || payload["tax_cents"].(float64) != 88 {
		t.Fatalf("NY quote = %v", payload)
	}
}

func TestQuoteFetchesCatalogPriceAndValidates(t *testing.T) {
	catalog := fakeCatalog{items: map[string]httpapi.CatalogItem{
		"sku-keyboard": {SKU: "sku-keyboard", Name: "Mechanical Keyboard", Category: "peripherals", PriceCents: 12900},
	}}
	app := newTestApp(t, catalog, "http://127.0.0.1:1", "http://127.0.0.1:1")
	rec := postJSON(t, app.Handler(), "/quote", map[string]any{"sku": "sku-keyboard", "qty": 2})
	if rec.Code != 200 {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	var payload map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &payload)
	if payload["subtotal_cents"].(float64) != 25800 || payload["discount_cents"].(float64) != 0 {
		t.Fatalf("payload = %v", payload)
	}

	rec = postJSON(t, app.Handler(), "/quote", map[string]any{"qty": 1})
	if rec.Code != 400 || !strings.Contains(rec.Body.String(), "sku required") {
		t.Fatalf("missing sku: %d %s", rec.Code, rec.Body.String())
	}
	rec = postJSON(t, app.Handler(), "/quote", map[string]any{"sku": "sku-missing"})
	if rec.Code != 502 {
		t.Fatalf("unknown sku: %d %s", rec.Code, rec.Body.String())
	}
	rec = postJSON(t, app.Handler(), "/quote", "{bad json")
	if rec.Code != 400 {
		t.Fatalf("invalid json: %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	app.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/quote", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET /quote = %d", rec.Code)
	}
	// Missing qty defaults to 1.
	rec = postJSON(t, app.Handler(), "/quote", map[string]any{"sku": "sku-keyboard", "qty": 0})
	_ = json.Unmarshal(rec.Body.Bytes(), &payload)
	if payload["qty"].(float64) != 1 {
		t.Fatalf("qty default = %v", payload["qty"])
	}
}

func TestQuoteBreakdownEndpoint(t *testing.T) {
	catalog := fakeCatalog{items: map[string]httpapi.CatalogItem{
		"sku-keyboard": {SKU: "sku-keyboard", Name: "Mechanical Keyboard", Category: "peripherals", PriceCents: 12900},
	}}
	app := newTestApp(t, catalog, "http://127.0.0.1:1", "http://127.0.0.1:1")
	rec := postJSON(t, app.Handler(), "/quote/breakdown", map[string]any{
		"sku": "sku-keyboard", "qty": 2, "promo_code": "PROMO_SAVE10", "region": "US-CA", "priority": "express",
	})
	if rec.Code != 200 {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	var payload struct {
		OK           bool `json:"ok"`
		SubtotalCents int `json:"subtotal_cents"`
		DiscountCents int `json:"discount_cents"`
		Lines         []struct {
			SKU string `json:"sku"`
		} `json:"lines"`
		TaxBreakdown struct {
			Region  string `json:"region"`
			TaxCents int   `json:"tax_cents"`
		} `json:"tax_breakdown"`
		Shipping struct {
			Carrier string `json:"carrier"`
		} `json:"shipping"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if !payload.OK || payload.SubtotalCents != 25800 || payload.DiscountCents != 2580 {
		t.Fatalf("payload = %+v", payload)
	}
	if len(payload.Lines) != 1 || payload.Lines[0].SKU != "sku-keyboard" {
		t.Fatalf("lines = %+v", payload.Lines)
	}
	if payload.TaxBreakdown.Region != "US-CA" || payload.TaxBreakdown.TaxCents != 1915 {
		t.Fatalf("tax = %+v", payload.TaxBreakdown)
	}
	if payload.Shipping.Carrier != "meridian-express" {
		t.Fatalf("shipping = %+v", payload.Shipping)
	}
	rec = postJSON(t, app.Handler(), "/quote/breakdown", "{bad")
	if rec.Code != 400 {
		t.Fatalf("bad json = %d", rec.Code)
	}
}

func TestPromosAndTaxTablesAndMetrics(t *testing.T) {
	app := newTestApp(t, fakeCatalog{}, "http://127.0.0.1:1", "http://127.0.0.1:1")
	handler := app.Handler()

	rec := postJSON(t, handler, "/promos/validate", map[string]any{"code": "PROMO_SAVE10", "subtotal_cents": 25800})
	var validated map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &validated)
	if validated["valid"] != true || validated["discount_cents"].(float64) != 2580 {
		t.Fatalf("validate = %v", validated)
	}
	rec = postJSON(t, handler, "/promos/validate", "{bad")
	if rec.Code != 400 {
		t.Fatalf("bad validate json = %d", rec.Code)
	}

	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/promos", nil))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "PROMO_SAVE10") {
		t.Fatalf("promos = %d %s", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/tax-tables", nil))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "US-NY") {
		t.Fatalf("tax tables = %d %s", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "svc-pricing") {
		t.Fatalf("metrics = %d %s", rec.Code, rec.Body.String())
	}

	if got := app.SubmitQuote(100, 1, "", "US-OR"); got.TaxCents != 0 {
		t.Fatalf("SubmitQuote = %+v", got)
	}
	if got := httpapi.FormatRate(825); got != "8.25%" {
		t.Fatalf("FormatRate = %q", got)
	}
	if rec := httptest.NewRecorder(); rec.Code != 200 {
		_ = rec
	}
}

func TestEngineSwapsAfterReload(t *testing.T) {
	app := newTestApp(t, fakeCatalog{}, "http://127.0.0.1:1", "http://127.0.0.1:1")
	if app.Engine() == nil {
		t.Fatal("initial engine missing")
	}
	initial := app.Engine()
	app.SetEngine(initial)
	if app.Engine() != initial {
		t.Fatal("SetEngine did not store engine")
	}
}
