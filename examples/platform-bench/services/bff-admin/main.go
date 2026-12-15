package main

import (
	"context"
	"os"
	"strings"
	"time"

	"meridian/services/bff-admin/internal/aggregator"
	"meridian/services/bff-admin/internal/httpapi"
	"meridian/services/go-shared/kit"
	"meridian/services/go-shared/pgwire"
)

const BuildVersion = "meridian-admin-v5.0"
const serviceName = "bff-admin"

type config struct {
	port          int
	pgHost        string
	pgPort        int
	pgDB          string
	inventoryURL  string
	paymentsURL   string
	shippingURL   string
	webhooksURL   string
	benchRoot     string
}

func loadConfig() (config, error) {
	port, err := kit.RequirePort()
	if err != nil {
		return config{}, err
	}
	return config{
		port:         port,
		pgHost:       kit.Env("PG_HOST", "127.0.0.1"),
		pgPort:       kit.EnvInt("PG_PORT", 5432),
		pgDB:         kit.Env("PG_DB", "plat_main"),
		inventoryURL: strings.TrimRight(os.Getenv("INVENTORY_URL"), "/"),
		paymentsURL:  strings.TrimRight(os.Getenv("PAYMENTS_URL"), "/"),
		shippingURL:  strings.TrimRight(os.Getenv("SHIPPING_URL"), "/"),
		webhooksURL:  strings.TrimRight(os.Getenv("WEBHOOKS_URL"), "/"),
		benchRoot:    kit.Env("BENCH_ROOT", ".."),
	}, nil
}

func main() {
	cfg, err := loadConfig()
	if err != nil {
		kit.LogEvent(serviceName, "ERROR", "missing_port", err.Error(), nil)
		os.Exit(2)
	}
	logger := kit.NewLogger(serviceName)
	query := func(sql string) ([]pgwire.Row, error) {
		return pgwire.Query(cfg.pgHost, cfg.pgPort, "plat", cfg.pgDB, sql)
	}
	endpoints := aggregator.Endpoints{
		Inventory: cfg.inventoryURL, Payments: cfg.paymentsURL,
		Shipping: cfg.shippingURL, Webhooks: cfg.webhooksURL,
	}
	downstream := aggregator.NewHTTPClient(endpoints, 2500*time.Millisecond)
	agg := &aggregator.Aggregator{
		Query: query, Downstream: downstream, Version: BuildVersion,
	}
	app, err := httpapi.NewApp(httpapi.Config{
		Version:    BuildVersion,
		Aggregator: agg,
		Downstream: downstream,
		Endpoints:  endpoints,
		CheckPostgres: func(ctx context.Context) error {
			_ = ctx
			_, err := query("SELECT 1")
			return err
		},
		Logger: logger,
	})
	if err != nil {
		logger.Error("E_ADMIN_INIT", "admin application failed to initialise", map[string]any{"error": err.Error()})
		os.Exit(2)
	}
	code := kit.RunHTTP(kit.ServerOptions{
		Service: serviceName, Root: cfg.benchRoot, Port: cfg.port,
		Handler: app.Handler(), Metadata: map[string]any{"version": BuildVersion},
		Logger: logger, Chatter: true,
	})
	os.Exit(code)
}
