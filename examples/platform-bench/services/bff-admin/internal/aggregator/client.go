package aggregator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

// Downstream abstracts the HTTP dependencies the admin BFF reads from.
type Downstream interface {
	Health(ctx context.Context, name string) error
	Stock(ctx context.Context) ([]map[string]any, error)
	Deliveries(ctx context.Context) ([]map[string]any, error)
	Shipments(ctx context.Context) ([]map[string]any, error)
	InventoryHealth(ctx context.Context) (map[string]any, error)
}

// Endpoints holds the base URLs of the four downstream services.
type Endpoints struct {
	Inventory string
	Payments  string
	Shipping  string
	Webhooks  string
}

// HTTPClient implements Downstream using loopback HTTP JSON endpoints.
type HTTPClient struct {
	Endpoints Endpoints
	Client    *http.Client
}

// NewHTTPClient builds a client with a bounded timeout and no proxy.
func NewHTTPClient(endpoints Endpoints, timeout time.Duration) *HTTPClient {
	if timeout <= 0 {
		timeout = 2500 * time.Millisecond
	}
	return &HTTPClient{
		Endpoints: Endpoints{
			Inventory: strings.TrimRight(endpoints.Inventory, "/"),
			Payments:  strings.TrimRight(endpoints.Payments, "/"),
			Shipping:  strings.TrimRight(endpoints.Shipping, "/"),
			Webhooks:  strings.TrimRight(endpoints.Webhooks, "/"),
		},
		Client: &http.Client{Timeout: timeout, Transport: &http.Transport{Proxy: nil}},
	}
}

func (c *HTTPClient) base(name string) string {
	switch name {
	case "inventory":
		return c.Endpoints.Inventory
	case "payments":
		return c.Endpoints.Payments
	case "shipping":
		return c.Endpoints.Shipping
	case "webhooks":
		return c.Endpoints.Webhooks
	default:
		return ""
	}
}

// Health probes one downstream's /health endpoint.
func (c *HTTPClient) Health(ctx context.Context, name string) error {
	base := c.base(name)
	if base == "" {
		return errors.New("missing url")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/health", nil)
	if err != nil {
		return err
	}
	resp, err := c.Client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("status %d", resp.StatusCode)
	}
	var payload struct {
		OK bool `json:"ok"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<16)).Decode(&payload); err != nil {
		return err
	}
	if !payload.OK {
		return errors.New("ok=false")
	}
	return nil
}

func (c *HTTPClient) getJSON(ctx context.Context, url string, target any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := c.Client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("status %d", resp.StatusCode)
	}
	return json.Unmarshal(raw, target)
}

// Stock fetches inventory stock rows.
func (c *HTTPClient) Stock(ctx context.Context) ([]map[string]any, error) {
	var payload struct {
		Stock []map[string]any `json:"stock"`
	}
	if err := c.getJSON(ctx, c.Endpoints.Inventory+"/stock", &payload); err != nil {
		return nil, err
	}
	return payload.Stock, nil
}

// InventoryHealth fetches the inventory health document.
func (c *HTTPClient) InventoryHealth(ctx context.Context) (map[string]any, error) {
	var payload map[string]any
	if err := c.getJSON(ctx, c.Endpoints.Inventory+"/health", &payload); err != nil {
		return nil, err
	}
	return payload, nil
}

// Deliveries fetches recent webhook deliveries.
func (c *HTTPClient) Deliveries(ctx context.Context) ([]map[string]any, error) {
	var payload struct {
		Deliveries []map[string]any `json:"deliveries"`
	}
	if err := c.getJSON(ctx, c.Endpoints.Webhooks+"/deliveries", &payload); err != nil {
		return nil, err
	}
	return payload.Deliveries, nil
}

// Shipments fetches recent shipments.
func (c *HTTPClient) Shipments(ctx context.Context) ([]map[string]any, error) {
	var payload struct {
		Shipments []map[string]any `json:"shipments"`
	}
	if err := c.getJSON(ctx, c.Endpoints.Shipping+"/shipments", &payload); err != nil {
		return nil, err
	}
	return payload.Shipments, nil
}

// FetchJSON is a small helper for additional admin read models.
func FetchJSON(ctx context.Context, client *http.Client, url string, target any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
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
	return json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(target)
}

// ProbeResult carries one dependency probe outcome for /health.
type ProbeResult struct {
	Name  string
	OK    bool
	Error string
}

// ProbeAll runs health probes concurrently so a slow dependency does not
// multiply the admin health latency.
func ProbeAll(ctx context.Context, downstream Downstream, names ...string) []ProbeResult {
	results := make([]ProbeResult, len(names))
	var wg sync.WaitGroup
	for i, name := range names {
		wg.Add(1)
		go func(index int, dep string) {
			defer wg.Done()
			if err := downstream.Health(ctx, dep); err != nil {
				results[index] = ProbeResult{Name: dep, OK: false, Error: err.Error()}
				return
			}
			results[index] = ProbeResult{Name: dep, OK: true}
		}(i, name)
	}
	wg.Wait()
	return results
}
