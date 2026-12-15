package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"meridian/services/svc-pricing/internal/store"
)

// CatalogItem is the subset of catalog data pricing needs for a quote.
type CatalogItem struct {
	SKU         string `json:"sku"`
	Name        string `json:"name"`
	Category    string `json:"category"`
	PriceCents  int    `json:"price_cents"`
	Currency    string `json:"currency"`
	WeightGrams int    `json:"weight_grams,omitempty"`
}

// CatalogClient resolves SKU prices from svc-catalog with a short TTL cache.
type CatalogClient interface {
	Item(ctx context.Context, sku string) (CatalogItem, error)
}

// HTTPCatalogClient talks to svc-catalog over loopback HTTP.
type HTTPCatalogClient struct {
	BaseURL string
	Client  *http.Client
	Cache   *store.PriceCache
}

// NewHTTPCatalogClient builds a client with a bounded timeout and price cache.
func NewHTTPCatalogClient(baseURL string, timeout time.Duration) *HTTPCatalogClient {
	if timeout <= 0 {
		timeout = 2500 * time.Millisecond
	}
	return &HTTPCatalogClient{
		BaseURL: strings.TrimRight(baseURL, "/"),
		Client:  &http.Client{Timeout: timeout, Transport: &http.Transport{Proxy: nil}},
		Cache:   store.NewPriceCache(15 * time.Second),
	}
}

// Item returns a catalog item, consulting the price cache first.
func (c *HTTPCatalogClient) Item(ctx context.Context, sku string) (CatalogItem, error) {
	if sku == "" {
		return CatalogItem{}, errors.New("sku is required")
	}
	if c.Cache != nil {
		if price, name, category, ok := c.Cache.Lookup(sku); ok {
			return CatalogItem{SKU: sku, Name: name, Category: category, PriceCents: price}, nil
		}
	}
	if c.BaseURL == "" {
		return CatalogItem{}, errors.New("catalog url is not configured")
	}
	endpoint := c.BaseURL + "/items/" + url.PathEscape(sku)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return CatalogItem{}, err
	}
	resp, err := c.Client.Do(req)
	if err != nil {
		return CatalogItem{}, fmt.Errorf("catalog request failed: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return CatalogItem{}, err
	}
	if resp.StatusCode != http.StatusOK {
		return CatalogItem{}, fmt.Errorf("catalog answered status %d", resp.StatusCode)
	}
	var body struct {
		Item CatalogItem `json:"item"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		return CatalogItem{}, fmt.Errorf("catalog returned invalid json: %w", err)
	}
	if body.Item.SKU == "" {
		body.Item.SKU = sku
	}
	if c.Cache != nil && body.Item.PriceCents > 0 {
		c.Cache.Store(sku, body.Item.PriceCents, body.Item.Name, body.Item.Category)
	}
	return body.Item, nil
}

// ProbeHealth performs a GET /health probe against an upstream base URL and
// requires status 200 with a JSON body where ok is true.
func ProbeHealth(ctx context.Context, client *http.Client, base string) error {
	if strings.TrimSpace(base) == "" {
		return errors.New("missing url")
	}
	if client == nil {
		client = &http.Client{Timeout: 2 * time.Second, Transport: &http.Transport{Proxy: nil}}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(base, "/")+"/health", nil)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("status %d", resp.StatusCode)
	}
	var body struct {
		OK bool `json:"ok"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<16)).Decode(&body); err != nil {
		return err
	}
	if !body.OK {
		return errors.New("ok=false")
	}
	return nil
}
