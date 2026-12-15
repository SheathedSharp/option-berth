package httpapi

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"meridian/services/edge-proxy/internal/router"
	"meridian/services/go-shared/kit"
)

const ServiceName = "edge-proxy"

// Config holds edge proxy dependencies.
type Config struct {
	Table        *router.Table
	Health       *router.HealthTracker
	Breakers     *router.BreakerBank
	Metrics      *router.ProxyMetrics
	Retry        router.RetryPolicy
	Transport    http.RoundTripper
	Logger       *kit.Logger
	Clock        func() time.Time
}

// App implements the edge proxy HTTP surface.
type App struct {
	cfg      Config
	logger   *kit.Logger
	client   *http.Client
	requests kit.RequestCounter
}

// NewApp validates and fills defaults.
func NewApp(cfg Config) (*App, error) {
	if cfg.Table == nil {
		return nil, errors.New("route table is required")
	}
	if cfg.Logger == nil {
		cfg.Logger = kit.NewLogger(ServiceName)
	}
	if cfg.Health == nil {
		cfg.Health = router.NewHealthTracker(cfg.Table.Targets, 250*time.Millisecond, nil)
	}
	if cfg.Breakers == nil {
		cfg.Breakers = router.NewBreakerBank(5, 5*time.Second)
	}
	if cfg.Metrics == nil {
		cfg.Metrics = router.NewProxyMetrics()
	}
	if cfg.Retry.MaxAttempts == 0 {
		cfg.Retry = router.DefaultRetryPolicy()
	}
	if cfg.Clock == nil {
		cfg.Clock = time.Now
	}
	transport := cfg.Transport
	if transport == nil {
		transport = &http.Transport{Proxy: nil, MaxIdleConnsPerHost: 8, IdleConnTimeout: 30 * time.Second}
	}
	return &App{
		cfg:    cfg,
		logger: cfg.Logger,
		client: &http.Client{Transport: transport, Timeout: 5 * time.Second},
	}, nil
}

// Handler returns the routed edge handler.
func (a *App) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/health", a.handleHealth)
	mux.HandleFunc("/routes", a.handleRoutes)
	mux.HandleFunc("/metrics", a.handleMetrics)
	mux.Handle("/", http.HandlerFunc(a.forward))
	wrapped := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		a.requests.Inc()
		cap := &statusCapture{ResponseWriter: w, status: 200}
		mux.ServeHTTP(cap, r)
		a.requests.Done(cap.status >= 500)
	})
	return kit.Chain(wrapped,
		kit.RequestIDMiddleware(),
		kit.RecoveryMiddleware(a.logger),
		kit.AccessLogMiddleware(a.logger),
		kit.TimeoutMiddleware(15*time.Second),
	)
}

type statusCapture struct {
	http.ResponseWriter
	status int
}

func (s *statusCapture) WriteHeader(code int) {
	s.status = code
	s.ResponseWriter.WriteHeader(code)
}

func (a *App) handleHealth(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		kit.WriteJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false})
		return
	}
	deps := a.cfg.Health.Deps(r.Context())
	allOK := true
	for _, ok := range deps {
		allOK = allOK && ok
	}
	status := http.StatusOK
	if !allOK {
		status = http.StatusServiceUnavailable
	}
	kit.WriteJSON(w, status, map[string]any{
		"ok": allOK, "service": ServiceName, "deps": deps,
		"circuits": a.cfg.Breakers.Snapshot(),
	})
}

func (a *App) handleRoutes(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		kit.WriteJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false})
		return
	}
	kit.WriteJSON(w, http.StatusOK, map[string]any{
		"ok": true, "routes": a.cfg.Table.Descriptions(),
	})
}

func (a *App) handleMetrics(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		kit.WriteJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false})
		return
	}
	kit.WriteJSON(w, http.StatusOK, map[string]any{
		"ok": true, "proxy": a.cfg.Metrics.Snapshot(),
		"requests": a.requests.Snapshot(),
		"circuits": a.cfg.Breakers.Snapshot(),
		"cached_health": a.cfg.Health.Snapshot(),
	})
}

func (a *App) forward(w http.ResponseWriter, r *http.Request) {
	resolution := a.cfg.Table.Match(r.URL.Path)
	if resolution.TargetURL == "" {
		kit.WriteJSON(w, http.StatusBadGateway, map[string]any{
			"ok": false, "error": "no upstream configured for route",
		})
		return
	}
	requestID := router.CorrelationID(r)
	w.Header().Set("X-Request-Id", requestID)
	if !a.cfg.Breakers.Allow(resolution.Upstream) {
		a.cfg.Metrics.ObserveBreakerReject(resolution.Upstream)
		kit.WriteJSON(w, http.StatusServiceUnavailable, map[string]any{
			"ok": false, "error": "upstream circuit open", "upstream": string(resolution.Upstream),
		})
		return
	}
	targetURL, err := url.Parse(resolution.TargetURL)
	if err != nil || targetURL.Host == "" {
		kit.WriteJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": "invalid upstream url"})
		return
	}
	var bodyBytes []byte
	if r.Body != nil && r.Method != http.MethodGet && r.Method != http.MethodHead {
		bodyBytes, err = io.ReadAll(io.LimitReader(r.Body, 4<<20))
		if err != nil {
			kit.WriteJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "request body unreadable"})
			return
		}
	}
	headers := router.SanitizeRequestHeaders(r.Header, requestID, r.RemoteAddr, r.Host)
	headers.Del("Host")
	attempts := a.cfg.Retry.Attempts(r.Method)
	var (
		response *http.Response
		lastErr  error
		status   int
	)
	for attempt := 1; attempt <= attempts; attempt++ {
		reqURL := *targetURL
		reqURL.Path = resolution.Path
		reqURL.RawQuery = r.URL.RawQuery
		outReq, reqErr := http.NewRequestWithContext(r.Context(), r.Method, reqURL.String(), bytes.NewReader(bodyBytes))
		if reqErr != nil {
			lastErr = reqErr
			break
		}
		outReq.Header = headers.Clone()
		outReq.Host = targetURL.Host
		start := a.cfg.Clock()
		resp, doErr := a.client.Do(outReq)
		elapsed := a.cfg.Clock().Sub(start)
		if doErr != nil {
			lastErr = doErr
			a.cfg.Metrics.ObserveRequest(resolution.Upstream, 0, elapsed)
			a.cfg.Breakers.Record(resolution.Upstream, false)
			if attempt < attempts && a.cfg.Retry.ShouldRetry(r.Method, 0, doErr, attempt) {
				a.cfg.Metrics.ObserveRetry(resolution.Upstream)
				time.Sleep(a.cfg.Retry.Delay(attempt - 1))
				continue
			}
			break
		}
		status = resp.StatusCode
		a.cfg.Metrics.ObserveRequest(resolution.Upstream, status, elapsed)
		a.cfg.Breakers.Record(resolution.Upstream, status < 500)
		if attempt < attempts && a.cfg.Retry.ShouldRetry(r.Method, status, nil, attempt) {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
			_ = resp.Body.Close()
			a.cfg.Metrics.ObserveRetry(resolution.Upstream)
			time.Sleep(a.cfg.Retry.Delay(attempt - 1))
			continue
		}
		response = resp
		lastErr = nil
		break
	}
	if response == nil {
		message := "upstream unavailable"
		if lastErr != nil {
			message = lastErr.Error()
		}
		kit.WriteJSON(w, http.StatusBadGateway, map[string]any{
			"ok": false, "error": message, "upstream": string(resolution.Upstream),
		})
		return
	}
	defer response.Body.Close()
	responseHeaders := router.SanitizeResponseHeaders(response.Header)
	router.StripInternalResponseHeaders(responseHeaders)
	responseHeaders.Set("X-Request-Id", requestID)
	for key, values := range responseHeaders {
		for _, value := range values {
			w.Header().Add(key, value)
		}
	}
	w.WriteHeader(response.StatusCode)
	_, _ = io.Copy(w, io.LimitReader(response.Body, 8<<20))
}

// BuildEndpoints is a helper mapping environment-style URL strings to the
// router Targets map used by main and tests.
func BuildEndpoints(bffStore, bffAdmin, webStore, webAdmin string) router.Targets {
	return router.Targets{
		router.TargetBFFStore: strings.TrimRight(bffStore, "/"),
		router.TargetBFFAdmin: strings.TrimRight(bffAdmin, "/"),
		router.TargetWebStore: strings.TrimRight(webStore, "/"),
		router.TargetWebAdmin: strings.TrimRight(webAdmin, "/"),
	}
}
