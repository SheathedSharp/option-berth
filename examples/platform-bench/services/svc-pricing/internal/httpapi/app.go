package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"meridian/services/go-shared/contracts"
	"meridian/services/go-shared/kit"
	"meridian/services/svc-pricing/internal/domain"
	"meridian/services/svc-pricing/internal/policy"
	"meridian/services/svc-pricing/internal/store"
)

const ServiceName = "svc-pricing"

// Config holds runtime dependencies for the pricing HTTP surface.
type Config struct {
	CatalogURL  string
	IdentityURL string
	TaxStore    *store.TaxStore
	Catalog     CatalogClient
	Engine      *policy.Engine
	Logger      *kit.Logger
	HTTPClient  *http.Client
}

// App wires handlers around a validated tax store and policy engine.
type App struct {
	cfg       Config
	logger    *kit.Logger
	client    *http.Client
	requests  kit.RequestCounter
	latency   *kit.LatencyHistogram
	mu        sync.RWMutex
	startedAt time.Time
}

// NewApp validates dependencies and builds an App. When Catalog is nil an
// HTTP client is constructed from cfg.CatalogURL.
func NewApp(cfg Config) (*App, error) {
	if cfg.Logger == nil {
		cfg.Logger = kit.NewLogger(ServiceName)
	}
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = &http.Client{Timeout: 2500 * time.Millisecond, Transport: &http.Transport{Proxy: nil}}
	}
	if cfg.TaxStore == nil {
		return nil, store.ErrNoTaxTable
	}
	table, err := cfg.TaxStore.MustTable()
	if err != nil {
		return nil, err
	}
	if cfg.Engine == nil {
		engine, err := policy.NewEngine(table)
		if err != nil {
			return nil, err
		}
		cfg.Engine = engine
	}
	if cfg.Catalog == nil {
		cfg.Catalog = NewHTTPCatalogClient(cfg.CatalogURL, 2500*time.Millisecond)
	}
	return &App{
		cfg:       cfg,
		logger:    cfg.Logger,
		client:    cfg.HTTPClient,
		latency:   kit.NewLatencyHistogram(),
		startedAt: time.Now(),
	}, nil
}

// Engine returns the active pricing engine under a read lock.
func (a *App) Engine() *policy.Engine {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.cfg.Engine
}

// SetEngine swaps the active pricing engine after a validated tax table
// reload. In-flight requests keep the engine pointer they already resolved.
func (a *App) SetEngine(engine *policy.Engine) {
	a.mu.Lock()
	a.cfg.Engine = engine
	a.mu.Unlock()
}

// Handler returns the routed HTTP handler with observability middleware.
func (a *App) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/health", a.handleHealth)
	mux.HandleFunc("/quote", a.handleQuote)
	mux.HandleFunc("/quote/breakdown", a.handleBreakdown)
	mux.HandleFunc("/promos", a.handlePromos)
	mux.HandleFunc("/promos/validate", a.handlePromoValidate)
	mux.HandleFunc("/tax-tables", a.handleTaxTables)
	mux.HandleFunc("/metrics", a.handleMetrics)
	wrapped := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		a.requests.Inc()
		rec := &statusCapture{ResponseWriter: w, status: 200}
		mux.ServeHTTP(rec, r)
		ms := float64(time.Since(start).Microseconds()) / 1000.0
		a.latency.Observe(ms)
		a.requests.Done(rec.status >= 500)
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

// quoteRequest mirrors the POST /quote wire contract.
type quoteRequest struct {
	SKU            string `json:"sku"`
	Qty            int    `json:"qty"`
	PromoCode      string `json:"promo_code"`
	Region         string `json:"region"`
	UnitPriceCents int    `json:"unit_price_cents"`
	Currency       string `json:"currency"`
	Priority       string `json:"priority"`
}

func (a *App) handleHealth(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		kit.WriteJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	deps := map[string]string{}
	ok := true
	for _, dep := range []struct {
		name string
		base string
	}{{"catalog", a.cfg.CatalogURL}, {"identity", a.cfg.IdentityURL}} {
		if err := ProbeHealth(ctx, a.client, dep.base); err != nil {
			deps[dep.name] = err.Error()
			ok = false
		} else {
			deps[dep.name] = "ok"
		}
	}
	payload := map[string]any{
		"ok":               ok,
		"service":          ServiceName,
		"contract_version": contracts.ContractVersion,
		"tax_rate_bps":     contracts.TaxRateBps,
		"deps":             deps,
		"tax_table_digest": a.cfg.TaxStore.Digest(),
	}
	status := http.StatusOK
	if !ok {
		status = http.StatusServiceUnavailable
	}
	kit.WriteJSON(w, status, payload)
}

func (a *App) regionRate(region string) int {
	rate := contracts.TaxRateBps
	if strings.TrimSpace(region) == "" {
		return rate
	}
	table, ok := a.cfg.TaxStore.Table()
	if !ok {
		return rate
	}
	if regionRate, found := table.Regions[region]; found {
		return regionRate
	}
	return rate
}

func (a *App) resolveUnit(ctx context.Context, body quoteRequest) (int, CatalogItem, error) {
	unit := body.UnitPriceCents
	if unit > 0 {
		return unit, CatalogItem{SKU: body.SKU, PriceCents: unit}, nil
	}
	if strings.TrimSpace(body.SKU) == "" {
		return 0, CatalogItem{}, errSKURequired
	}
	item, err := a.cfg.Catalog.Item(ctx, body.SKU)
	if err != nil {
		return 0, CatalogItem{}, errCatalogUnavailable
	}
	if item.PriceCents <= 0 {
		return 0, CatalogItem{}, errCatalogUnavailable
	}
	return item.PriceCents, item, nil
}

var (
	errSKURequired        = &quoteError{msg: "sku required"}
	errCatalogUnavailable = &quoteError{msg: "catalog unavailable"}
)

type quoteError struct{ msg string }

func (e *quoteError) Error() string { return e.msg }

func (a *App) handleQuote(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		kit.WriteJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false})
		return
	}
	var body quoteRequest
	if err := kit.DecodeJSON(r, &body, 1<<20); err != nil {
		kit.WriteJSON(w, http.StatusBadRequest, map[string]any{"ok": false})
		return
	}
	if body.Qty <= 0 {
		body.Qty = 1
	}
	unit, _, err := a.resolveUnit(r.Context(), body)
	if err != nil {
		if err == errSKURequired {
			kit.WriteJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		kit.WriteJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": "catalog unavailable"})
		return
	}
	rate := a.regionRate(body.Region)
	quote := policy.CalculateQuote(unit, body.Qty, body.PromoCode, rate)
	writeQuoteJSON(w, http.StatusOK, quote)
}

func writeQuoteJSON(w http.ResponseWriter, status int, quote policy.QuoteResult) {
	out := map[string]any{"ok": true}
	raw, err := json.Marshal(quote)
	if err == nil {
		_ = json.Unmarshal(raw, &out)
	}
	kit.WriteJSON(w, status, out)
}

func (a *App) handleBreakdown(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		kit.WriteJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false})
		return
	}
	var body quoteRequest
	if err := kit.DecodeJSON(r, &body, 1<<20); err != nil {
		kit.WriteJSON(w, http.StatusBadRequest, map[string]any{"ok": false})
		return
	}
	if body.Qty <= 0 {
		body.Qty = 1
	}
	unit, item, err := a.resolveUnit(r.Context(), body)
	if err != nil {
		if err == errSKURequired {
			kit.WriteJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		kit.WriteJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": "catalog unavailable"})
		return
	}
	currency := body.Currency
	if currency == "" {
		currency = contracts.DefaultCurrency
	}
	cart := domain.NewCart(currency, domain.LineItem{
		SKU: body.SKU, Name: item.Name, Qty: body.Qty, UnitPriceCents: unit,
		Category: item.Category, WeightGrams: defaultWeight(item),
	})
	cart.Region = body.Region
	quote, err := a.Engine().QuoteCart(cart, body.PromoCode, body.Region, body.Priority)
	if err != nil {
		kit.WriteJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	// The detailed breakdown reports the zone-resolved rate used for tax.
	out := map[string]any{"ok": true}
	raw, err := json.Marshal(quote)
	if err == nil {
		_ = json.Unmarshal(raw, &out)
	}
	kit.WriteJSON(w, http.StatusOK, out)
}

func defaultWeight(item CatalogItem) int {
	if item.WeightGrams > 0 {
		return item.WeightGrams
	}
	return 850
}

type promoValidateRequest struct {
	Code          string `json:"code"`
	SubtotalCents int    `json:"subtotal_cents"`
}

func (a *App) handlePromoValidate(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		kit.WriteJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false})
		return
	}
	var body promoValidateRequest
	if err := kit.DecodeJSON(r, &body, 1<<20); err != nil {
		kit.WriteJSON(w, http.StatusBadRequest, map[string]any{"ok": false})
		return
	}
	eligibility := a.Engine().ValidatePromoCode(body.Code, body.SubtotalCents)
	kit.WriteJSON(w, http.StatusOK, map[string]any{
		"ok":           true,
		"valid":        eligibility.Valid,
		"code":         eligibility.Code,
		"reason":       eligibility.Reason,
		"discount_cents": eligibility.DiscountCents,
	})
}

func (a *App) handlePromos(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		kit.WriteJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false})
		return
	}
	definitions := make([]domain.PromoDefinition, 0)
	for _, code := range a.Engine().Catalog.Codes() {
		if definition, ok := a.Engine().Catalog.Lookup(code); ok {
			definitions = append(definitions, definition)
		}
	}
	kit.WriteJSON(w, http.StatusOK, map[string]any{
		"ok": true, "supported": policy.SupportedCodes(), "promos": definitions,
	})
}

func (a *App) handleTaxTables(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		kit.WriteJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false})
		return
	}
	table, ok := a.cfg.TaxStore.Table()
	if !ok {
		kit.WriteJSON(w, http.StatusServiceUnavailable, map[string]any{"ok": false})
		return
	}
	kit.WriteJSON(w, http.StatusOK, map[string]any{
		"ok": true, "digest": a.cfg.TaxStore.Digest(),
		"default_region": table.DefaultRegion, "regions": table.Regions,
		"reloads": a.cfg.TaxStore.ReloadCount(),
	})
}

func (a *App) handleMetrics(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		kit.WriteJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false})
		return
	}
	metrics := map[string]any{
		"service": ServiceName,
		"uptime_s": time.Since(a.startedAt).Seconds(),
		"requests": a.requests.Snapshot(),
		"latency":  a.latency.Snapshot(),
		"tax_table_reloads": a.cfg.TaxStore.ReloadCount(),
		"tax_table_digest":  a.cfg.TaxStore.Digest(),
	}
	if cache := a.catalogCacheStats(); cache != nil {
		metrics["price_cache"] = cache
	}
	kit.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "metrics": metrics})
}

func (a *App) catalogCacheStats() map[string]any {
	client, ok := a.cfg.Catalog.(*HTTPCatalogClient)
	if !ok || client.Cache == nil {
		return nil
	}
	return client.Cache.Stats()
}

// SubmitQuote is a helper used by tests to exercise the legacy quote path
// without an HTTP round trip.
func (a *App) SubmitQuote(unitPriceCents, qty int, promoCode, region string) policy.QuoteResult {
	if qty <= 0 {
		qty = 1
	}
	return policy.CalculateQuote(unitPriceCents, qty, promoCode, a.regionRate(region))
}

// FormatRate returns a basis-point rate as a decimal string with two places.
func FormatRate(bps int) string {
	whole := bps / 100
	frac := bps % 100
	if frac < 0 {
		frac = -frac
	}
	return strconv.Itoa(whole) + "." + strconv.Itoa(frac/10) + strconv.Itoa(frac%10) + "%"
}
