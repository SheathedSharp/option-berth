package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"meridian/services/bff-admin/internal/aggregator"
	"meridian/services/go-shared/kit"
)

const ServiceName = "bff-admin"

// Config contains the admin BFF's dependencies.
type Config struct {
	Version      string
	Aggregator   *aggregator.Aggregator
	Downstream   aggregator.Downstream
	Endpoints    aggregator.Endpoints
	CheckPostgres func(ctx context.Context) error
	HTTPClient   *http.Client
	Logger       *kit.Logger
	Clock        func() time.Time
}

// App serves the admin BFF routes.
type App struct {
	cfg      Config
	logger   *kit.Logger
	client   *http.Client
	requests kit.RequestCounter
	latency  *kit.LatencyHistogram
	started  time.Time
}

// NewApp validates required configuration.
func NewApp(cfg Config) (*App, error) {
	if cfg.Aggregator == nil {
		return nil, errors.New("aggregator is required")
	}
	if cfg.Logger == nil {
		cfg.Logger = kit.NewLogger(ServiceName)
	}
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = &http.Client{Timeout: 2500 * time.Millisecond, Transport: &http.Transport{Proxy: nil}}
	}
	if cfg.Clock == nil {
		cfg.Clock = time.Now
	}
	if cfg.Version == "" {
		cfg.Version = "meridian-admin-v5.0"
	}
	if cfg.Downstream == nil {
		cfg.Downstream = aggregator.NewHTTPClient(cfg.Endpoints, 2500*time.Millisecond)
	}
	if cfg.CheckPostgres == nil {
		cfg.CheckPostgres = func(context.Context) error { return nil }
	}
	return &App{
		cfg: cfg, logger: cfg.Logger, client: cfg.HTTPClient,
		latency: kit.NewLatencyHistogram(), started: time.Now(),
	}, nil
}

// Handler returns the routed HTTP handler.
func (a *App) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/health", a.handleHealth)
	mux.HandleFunc("/version", a.handleVersion)
	mux.HandleFunc("/api/dashboard", a.handleDashboard)
	mux.HandleFunc("/api/ledger", a.proxyInventory)
	mux.HandleFunc("/api/webhooks", a.proxyWebhooks)
	mux.HandleFunc("/api/inventory", a.handleInventory)
	mux.HandleFunc("/api/orders/", a.handleOrderDetail)
	mux.HandleFunc("/api/overview", a.handleOverview)
	mux.HandleFunc("/api/sla", a.handleSLA)
	mux.HandleFunc("/api/reconciliation", a.handleReconciliation)
	mux.HandleFunc("/api/settlement", a.handleSettlement)
	mux.HandleFunc("/api/export", a.handleExport)
	mux.HandleFunc("/metrics", a.handleMetrics)
	wrapped := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		a.requests.Inc()
		capture := &statusCapture{ResponseWriter: w, status: 200}
		mux.ServeHTTP(capture, r)
		a.latency.Observe(float64(time.Since(start).Microseconds()) / 1000.0)
		a.requests.Done(capture.status >= 500)
	})
	return kit.Chain(wrapped,
		kit.RequestIDMiddleware(),
		kit.RecoveryMiddleware(a.logger),
		kit.AccessLogMiddleware(a.logger),
		kit.TimeoutMiddleware(10*time.Second),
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
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	deps := map[string]string{}
	failing := []string{}
	if err := a.cfg.CheckPostgres(ctx); err != nil {
		deps["postgres"] = err.Error()
		failing = append(failing, "postgres")
	} else {
		deps["postgres"] = "ok"
	}
	probes := aggregator.ProbeAll(ctx, a.cfg.Downstream, "inventory", "payments", "shipping", "webhooks")
	for _, probe := range probes {
		if probe.OK {
			deps[probe.Name] = "ok"
			continue
		}
		deps[probe.Name] = probe.Error
		failing = append(failing, probe.Name)
	}
	ok := len(failing) == 0
	status := http.StatusOK
	if !ok {
		status = http.StatusServiceUnavailable
	}
	payload := map[string]any{
		"ok": ok, "service": ServiceName, "version": a.cfg.Version, "deps": deps,
	}
	if len(failing) > 0 {
		payload["failing"] = failing
	}
	kit.WriteJSON(w, status, payload)
}

func (a *App) handleVersion(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		kit.WriteJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false})
		return
	}
	kit.WriteJSON(w, http.StatusOK, map[string]any{
		"ok": true, "service": ServiceName, "version": a.cfg.Version,
	})
}

func (a *App) handleDashboard(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		kit.WriteJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false})
		return
	}
	dashboard, err := a.cfg.Aggregator.BuildDashboard(r.Context())
	if err != nil {
		kit.WriteJSON(w, http.StatusServiceUnavailable, map[string]any{"ok": false})
		return
	}
	kit.WriteJSON(w, http.StatusOK, dashboard)
}

func (a *App) proxyInventory(w http.ResponseWriter, r *http.Request) {
	a.proxyGET(w, r, strings.TrimRight(a.cfg.Endpoints.Inventory, "/")+"/stock")
}

func (a *App) proxyWebhooks(w http.ResponseWriter, r *http.Request) {
	a.proxyGET(w, r, strings.TrimRight(a.cfg.Endpoints.Webhooks, "/")+"/deliveries")
}

func (a *App) proxyGET(w http.ResponseWriter, r *http.Request, url string) {
	if r.Method != http.MethodGet {
		kit.WriteJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false})
		return
	}
	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, url, nil)
	if err != nil {
		kit.WriteJSON(w, http.StatusBadGateway, map[string]any{"ok": false})
		return
	}
	resp, err := a.client.Do(req)
	if err != nil {
		kit.WriteJSON(w, http.StatusBadGateway, map[string]any{"ok": false})
		return
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		kit.WriteJSON(w, http.StatusBadGateway, map[string]any{"ok": false})
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(body)
}

func (a *App) handleInventory(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		kit.WriteJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false})
		return
	}
	stock, err := a.cfg.Downstream.Stock(r.Context())
	if err != nil {
		kit.WriteJSON(w, http.StatusBadGateway, map[string]any{"ok": false})
		return
	}
	kit.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "stock": stock})
}

func (a *App) handleOrderDetail(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		kit.WriteJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false})
		return
	}
	orderID := strings.TrimPrefix(r.URL.Path, "/api/orders/")
	if orderID == "" || strings.Contains(orderID, "/") {
		kit.WriteJSON(w, http.StatusNotFound, map[string]any{"ok": false})
		return
	}
	detail, err := a.cfg.Aggregator.OrderDetail(r.Context(), orderID)
	if errors.Is(err, aggregator.ErrNotFound) {
		kit.WriteJSON(w, http.StatusNotFound, map[string]any{"ok": false})
		return
	}
	if err != nil {
		kit.WriteJSON(w, http.StatusServiceUnavailable, map[string]any{"ok": false})
		return
	}
	kit.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "order": detail})
}

func (a *App) handleOverview(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		kit.WriteJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false})
		return
	}
	overview := a.cfg.Aggregator.Overview(r.Context())
	kit.WriteJSON(w, http.StatusOK, map[string]any{"ok": len(overview.Errors) == 0, "overview": overview})
}

func (a *App) handleSLA(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		kit.WriteJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false})
		return
	}
	report, err := a.cfg.Aggregator.DetectSLABreaches(r.Context())
	if err != nil {
		kit.WriteJSON(w, http.StatusServiceUnavailable, map[string]any{"ok": false})
		return
	}
	kit.WriteJSON(w, http.StatusOK, report)
}

func (a *App) handleReconciliation(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		kit.WriteJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false})
		return
	}
	report, err := a.cfg.Aggregator.Reconcile(r.Context())
	if err != nil {
		kit.WriteJSON(w, http.StatusServiceUnavailable, map[string]any{"ok": false})
		return
	}
	kit.WriteJSON(w, http.StatusOK, report)
}

func (a *App) handleSettlement(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		kit.WriteJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false})
		return
	}
	report, err := a.cfg.Aggregator.Settlement(r.Context())
	if err != nil {
		kit.WriteJSON(w, http.StatusServiceUnavailable, map[string]any{"ok": false})
		return
	}
	kit.WriteJSON(w, http.StatusOK, report)
}

func (a *App) handleExport(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		kit.WriteJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false})
		return
	}
	resource := r.URL.Query().Get("resource")
	if resource == "" {
		resource = "orders"
	}
	format := strings.ToLower(r.URL.Query().Get("format"))
	if format == "" {
		format = "json"
	}
	var (
		rows    []map[string]any
		columns []CSVColumn
		err     error
	)
	switch resource {
	case "orders":
		columns = OrderColumns()
		dashboard, dashboardErr := a.cfg.Aggregator.BuildDashboard(r.Context())
		err = dashboardErr
		rows = dashboard.Orders
	case "shipments":
		columns = ShipmentColumns()
		rows, err = a.cfg.Downstream.Shipments(r.Context())
	case "stock":
		columns = []CSVColumn{
			{Header: "sku", Value: func(row map[string]any) string { return stringField(row, "sku") }},
			{Header: "warehouse", Value: func(row map[string]any) string { return stringField(row, "warehouse") }},
			{Header: "available", Value: func(row map[string]any) string { return numberField(row, "available") }},
			{Header: "reserved", Value: func(row map[string]any) string { return numberField(row, "reserved") }},
		}
		rows, err = a.cfg.Downstream.Stock(r.Context())
	default:
		kit.WriteJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "unknown export resource"})
		return
	}
	if err != nil {
		kit.WriteJSON(w, http.StatusServiceUnavailable, map[string]any{"ok": false})
		return
	}
	switch format {
	case "json":
		document := BuildExportDocument(resource, rows, a.cfg.Clock())
		kit.WriteJSON(w, http.StatusOK, document)
	case "csv":
		var buffer bytes.Buffer
		if err := WriteCSV(&buffer, columns, rows); err != nil {
			kit.WriteJSON(w, http.StatusInternalServerError, map[string]any{"ok": false})
			return
		}
		w.Header().Set("Content-Type", "text/csv; charset=utf-8")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s.csv"`, resource))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(buffer.Bytes())
	default:
		kit.WriteJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "unsupported export format"})
	}
}

func (a *App) handleMetrics(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		kit.WriteJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false})
		return
	}
	kit.WriteJSON(w, http.StatusOK, map[string]any{
		"ok": true,
		"metrics": map[string]any{
			"service":  ServiceName,
			"version":  a.cfg.Version,
			"uptime_s": time.Since(a.started).Seconds(),
			"requests": a.requests.Snapshot(),
			"latency":  a.latency.Snapshot(),
		},
	})
}

// EncodeJSON is a small helper used by tests and export utilities.
func EncodeJSON(value any) ([]byte, error) {
	return json.Marshal(value)
}
