package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"meridian/services/go-shared/kit"
	"meridian/services/go-shared/pgwire"
)

const BuildVersion = "meridian-admin-v5.0"
const serviceName = "bff-admin"

type config struct {
	port         int
	pgHost       string
	pgPort       int
	pgDB         string
	inventoryURL string
	paymentsURL  string
	shippingURL  string
	webhooksURL  string
	benchRoot    string
}

func loadConfig() (config, error) {
	port, err := strconv.Atoi(os.Getenv("PORT"))
	if err != nil || port <= 0 {
		return config{}, errors.New("PORT required")
	}
	pgPort, _ := strconv.Atoi(envOr("PG_PORT", "5432"))
	root := envOr("BENCH_ROOT", "..")
	return config{
		port:         port,
		pgHost:       envOr("PG_HOST", "127.0.0.1"),
		pgPort:       pgPort,
		pgDB:         envOr("PG_DB", "plat_main"),
		inventoryURL: strings.TrimRight(os.Getenv("INVENTORY_URL"), "/"),
		paymentsURL:  strings.TrimRight(os.Getenv("PAYMENTS_URL"), "/"),
		shippingURL:  strings.TrimRight(os.Getenv("SHIPPING_URL"), "/"),
		webhooksURL:  strings.TrimRight(os.Getenv("WEBHOOKS_URL"), "/"),
		benchRoot:    root,
	}, nil
}

type server struct {
	cfg    config
	client *http.Client
}

func main() {
	cfg, err := loadConfig()
	if err != nil {
		kit.LogEvent(serviceName, "ERROR", "missing_port", err.Error(), nil)
		os.Exit(2)
	}
	app := &server{
		cfg: cfg,
		client: &http.Client{
			Timeout:   2500 * time.Millisecond,
			Transport: &http.Transport{Proxy: nil},
		},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/health", app.handleHealth)
	mux.HandleFunc("/version", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "service": serviceName, "version": BuildVersion})
	})
	mux.HandleFunc("/api/dashboard", app.dashboard)
	mux.HandleFunc("/api/ledger", app.proxyInventory)
	mux.HandleFunc("/api/webhooks", app.proxyWebhooks)

	httpServer := &http.Server{
		Addr:              fmt.Sprintf("127.0.0.1:%d", cfg.port),
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	go func() {
		<-ctx.Done()
		kit.RemoveLive(cfg.benchRoot, serviceName)
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = httpServer.Shutdown(shutdownCtx)
	}()
	ln, err := net.Listen("tcp", httpServer.Addr)
	if err != nil {
		kit.LogEvent(serviceName, "ERROR", "bind_failed", "listen failed", map[string]any{"error": err.Error()})
		os.Exit(1)
	}
	_ = kit.WriteLive(cfg.benchRoot, serviceName, cfg.port, map[string]any{"version": BuildVersion})
	kit.LogEvent(serviceName, "INFO", "", "listening", map[string]any{"port": cfg.port})
	if err := httpServer.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		kit.RemoveLive(cfg.benchRoot, serviceName)
		os.Exit(1)
	}
}

func (s *server) handleHealth(w http.ResponseWriter, r *http.Request) {
	deps := map[string]string{}
	failing := []string{}
	record := func(name string, err error) {
		if err != nil {
			deps[name] = err.Error()
			failing = append(failing, name)
			return
		}
		deps[name] = "ok"
	}
	if _, err := pgwire.Query(s.cfg.pgHost, s.cfg.pgPort, "plat", s.cfg.pgDB, "SELECT 1"); err != nil {
		record("postgres", err)
	} else {
		record("postgres", nil)
	}
	for name, url := range map[string]string{
		"inventory": s.cfg.inventoryURL,
		"payments":  s.cfg.paymentsURL,
		"shipping":  s.cfg.shippingURL,
		"webhooks":  s.cfg.webhooksURL,
	} {
		record(name, probeHealth(s.client, url))
	}
	ok := len(failing) == 0
	status := http.StatusOK
	if !ok {
		status = http.StatusServiceUnavailable
	}
	writeJSON(w, status, map[string]any{
		"ok": ok, "service": serviceName, "version": BuildVersion, "deps": deps,
	})
}

func (s *server) dashboard(w http.ResponseWriter, r *http.Request) {
	orderRows, err := pgwire.Query(s.cfg.pgHost, s.cfg.pgPort, "plat", s.cfg.pgDB,
		"SELECT o.id, o.sku, o.qty, o.total_cents, o.status, o.priority, o.created_at, "+
			"s.id AS shipment_id, s.carrier, s.tracking_code, s.status AS shipment_status, "+
			"f.shipment_id AS receipt_shipment_id, f.worker_pid "+
			"FROM orders o "+
			"LEFT JOIN shipments s ON s.order_id = o.id "+
			"LEFT JOIN fulfillment_receipts f ON f.order_id = o.id "+
			"ORDER BY o.created_at DESC LIMIT 50")
	if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"ok": false})
		return
	}
	orders := make([]map[string]any, 0, len(orderRows))
	shipments := map[string]any{}
	receipts := map[string]any{}
	for _, row := range orderRows {
		orderID := deref(row["id"])
		item := map[string]any{
			"id": orderID, "sku": deref(row["sku"]), "qty": atoi(deref(row["qty"])),
			"total_cents": atoi(deref(row["total_cents"])), "status": deref(row["status"]),
			"priority": deref(row["priority"]), "created_at": deref(row["created_at"]),
		}
		if sid := deref(row["shipment_id"]); sid != "" {
			item["shipment"] = map[string]any{
				"id": sid, "carrier": deref(row["carrier"]), "tracking_code": deref(row["tracking_code"]),
				"status": deref(row["shipment_status"]),
			}
			shipments[orderID] = item["shipment"]
		}
		if rid := deref(row["receipt_shipment_id"]); rid != "" {
			item["fulfillment_receipt"] = map[string]any{
				"shipment_id": rid, "worker_pid": atoi(deref(row["worker_pid"])),
			}
			receipts[orderID] = item["fulfillment_receipt"]
		}
		orders = append(orders, item)
	}
	countRows, _ := pgwire.Query(s.cfg.pgHost, s.cfg.pgPort, "plat", s.cfg.pgDB,
		"SELECT "+
			"(SELECT count(*) FROM orders) AS orders, "+
			"(SELECT count(*) FROM shipments) AS shipments, "+
			"(SELECT count(*) FROM fulfillment_receipts) AS receipts, "+
			"(SELECT count(*) FROM webhook_deliveries) AS webhooks, "+
			"(SELECT count(*) FROM inventory_ledger) AS inventory_skus")
	counts := map[string]int{}
	if len(countRows) > 0 {
		for k, v := range countRows[0] {
			counts[k] = atoi(deref(v))
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "version": BuildVersion, "orders": orders,
		"shipments": shipments, "receipts": receipts, "counts": counts,
	})
}

func (s *server) proxyInventory(w http.ResponseWriter, r *http.Request) {
	proxyGET(s.client, w, s.cfg.inventoryURL+"/stock")
}

func (s *server) proxyWebhooks(w http.ResponseWriter, r *http.Request) {
	proxyGET(s.client, w, s.cfg.webhooksURL+"/deliveries")
}

func proxyGET(client *http.Client, w http.ResponseWriter, url string) {
	resp, err := client.Get(url)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false})
		return
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(body)
}

func probeHealth(client *http.Client, base string) error {
	if base == "" {
		return errors.New("missing url")
	}
	resp, err := client.Get(base + "/health")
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
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return err
	}
	if !payload.OK {
		return errors.New("ok=false")
	}
	return nil
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	data, err := json.Marshal(payload)
	if err != nil {
		http.Error(w, `{"ok":false}`, http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(data)
}

func envOr(name, fallback string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return fallback
}

func deref(v *string) string {
	if v == nil {
		return ""
	}
	return *v
}

func atoi(v string) int {
	n, _ := strconv.Atoi(v)
	return n
}