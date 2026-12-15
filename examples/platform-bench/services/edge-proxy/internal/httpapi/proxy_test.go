package httpapi_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"meridian/services/edge-proxy/internal/httpapi"
	"meridian/services/edge-proxy/internal/router"
)

type upstreamRecorder struct {
	server *httptest.Server
	lastPath string
	lastMethod string
	lastHeader http.Header
	lastBody string
	status int
}

func newUpstream(t *testing.T, name string) *upstreamRecorder {
	t.Helper()
	recorder := &upstreamRecorder{status: 200}
	recorder.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		recorder.lastPath = r.URL.Path
		recorder.lastMethod = r.Method
		recorder.lastHeader = r.Header.Clone()
		recorder.lastBody = string(body)
		w.Header().Set("Content-Type", "application/json")
		if recorder.status != 200 {
			w.WriteHeader(recorder.status)
		}
		_, _ = w.Write([]byte(`{"ok":true,"upstream":"` + name + `"}`))
	}))
	t.Cleanup(recorder.server.Close)
	return recorder
}

func buildApp(t *testing.T, bffStore, bffAdmin, webStore, webAdmin string) *httpapi.App {
	t.Helper()
	targets := router.Targets{
		router.TargetBFFStore: bffStore,
		router.TargetBFFAdmin: bffAdmin,
		router.TargetWebStore: webStore,
		router.TargetWebAdmin: webAdmin,
	}
	app, err := httpapi.NewApp(httpapi.Config{
		Table:   router.NewTable(targets),
		Health:  router.NewHealthTracker(targets, time.Second, func(_ context.Context, base string) bool { return base != "" }),
		Retry:   router.RetryPolicy{MaxAttempts: 2, BaseDelay: time.Millisecond, MaxDelay: 2 * time.Millisecond},
	})
	if err != nil {
		t.Fatalf("NewApp: %v", err)
	}
	return app
}

func TestProxyRoutesForwardWithRewrites(t *testing.T) {
	storeBFF := newUpstream(t, "bff-store")
	adminBFF := newUpstream(t, "bff-admin")
	webStore := newUpstream(t, "web-store")
	webAdmin := newUpstream(t, "web-admin")
	app := buildApp(t, storeBFF.server.URL, adminBFF.server.URL, webStore.server.URL, webAdmin.server.URL)
	handler := app.Handler()

	req := httptest.NewRequest(http.MethodGet, "/api/store/storefront?limit=2", nil)
	req.Header.Set("X-Request-Id", "req-test")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != 200 || storeBFF.lastPath != "/api/storefront" || storeBFF.lastHeader.Get("X-Request-Id") != "req-test" {
		t.Fatalf("storefront: code=%d path=%q header=%v", rec.Code, storeBFF.lastPath, storeBFF.lastHeader)
	}
	if rec.Header().Get("X-Request-Id") != "req-test" {
		t.Fatalf("response request id = %q", rec.Header().Get("X-Request-Id"))
	}

	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/store/checkout", strings.NewReader(`{"sku":"sku-keyboard"}`)))
	if rec.Code != 200 || storeBFF.lastPath != "/api/checkout" || storeBFF.lastBody != `{"sku":"sku-keyboard"}` || storeBFF.lastMethod != http.MethodPost {
		t.Fatalf("checkout forward: code=%d path=%q body=%q", rec.Code, storeBFF.lastPath, storeBFF.lastBody)
	}

	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/admin/version", nil))
	if rec.Code != 200 || adminBFF.lastPath != "/version" {
		t.Fatalf("admin version: code=%d path=%q", rec.Code, adminBFF.lastPath)
	}
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/admin/dashboard", nil))
	if rec.Code != 200 || adminBFF.lastPath != "/api/dashboard" {
		t.Fatalf("admin dashboard: code=%d path=%q", rec.Code, adminBFF.lastPath)
	}
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/store", nil))
	if rec.Code != 200 || webStore.lastPath != "/" {
		t.Fatalf("store: code=%d path=%q", rec.Code, webStore.lastPath)
	}
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/store/bundle.js", nil))
	if rec.Code != 200 || webStore.lastPath != "/bundle.js" {
		t.Fatalf("store asset: code=%d path=%q", rec.Code, webStore.lastPath)
	}
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/admin/bundle.js", nil))
	if rec.Code != 200 || webAdmin.lastPath != "/bundle.js" {
		t.Fatalf("admin asset: code=%d path=%q", rec.Code, webAdmin.lastPath)
	}
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != 200 || webStore.lastPath != "/" {
		t.Fatalf("root: code=%d path=%q", rec.Code, webStore.lastPath)
	}
}

func TestHealthRoutesAndMetricsEndpoints(t *testing.T) {
	storeBFF := newUpstream(t, "bff-store")
	adminBFF := newUpstream(t, "bff-admin")
	webStore := newUpstream(t, "web-store")
	webAdmin := newUpstream(t, "web-admin")
	app := buildApp(t, storeBFF.server.URL, adminBFF.server.URL, webStore.server.URL, webAdmin.server.URL)
	handler := app.Handler()

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/health", nil))
	if rec.Code != 200 {
		t.Fatalf("health = %d %s", rec.Code, rec.Body.String())
	}
	var health map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &health)
	deps := health["deps"].(map[string]any)
	if health["ok"] != true || deps["bff_store"] != true || deps["web_admin"] != true {
		t.Fatalf("health = %v", health)
	}
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/routes", nil))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "/api/store/*") || !strings.Contains(rec.Body.String(), "/api/admin/version") {
		t.Fatalf("routes = %d %s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "bff_store") {
		t.Fatalf("metrics = %d %s", rec.Code, rec.Body.String())
	}
	for _, method := range []string{http.MethodPost} {
		rec = httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(method, "/health", nil))
		if rec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("%s /health = %d", method, rec.Code)
		}
	}
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/routes", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST routes = %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/metrics", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST metrics = %d", rec.Code)
	}
}

type flakyTransport struct {
	failures int32
	calls    int32
	status   int
}

func (f *flakyTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	attempt := atomic.AddInt32(&f.calls, 1)
	if attempt <= atomic.LoadInt32(&f.failures) {
		return nil, io.ErrUnexpectedEOF
	}
	body := io.NopCloser(strings.NewReader(`{"ok":true}`))
	return &http.Response{
		StatusCode: f.status, Body: body, Header: http.Header{"Content-Type": {"application/json"}},
		Request: req,
	}, nil
}

func TestRetryAndBreakerOnTransportFailure(t *testing.T) {
	targets := router.Targets{
		router.TargetBFFStore: "http://upstream-store",
		router.TargetBFFAdmin: "http://upstream-admin",
		router.TargetWebStore: "http://upstream-web",
		router.TargetWebAdmin: "http://upstream-admin",
	}
	transport := &flakyTransport{failures: 1, status: 200}
	metrics := router.NewProxyMetrics()
	breakers := router.NewBreakerBank(1, time.Minute)
	app, err := httpapi.NewApp(httpapi.Config{
		Table:     router.NewTable(targets),
		Health:    router.NewHealthTracker(targets, time.Second, func(context.Context, string) bool { return true }),
		Breakers:  breakers,
		Metrics:   metrics,
		Transport: transport,
		Retry:     router.RetryPolicy{MaxAttempts: 2, BaseDelay: time.Millisecond, MaxDelay: time.Millisecond},
	})
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	app.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/store/storefront", nil))
	if rec.Code != 200 {
		t.Fatalf("GET retry status = %d body=%s", rec.Code, rec.Body.String())
	}
	if atomic.LoadInt32(&transport.calls) != 2 {
		t.Fatalf("calls = %d", transport.calls)
	}
	// First failure trips the threshold=1 breaker; second request is rejected.
	transport.status = 502
	rec = httptest.NewRecorder()
	app.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/store/storefront", nil))
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("failing status = %d body=%s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	app.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/store/storefront", nil))
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "circuit open") {
		t.Fatalf("open breaker = %d %s", rec.Code, rec.Body.String())
	}
	snapshot := metrics.Snapshot()
	if snapshot["service"] != "edge-proxy" {
		t.Fatalf("snapshot = %v", snapshot)
	}
	if breakers.State(router.TargetBFFStore) != "open" {
		t.Fatalf("breaker state = %s", breakers.State(router.TargetBFFStore))
	}
}

func TestPostIsNotRetried(t *testing.T) {
	targets := router.Targets{
		router.TargetBFFStore: "http://upstream-store",
		router.TargetBFFAdmin: "http://upstream-admin",
		router.TargetWebStore: "http://upstream-web",
		router.TargetWebAdmin: "http://upstream-admin",
	}
	transport := &flakyTransport{failures: 5, status: 200}
	app, err := httpapi.NewApp(httpapi.Config{
		Table:     router.NewTable(targets),
		Health:    router.NewHealthTracker(targets, time.Second, func(context.Context, string) bool { return true }),
		Transport: transport,
		Retry:     router.RetryPolicy{MaxAttempts: 3, BaseDelay: time.Millisecond, MaxDelay: time.Millisecond},
	})
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	app.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/store/checkout", strings.NewReader(`{}`)))
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("POST failure = %d", rec.Code)
	}
	if atomic.LoadInt32(&transport.calls) != 1 {
		t.Fatalf("POST should not be retried: calls=%d", transport.calls)
	}
	if _, err := httpapi.NewApp(httpapi.Config{}); err == nil {
		t.Fatal("NewApp without table should fail")
	}
}
