package kit_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"meridian/services/go-shared/kit"
)

func TestLoggerWritesStructuredJSONAndFiltersLevels(t *testing.T) {
	var out, errOut bytes.Buffer
	restore := kit.SetSinks(&out, &errOut)
	defer restore()
	t.Setenv("LOG_LEVEL", "WARN")
	logger := kit.NewLogger("svc-test").With(map[string]any{"component": "unit"})
	logger.Info("", "ignored info", nil)
	logger.Warn("W_DEMO", "visible warn", map[string]any{"value": 3})
	if out.Len() != 0 {
		t.Fatalf("info should be filtered at WARN: %s", out.String())
	}
	line := strings.TrimSpace(errOut.String())
	var record map[string]any
	if err := json.Unmarshal([]byte(line), &record); err != nil {
		t.Fatalf("log line is not JSON: %v (%q)", err, line)
	}
	if record["level"] != "WARN" || record["code"] != "W_DEMO" || record["component"] != "unit" {
		t.Fatalf("record = %v", record)
	}
	if record["service"] != "svc-test" {
		t.Fatalf("service = %v", record["service"])
	}
}

func TestRequestIDAndAccessLogMiddleware(t *testing.T) {
	var out, errOut bytes.Buffer
	restore := kit.SetSinks(&out, &errOut)
	defer restore()
	logger := kit.NewLogger("svc-test")
	handler := kit.Chain(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			id := kit.RequestIDFromContext(r.Context())
			kit.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "request_id": id})
		}),
		kit.RequestIDMiddleware(),
		kit.AccessLogMiddleware(logger),
		kit.RecoveryMiddleware(logger),
	)
	req := httptest.NewRequest(http.MethodGet, "/ping", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("status = %d", rec.Code)
	}
	if rec.Header().Get("X-Request-Id") == "" {
		t.Fatal("response missing X-Request-Id")
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || body["request_id"] == "" {
		t.Fatalf("body = %s", rec.Body.String())
	}
	if !strings.Contains(out.String(), `"msg":"http_request"`) {
		t.Fatalf("missing access log: %s", out.String())
	}

	req2 := httptest.NewRequest(http.MethodGet, "/ping", nil)
	req2.Header.Set("X-Request-Id", "upstream-42")
	rec2 := httptest.NewRecorder()
	handler.ServeHTTP(rec2, req2)
	if rec2.Header().Get("X-Request-Id") != "upstream-42" {
		t.Fatalf("correlation id not preserved: %q", rec2.Header().Get("X-Request-Id"))
	}
}

func TestRecoveryMiddlewareConvertsPanic(t *testing.T) {
	var out, errOut bytes.Buffer
	restore := kit.SetSinks(&out, &errOut)
	defer restore()
	logger := kit.NewLogger("svc-test")
	handler := kit.Chain(
		http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic("boom") }),
		kit.RecoveryMiddleware(logger),
	)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d", rec.Code)
	}
	if !strings.Contains(errOut.String(), "handler panic recovered") {
		t.Fatalf("panic not logged: %s", errOut.String())
	}
}

func TestRateLimiterBurstAndRefill(t *testing.T) {
	limiter := kit.NewRateLimiter(2, 2)
	if ok, _ := limiter.Allow("a"); !ok {
		t.Fatal("first request should pass")
	}
	if ok, _ := limiter.Allow("a"); !ok {
		t.Fatal("second request should pass")
	}
	if ok, wait := limiter.Allow("a"); ok || wait <= 0 {
		t.Fatalf("third request should be limited, ok=%v wait=%v", ok, wait)
	}
	if ok, _ := limiter.Allow("b"); !ok {
		t.Fatal("independent keys must have independent buckets")
	}
}

func TestCircuitBreakerLifecycle(t *testing.T) {
	breaker := kit.NewCircuitBreaker("catalog", 2, time.Millisecond)
	if err := breaker.Execute(func() error { return errors.New("fail") }); err == nil {
		t.Fatal("expected failure")
	}
	if breaker.State() != "closed" {
		t.Fatalf("state = %s", breaker.State())
	}
	_ = breaker.Execute(func() error { return errors.New("fail") })
	if breaker.State() != "open" {
		t.Fatalf("state = %s", breaker.State())
	}
	if err := breaker.Execute(func() error { return nil }); !errors.Is(err, kit.ErrCircuitOpen) {
		t.Fatalf("expected circuit open, got %v", err)
	}
	time.Sleep(3 * time.Millisecond)
	if !breaker.Allow() {
		t.Fatal("breaker should allow half-open probe after cooldown")
	}
	breaker.Record(true)
	if breaker.State() != "closed" {
		t.Fatalf("state after success = %s", breaker.State())
	}
}

func TestRetryStopsAfterSuccessAndOnPermanentError(t *testing.T) {
	ctx := context.Background()
	attempts := 0
	err := kit.Retry(ctx, kit.RetryOptions{
		Attempts:  3,
		BaseDelay: time.Millisecond,
		Sleep:     func(time.Duration) {},
	}, func(attempt int) error {
		attempts = attempt
		if attempt < 3 {
			return errors.New("transient")
		}
		return nil
	})
	if err != nil || attempts != 3 {
		t.Fatalf("err=%v attempts=%d", err, attempts)
	}
	permanent := errors.New("bad request")
	attempts = 0
	err = kit.Retry(ctx, kit.RetryOptions{
		Attempts:  5,
		BaseDelay: time.Millisecond,
		Sleep:     func(time.Duration) {},
		ShouldRetry: func(err error) bool {
			return !errors.Is(err, permanent)
		},
	}, func(int) error {
		attempts++
		return permanent
	})
	if !errors.Is(err, permanent) || attempts != 1 {
		t.Fatalf("err=%v attempts=%d", err, attempts)
	}
}

func TestHealthRegistryCachesAndMarksOptional(t *testing.T) {
	registry := kit.NewRegistry(10 * time.Second)
	calls := 0
	registry.Register(kit.Probe{Name: "postgres", Check: func(context.Context) error {
		calls++
		return nil
	}})
	registry.Register(kit.Probe{Name: "kms", Optional: true, Check: func(context.Context) error {
		return errors.New("refused")
	}})
	report := registry.Check(context.Background())
	if !report.OK {
		t.Fatalf("optional failure must not fail report: %+v", report)
	}
	if report.Deps["postgres"] != "ok" || report.Deps["kms"] != "refused" {
		t.Fatalf("deps = %v", report.Deps)
	}
	registry.Check(context.Background())
	if calls != 1 {
		t.Fatalf("cached probe called %d times", calls)
	}
	registry.ResetCache()
	registry.Check(context.Background())
	if calls != 2 {
		t.Fatalf("reset probe called %d times", calls)
	}

	handler := &kit.HealthHandler{Service: "svc-test", Registry: registry, Extra: map[string]any{"version": "v6"}}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/health", nil))
	if rec.Code != 200 {
		t.Fatalf("status = %d", rec.Code)
	}
	var payload map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &payload)
	if payload["version"] != "v6" || payload["ok"] != true {
		t.Fatalf("payload = %v", payload)
	}
}

func TestHealthHandlerReturns503OnRequiredFailure(t *testing.T) {
	registry := kit.NewRegistry(time.Second)
	registry.Register(kit.Probe{Name: "redis", Check: func(context.Context) error {
		return errors.New("connection refused")
	}})
	handler := &kit.HealthHandler{Service: "svc-test", Registry: registry}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/health", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "connection refused") {
		t.Fatalf("body = %s", rec.Body.String())
	}
}

func TestLatencyHistogramSnapshot(t *testing.T) {
	h := kit.NewLatencyHistogram(5, 10, 50)
	for _, sample := range []float64{2, 7, 7, 30, 100} {
		h.Observe(sample)
	}
	snap := h.Snapshot()
	if snap["count"].(uint64) != 5 {
		t.Fatalf("count = %v", snap["count"])
	}
	buckets := snap["buckets"].(map[string]uint64)
	if buckets["5"] != 1 || buckets["10"] != 3 || buckets["50"] != 4 || buckets["+Inf"] != 5 {
		t.Fatalf("buckets = %v", buckets)
	}
	if snap["max_ms"].(float64) != 100 {
		t.Fatalf("max = %v", snap["max_ms"])
	}
}

func TestOperationalChatterEmitsAndStops(t *testing.T) {
	var mu sync.Mutex
	var out, errOut bytes.Buffer
	restore := kit.SetSinks(&lockedWriter{mu: &mu, w: &out}, &lockedWriter{mu: &mu, w: &errOut})
	defer restore()
	t.Setenv("LOG_LEVEL", "DEBUG")
	logger := kit.NewLogger("svc-chatter")
	stop := make(chan struct{})
	done := kit.StartOperationalChatter(kit.ChatterConfig{
		Service:  "svc-chatter",
		Logger:   logger,
		Interval: 5 * time.Millisecond,
		Stop:     stop,
		Seed:     42,
	})
	time.Sleep(30 * time.Millisecond)
	close(stop)
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("chatter did not stop")
	}
	mu.Lock()
	text := out.String()
	mu.Unlock()
	if !strings.Contains(text, "chatter_") {
		t.Fatalf("chatter emitted nothing: %q", text)
	}
}

func TestOperationalChatterDisabledAtZero(t *testing.T) {
	t.Setenv("LOG_NOISE_INTERVAL_MS", "0")
	done := kit.StartOperationalChatter(kit.ChatterConfig{Service: "svc-chatter"})
	select {
	case <-done:
	case <-time.After(200 * time.Millisecond):
		t.Fatal("chatter with interval 0 should return immediately")
	}
}

func TestConfigHelpers(t *testing.T) {
	t.Setenv("KIT_INT", "7")
	t.Setenv("KIT_BOOL", "yes")
	t.Setenv("KIT_DUR", "250ms")
	t.Setenv("KIT_BAD", "nope")
	if kit.EnvInt("KIT_INT", 1) != 7 || kit.EnvInt("KIT_BAD", 1) != 1 {
		t.Fatal("EnvInt mismatch")
	}
	if !kit.EnvBool("KIT_BOOL", false) || kit.EnvBool("KIT_BAD", false) {
		t.Fatal("EnvBool mismatch")
	}
	if kit.EnvDuration("KIT_DUR", 0) != 250*time.Millisecond {
		t.Fatal("EnvDuration mismatch")
	}
	if kit.NormalizeLogLevel(" warning ") != "WARN" || kit.NormalizeLogLevel("verbose") != "INFO" {
		t.Fatal("NormalizeLogLevel mismatch")
	}
	if _, err := kit.RequirePort(); !errors.Is(err, kit.ErrMissingPort) {
		t.Fatalf("RequirePort err = %v", err)
	}
}

func TestTimeoutMiddlewareCancelsContext(t *testing.T) {
	handler := kit.TimeoutMiddleware(10 * time.Millisecond)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
			kit.WriteJSON(w, http.StatusGatewayTimeout, map[string]any{"ok": false})
		case <-time.After(time.Second):
			kit.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
		}
	}))
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusGatewayTimeout {
		t.Fatalf("status = %d", rec.Code)
	}
}

type lockedWriter struct {
	mu *sync.Mutex
	w  *bytes.Buffer
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}
