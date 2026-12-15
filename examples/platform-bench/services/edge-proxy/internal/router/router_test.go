package router_test

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"meridian/services/edge-proxy/internal/router"
)

func testTargets() router.Targets {
	return router.Targets{
		router.TargetBFFStore: "http://127.0.0.1:8101",
		router.TargetBFFAdmin: "http://127.0.0.1:8102",
		router.TargetWebStore: "http://127.0.0.1:8201",
		router.TargetWebAdmin: "http://127.0.0.1:8202",
	}
}

func TestRouteTableMatchingAndRewrites(t *testing.T) {
	table := router.NewTable(testTargets())
	cases := []struct {
		path     string
		upstream router.Target
		rewrote  string
	}{
		{"/api/store/storefront", router.TargetBFFStore, "/api/storefront"},
		{"/api/store/checkout", router.TargetBFFStore, "/api/checkout"},
		{"/api/admin/version", router.TargetBFFAdmin, "/version"},
		{"/api/admin/dashboard", router.TargetBFFAdmin, "/api/dashboard"},
		{"/store", router.TargetWebStore, "/"},
		{"/store/bundle.js", router.TargetWebStore, "/bundle.js"},
		{"/admin", router.TargetWebAdmin, "/"},
		{"/admin/bundle.js", router.TargetWebAdmin, "/bundle.js"},
		{"/", router.TargetWebStore, "/"},
		{"/manifest.json", router.TargetWebStore, "/manifest.json"},
	}
	for _, tc := range cases {
		resolution := table.Match(tc.path)
		if !resolution.Matched || resolution.Upstream != tc.upstream || resolution.Path != tc.rewrote {
			t.Fatalf("Match(%q) = %+v", tc.path, resolution)
		}
		if resolution.TargetURL == "" {
			t.Fatalf("Match(%q) missing target url", tc.path)
		}
	}
	if match := table.Match(""); match.Path != "/" || match.Upstream != router.TargetWebStore {
		t.Fatalf("Match(empty) = %+v", match)
	}
	descriptions := table.Descriptions()
	if len(descriptions) != 6 || descriptions[0]["path"] != "/api/store/*" || descriptions[0]["target"] != "http://127.0.0.1:8101/api/*" {
		t.Fatalf("descriptions = %+v", descriptions)
	}
	if up := table.Upstreams(); len(up) != 4 || table.BaseURL(router.TargetWebAdmin) != "http://127.0.0.1:8202" {
		t.Fatalf("upstreams = %v", up)
	}
	slash := router.NewTable(router.Targets{router.TargetWebStore: "http://x/"})
	if slash.BaseURL(router.TargetWebStore) != "http://x" {
		t.Fatalf("trimmed base = %q", slash.BaseURL(router.TargetWebStore))
	}
}

func TestHeaderSanitization(t *testing.T) {
	src := http.Header{}
	src.Set("Connection", "X-Internal, Keep-Alive")
	src.Set("X-Internal", "secret")
	src.Set("Keep-Alive", "timeout=5")
	src.Set("X-Custom", "value")
	src.Set("X-Forwarded-For", "203.0.113.9")
	headers := router.SanitizeRequestHeaders(src, "req-123", "192.0.2.5:5555", "edge.local")
	if headers.Get("X-Internal") != "" || headers.Get("Keep-Alive") != "" {
		t.Fatalf("hop-by-hop headers leaked: %v", headers)
	}
	if headers.Get("X-Request-Id") != "req-123" || headers.Get("X-Forwarded-Host") != "edge.local" {
		t.Fatalf("headers = %v", headers)
	}
	if headers.Get("X-Forwarded-For") != "203.0.113.9, 192.0.2.5" {
		t.Fatalf("forwarded for = %q", headers.Get("X-Forwarded-For"))
	}
	if !router.IsHopByHop("TE") || router.IsHopByHop("Content-Type") {
		t.Fatal("IsHopByHop mismatch")
	}
	response := router.SanitizeResponseHeaders(http.Header{
		"Content-Type": {"application/json"}, "Trailer": {"x"}, "Server": {"upstream"},
	})
	router.StripInternalResponseHeaders(response)
	if response.Get("Content-Type") != "application/json" || response.Get("Trailer") != "" || response.Get("Server") != "" {
		t.Fatalf("response headers = %v", response)
	}
	if id := router.CorrelationID(&http.Request{Header: http.Header{"X-Request-Id": {"abc"}}}); id != "abc" {
		t.Fatalf("CorrelationID = %q", id)
	}
}

func TestBreakerBank(t *testing.T) {
	bank := router.NewBreakerBank(2, 50*time.Millisecond)
	if !bank.Allow(router.TargetBFFStore) {
		t.Fatal("fresh breaker should allow")
	}
	bank.Record(router.TargetBFFStore, false)
	if bank.State(router.TargetBFFStore) != "closed" {
		t.Fatalf("state = %s", bank.State(router.TargetBFFStore))
	}
	bank.Record(router.TargetBFFStore, false)
	if bank.State(router.TargetBFFStore) != "open" || bank.Allow(router.TargetBFFStore) {
		t.Fatalf("state = %s", bank.State(router.TargetBFFStore))
	}
	time.Sleep(70 * time.Millisecond)
	if !bank.Allow(router.TargetBFFStore) {
		t.Fatal("expired breaker should half-open")
	}
	bank.Trip(router.TargetBFFAdmin)
	if bank.State(router.TargetBFFAdmin) != "open" {
		t.Fatalf("tripped state = %s", bank.State(router.TargetBFFAdmin))
	}
	bank.Reset(router.TargetBFFAdmin)
	if bank.State(router.TargetBFFAdmin) != "closed" {
		t.Fatalf("reset state = %s", bank.State(router.TargetBFFAdmin))
	}
	snapshot := bank.Snapshot()
	if snapshot["bff_store"] == "" || snapshot["bff_admin"] != "closed" {
		t.Fatalf("snapshot = %v", snapshot)
	}
}

func TestHealthTrackerCachesAndAggregates(t *testing.T) {
	calls := map[router.Target]int{}
	var callsMu sync.Mutex
	probe := func(_ context.Context, baseURL string) bool {
		for target, targetURL := range testTargets() {
			if targetURL == baseURL {
				callsMu.Lock()
				calls[target]++
				callsMu.Unlock()
			}
		}
		return !strings.Contains(baseURL, "8102")
	}
	tracker := router.NewHealthTracker(testTargets(), 50*time.Millisecond, probe)
	deps := tracker.Deps(context.Background())
	if !deps["bff_store"] || deps["bff_admin"] || !deps["web_store"] || !deps["web_admin"] {
		t.Fatalf("deps = %v", deps)
	}
	tracker.Deps(context.Background())
	callsMu.Lock()
	storeCalls := calls[router.TargetBFFStore]
	callsMu.Unlock()
	if storeCalls != 1 {
		t.Fatalf("health cache not used: %v", calls)
	}
	tracker.Invalidate()
	tracker.Deps(context.Background())
	callsMu.Lock()
	storeCalls = calls[router.TargetBFFStore]
	callsMu.Unlock()
	if storeCalls != 2 {
		t.Fatalf("invalidate did not clear cache: %v", calls)
	}
	snapshot := tracker.Snapshot()
	if state, ok := snapshot["bff_admin"]; !ok || state.OK || state.Error == "" {
		t.Fatalf("snapshot = %v", snapshot)
	}
	if router.HTTPHealthProbe(nil)(context.Background(), "") {
		t.Fatal("empty base url probe should be false")
	}
}

func TestRetryPolicy(t *testing.T) {
	policy := router.DefaultRetryPolicy()
	if policy.Attempts(http.MethodGet) != 3 || policy.Attempts(http.MethodPost) != 1 {
		t.Fatalf("attempts get=%d post=%d", policy.Attempts(http.MethodGet), policy.Attempts(http.MethodPost))
	}
	if !router.RetryableMethod("HEAD") || router.RetryableMethod("POST") {
		t.Fatal("RetryableMethod mismatch")
	}
	if !router.RetryableStatus(502) || router.RetryableStatus(404) {
		t.Fatal("RetryableStatus mismatch")
	}
	if policy.Delay(0) != 40*time.Millisecond || policy.Delay(1) != 80*time.Millisecond || policy.Delay(10) != 400*time.Millisecond {
		t.Fatalf("delays = %v %v %v", policy.Delay(0), policy.Delay(1), policy.Delay(10))
	}
	if !policy.ShouldRetry(http.MethodGet, 503, nil, 1) {
		t.Fatal("expected retry on 503")
	}
	if policy.ShouldRetry(http.MethodPost, 503, nil, 1) {
		t.Fatal("POST must not retry")
	}
	if policy.ShouldRetry(http.MethodGet, 200, nil, 1) {
		t.Fatal("200 must not retry")
	}
	empty := router.RetryPolicy{MaxAttempts: 0}
	if empty.Attempts(http.MethodGet) != 1 {
		t.Fatal("zero max attempts should default to 1")
	}
}

func TestProxyMetricsSnapshot(t *testing.T) {
	metrics := router.NewProxyMetrics()
	metrics.ObserveRequest(router.TargetBFFStore, 200, 3*time.Millisecond)
	metrics.ObserveRequest(router.TargetBFFStore, 500, 9*time.Millisecond)
	metrics.ObserveRequest(router.TargetBFFStore, 0, time.Millisecond)
	metrics.ObserveRetry(router.TargetBFFStore)
	metrics.ObserveBreakerReject(router.TargetBFFAdmin)
	if metrics.TotalRequests() != 3 {
		t.Fatalf("total = %d", metrics.TotalRequests())
	}
	snapshot := metrics.Snapshot()
	upstreams := snapshot["upstreams"].(map[string]any)
	entry := upstreams["bff_store"].(map[string]any)
	stats := entry["metrics"].(router.UpstreamMetrics)
	if stats.Requests != 3 || stats.Errors != 2 || stats.Retries != 1 {
		t.Fatalf("stats = %+v", stats)
	}
	if stats.StatusClasses["2xx"] != 1 || stats.StatusClasses["5xx"] != 1 || stats.StatusClasses["error"] != 1 {
		t.Fatalf("classes = %v", stats.StatusClasses)
	}
	if entry["latency_p95_ms"] == nil {
		t.Fatal("missing p95")
	}
}
