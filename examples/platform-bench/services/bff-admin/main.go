package main

// The admin BFF: a compiled Go binary with no module requirements. It reads
// Postgres with the client in pgwire.go, asks the inventory service for stock,
// and probes the billing service. `prepare:` rebuilds this binary from the
// sources in prepare_inputs, so BuildVersion is what a caller sees when the
// binary and the checkout disagree.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// BuildVersion names the binary this process runs. Editing it changes the
// bytes `go build` produces, which is what a selective rebuild is checked
// against.
const BuildVersion = "admin-bff-v1"

const serviceName = "bff-admin"

type config struct {
	port         int
	pgHost       string
	pgPort       int
	pgDB         string
	inventoryURL string
	billingURL   string
}

func integerEnv(name string, fallback int) (int, error) {
	raw := os.Getenv(name)
	if raw == "" {
		if fallback == 0 {
			return 0, fmt.Errorf("%s is required", name)
		}
		return fallback, nil
	}
	value, err := strconv.Atoi(raw)
	if err != nil || value <= 0 {
		return 0, fmt.Errorf("%s=%q is not a positive integer", name, raw)
	}
	return value, nil
}

func stringEnv(name, fallback string) string {
	if value := os.Getenv(name); value != "" {
		return strings.TrimRight(value, "/")
	}
	return fallback
}

func loadConfig() (config, error) {
	port, err := integerEnv("PORT", 0)
	if err != nil {
		return config{}, err
	}
	pgPort, err := integerEnv("PG_PORT", 5432)
	if err != nil {
		return config{}, err
	}
	return config{
		port:         port,
		pgHost:       stringEnv("PG_HOST", "127.0.0.1"),
		pgPort:       pgPort,
		pgDB:         stringEnv("PG_DB", "plat_main"),
		inventoryURL: stringEnv("INVENTORY_URL", ""),
		billingURL:   stringEnv("BILLING_URL", ""),
	}, nil
}

type server struct {
	cfg    config
	client *http.Client
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	data, err := json.Marshal(payload)
	if err != nil {
		http.Error(w, `{"ok":false,"error":"encoding the response failed"}`, http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(data)
}

// probeHealth asks a dependency's /health and treats a non-200 or ok=false as
// the dependency's refusal, with the reason kept for the caller.
func probeHealth(client *http.Client, base string) error {
	if base == "" {
		return errors.New("no URL configured")
	}
	endpoint := base + "/health"
	response, err := client.Get(endpoint)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("%s answered %d", endpoint, response.StatusCode)
	}
	var body struct {
		OK bool `json:"ok"`
	}
	if err := json.NewDecoder(response.Body).Decode(&body); err != nil {
		return fmt.Errorf("%s sent an unreadable body: %w", endpoint, err)
	}
	if !body.OK {
		return fmt.Errorf("%s reported ok=false", endpoint)
	}
	return nil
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
	if _, err := Query(s.cfg.pgHost, s.cfg.pgPort, "plat", s.cfg.pgDB, "SELECT 1"); err != nil {
		record("postgres", err)
	} else {
		record("postgres", nil)
	}
	record("inventory", probeHealth(s.client, s.cfg.inventoryURL))
	record("billing", probeHealth(s.client, s.cfg.billingURL))

	payload := map[string]any{
		"ok":      len(failing) == 0,
		"service": serviceName,
		"version": BuildVersion,
		"deps":    deps,
	}
	status := http.StatusOK
	if len(failing) > 0 {
		status = http.StatusServiceUnavailable
		payload["failing"] = failing
	}
	writeJSON(w, status, payload)
}

func (s *server) handleVersion(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"service": serviceName, "version": BuildVersion})
}

func (s *server) dashboard(w http.ResponseWriter, r *http.Request) {
	const countsQuery = "SELECT (SELECT count(*) FROM catalog_items) AS catalog_items, " +
		"(SELECT count(*) FROM orders) AS orders, " +
		"(SELECT count(*) FROM fulfillment_receipts) AS fulfillment_receipts"
	rows, err := Query(s.cfg.pgHost, s.cfg.pgPort, "plat", s.cfg.pgDB, countsQuery)
	if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{
			"ok": false, "service": serviceName, "error": fmt.Sprintf("postgres: %v", err),
		})
		return
	}
	counts := map[string]int64{}
	if len(rows) > 0 {
		for name, value := range rows[0] {
			if value == nil {
				continue
			}
			parsed, parseErr := strconv.ParseInt(*value, 10, 64)
			if parseErr != nil {
				continue
			}
			counts[name] = parsed
		}
	}

	stock, err := s.fetchStock()
	if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{
			"ok": false, "service": serviceName, "error": fmt.Sprintf("svc-inventory: %v", err),
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":        true,
		"version":   BuildVersion,
		"counts":    counts,
		"inventory": stock,
	})
}

func (s *server) fetchStock() ([]map[string]any, error) {
	if s.cfg.inventoryURL == "" {
		return nil, errors.New("no URL configured")
	}
	response, err := s.client.Get(s.cfg.inventoryURL + "/stock")
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("answered %d", response.StatusCode)
	}
	var body struct {
		Stock []map[string]any `json:"stock"`
	}
	if err := json.NewDecoder(response.Body).Decode(&body); err != nil {
		return nil, fmt.Errorf("sent an unreadable body: %w", err)
	}
	return body.Stock, nil
}

func (s *server) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/health", s.handleHealth)
	mux.HandleFunc("/version", s.handleVersion)
	mux.HandleFunc("/api/dashboard", s.dashboard)
	return mux
}

func main() {
	log.SetFlags(0)
	log.SetPrefix(serviceName + " ")

	cfg, err := loadConfig()
	if err != nil {
		fmt.Fprintf(os.Stderr, "FATAL: %s %v (set required environment variables)\n", serviceName, err)
		os.Exit(2)
	}
	app := &server{
		cfg:    cfg,
		client: &http.Client{Timeout: 2500 * time.Millisecond},
	}
	httpServer := &http.Server{
		Addr:              fmt.Sprintf("127.0.0.1:%d", cfg.port),
		Handler:           app.routes(),
		ReadHeaderTimeout: 5 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = httpServer.Shutdown(shutdownCtx)
	}()

	log.Printf("listening on 127.0.0.1:%d (version %s)", cfg.port, BuildVersion)
	if err := httpServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		fmt.Fprintf(os.Stderr, "FATAL: %s %v\n", serviceName, err)
		os.Exit(1)
	}
	log.Print("stopped")
}
