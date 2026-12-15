package httpapi

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"meridian/services/go-shared/kit"
	"meridian/services/svc-shipping/internal/carriers"
	"meridian/services/svc-shipping/internal/events"
	"meridian/services/svc-shipping/internal/repository"
)

const ServiceName = "svc-shipping"

// Config holds the shipping service dependencies.
type Config struct {
	Repository   repository.Repository
	Publisher    events.Publisher
	PostgresOK   func(ctx context.Context) bool
	NATSOK       func(ctx context.Context) bool
	Selector     carriers.CarrierSelector
	Logger       *kit.Logger
	Idempotency  *repository.IdempotencyCache
	Clock        func() time.Time
}

// App implements the shipping HTTP surface.
type App struct {
	cfg      Config
	logger   *kit.Logger
	requests kit.RequestCounter
	latency  *kit.LatencyHistogram
	started  time.Time
}

// NewApp fills defaults for optional config fields.
func NewApp(cfg Config) (*App, error) {
	if cfg.Repository == nil {
		return nil, errors.New("repository is required")
	}
	if cfg.Logger == nil {
		cfg.Logger = kit.NewLogger(ServiceName)
	}
	if cfg.PostgresOK == nil {
		cfg.PostgresOK = func(context.Context) bool { return true }
	}
	if cfg.NATSOK == nil {
		cfg.NATSOK = func(context.Context) bool { return true }
	}
	if cfg.Clock == nil {
		cfg.Clock = time.Now
	}
	if cfg.Idempotency == nil {
		cfg.Idempotency = repository.NewIdempotencyCache(10 * time.Minute)
	}
	selector := cfg.Selector
	if len(selector.Options) == 0 {
		selector = carriers.DefaultCarrierSelector()
	}
	cfg.Selector = selector
	return &App{
		cfg: cfg, logger: cfg.Logger, latency: kit.NewLatencyHistogram(), started: time.Now(),
	}, nil
}

// Handler builds the routed handler with observability middleware.
func (a *App) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/health", a.handleHealth)
	mux.HandleFunc("/dispatch", a.handleDispatch)
	mux.HandleFunc("/shipments", a.handleShipments)
	mux.HandleFunc("/shipments/", a.handleShipmentByID)
	mux.HandleFunc("/rates/estimate", a.handleRateEstimate)
	mux.HandleFunc("/metrics", a.handleMetrics)
	wrapped := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		a.requests.Inc()
		cap := &statusCapture{ResponseWriter: w, status: 200}
		mux.ServeHTTP(cap, r)
		a.latency.Observe(float64(time.Since(start).Microseconds()) / 1000.0)
		a.requests.Done(cap.status >= 500)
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

func mapBool(ok bool) string {
	if ok {
		return "ok"
	}
	return "unavailable"
}

func (a *App) handleHealth(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		kit.WriteJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	pgOK := a.cfg.PostgresOK(ctx)
	natsOK := a.cfg.NATSOK(ctx)
	ok := pgOK && natsOK
	status := http.StatusOK
	if !ok {
		status = http.StatusServiceUnavailable
	}
	kit.WriteJSON(w, status, map[string]any{
		"ok": ok, "service": ServiceName,
		"deps": map[string]string{
			"postgres": mapBool(pgOK),
			"nats":     mapBool(natsOK),
		},
	})
}

type dispatchBody struct {
	OrderID  string `json:"order_id"`
	Priority string `json:"priority"`
}

func (a *App) handleDispatch(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		kit.WriteJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false})
		return
	}
	var body dispatchBody
	if err := kit.DecodeJSON(r, &body, 1<<20); err != nil {
		kit.WriteJSON(w, http.StatusBadRequest, map[string]any{"ok": false})
		return
	}
	orderID := strings.TrimSpace(body.OrderID)
	priority := strings.TrimSpace(body.Priority)
	if priority == "" {
		priority = "standard"
	}
	if orderID == "" {
		kit.WriteJSON(w, http.StatusBadRequest, map[string]any{"ok": false})
		return
	}
	shipmentID := "shp-" + orderID
	carrier, fee := carriers.ResolveFee(priority)
	shipment := repository.Shipment{
		ID: shipmentID, OrderID: orderID, Carrier: carrier,
		TrackingCode: "TRK-" + carriers.LegacyRandomAlpha(8),
		FeeCents: fee, Status: repository.StatusDispatched,
		CreatedAt: a.cfg.Clock().UTC().Format(time.RFC3339),
	}
	if cached, ok := a.cfg.Idempotency.Get(orderID); ok {
		shipment = cached
	} else {
		stored, created, err := a.cfg.Repository.CreateIfAbsent(r.Context(), shipment)
		if err != nil {
			a.logger.Error("E_SHIPMENT_PERSIST", "could not persist shipment", map[string]any{
				"order_id": orderID, "error": err.Error(),
			})
			kit.WriteJSON(w, http.StatusServiceUnavailable, map[string]any{"ok": false})
			return
		}
		shipment = stored
		if created {
			a.cfg.Idempotency.Put(orderID, shipment)
		}
	}
	if a.cfg.Publisher != nil {
		event := events.DispatchedEvent{
			ShipmentID: shipment.ID, OrderID: shipment.OrderID,
			Carrier: shipment.Carrier, TrackingCode: shipment.TrackingCode,
		}
		if err := a.cfg.Publisher.PublishDispatched(r.Context(), event); err != nil {
			a.logger.Warn("W_NATS_PUBLISH", "shipment event publish failed", map[string]any{
				"order_id": orderID, "error": err.Error(),
			})
		}
	}
	kit.WriteJSON(w, http.StatusCreated, map[string]any{
		"ok": true, "shipment_id": shipment.ID, "order_id": shipment.OrderID,
		"carrier": shipment.Carrier, "tracking_code": shipment.TrackingCode,
		"fee_cents": shipment.FeeCents, "status": shipment.Status,
	})
}

// RowLister lets the Postgres repository return its legacy raw string rows.
type RowLister interface {
	ListRows(ctx context.Context, limit int) ([]map[string]any, error)
}

func (a *App) handleShipments(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		kit.WriteJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false})
		return
	}
	if lister, ok := a.cfg.Repository.(RowLister); ok {
		rows, err := lister.ListRows(r.Context(), 50)
		if err != nil {
			kit.WriteJSON(w, http.StatusServiceUnavailable, map[string]any{"ok": false})
			return
		}
		kit.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "shipments": rows})
		return
	}
	shipments, err := a.cfg.Repository.List(r.Context(), 50)
	if err != nil {
		kit.WriteJSON(w, http.StatusServiceUnavailable, map[string]any{"ok": false})
		return
	}
	out := make([]map[string]any, 0, len(shipments))
	for _, shipment := range shipments {
		out = append(out, map[string]any{
			"id": shipment.ID, "order_id": shipment.OrderID, "carrier": shipment.Carrier,
			"tracking_code": shipment.TrackingCode, "fee_cents": shipment.FeeCents,
			"status": shipment.Status, "created_at": shipment.CreatedAt,
		})
	}
	kit.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "shipments": out})
}

func (a *App) handleShipmentByID(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		kit.WriteJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false})
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, "/shipments/")
	if rest == "" {
		kit.WriteJSON(w, http.StatusNotFound, map[string]any{"ok": false})
		return
	}
	if strings.HasSuffix(rest, "/label") {
		id := strings.TrimSuffix(rest, "/label")
		shipment, err := a.cfg.Repository.GetByID(r.Context(), id)
		if err != nil {
			a.writeRepoError(w, err)
			return
		}
		label := repository.NewLabel(shipment, r.URL.Query().Get("destination"), 0)
		if err := label.Validate(); err != nil {
			kit.WriteJSON(w, http.StatusUnprocessableEntity, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		kit.WriteJSON(w, http.StatusOK, map[string]any{
			"ok": true, "label": label, "barcode": label.Barcode(),
		})
		return
	}
	shipment, err := a.cfg.Repository.GetByID(r.Context(), rest)
	if err != nil {
		a.writeRepoError(w, err)
		return
	}
	kit.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "shipment": shipment})
}

func (a *App) writeRepoError(w http.ResponseWriter, err error) {
	if errors.Is(err, repository.ErrNotFound) {
		kit.WriteJSON(w, http.StatusNotFound, map[string]any{"ok": false})
		return
	}
	kit.WriteJSON(w, http.StatusServiceUnavailable, map[string]any{"ok": false})
}

type estimateRequest struct {
	Region        string `json:"region"`
	Priority      string `json:"priority"`
	WeightGrams   int    `json:"weight_grams"`
	LengthCM      int    `json:"length_cm"`
	WidthCM       int    `json:"width_cm"`
	HeightCM      int    `json:"height_cm"`
	DeclaredCents int    `json:"declared_cents"`
}

func (a *App) handleRateEstimate(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		kit.WriteJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false})
		return
	}
	var body estimateRequest
	if err := kit.DecodeJSON(r, &body, 1<<20); err != nil {
		kit.WriteJSON(w, http.StatusBadRequest, map[string]any{"ok": false})
		return
	}
	pkg := carriers.PackageSpec{
		LengthCM: body.LengthCM, WidthCM: body.WidthCM, HeightCM: body.HeightCM,
		ActualGrams: body.WeightGrams,
	}
	request := carriers.SelectionRequest{
		Priority: body.Priority, Region: body.Region, Package: pkg, DeclaredCents: body.DeclaredCents,
	}
	selected, err := a.cfg.Selector.Select(request)
	if err != nil {
		kit.WriteJSON(w, http.StatusUnprocessableEntity, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	kit.WriteJSON(w, http.StatusOK, map[string]any{
		"ok": true, "selected": selected, "quotes": a.cfg.Selector.RateTable(request),
		"weight": a.cfg.Selector.DimWeight.Explain(pkg),
	})
}

func (a *App) handleMetrics(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		kit.WriteJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false})
		return
	}
	kit.WriteJSON(w, http.StatusOK, map[string]any{
		"ok": true,
		"metrics": map[string]any{
			"service":       ServiceName,
			"uptime_s":      time.Since(a.started).Seconds(),
			"requests":      a.requests.Snapshot(),
			"latency":       a.latency.Snapshot(),
			"idempotency":   a.cfg.Idempotency.Stats(),
			"zone_matrix":   a.cfg.Selector.Zones.RegionCodes(),
			"carrier_count": len(a.cfg.Selector.Options),
		},
	})
}
