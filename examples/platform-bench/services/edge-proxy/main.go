package main

import (
	"os"
	"time"

	"meridian/services/edge-proxy/internal/httpapi"
	"meridian/services/edge-proxy/internal/router"
	"meridian/services/go-shared/kit"
)

const serviceName = httpapi.ServiceName

func main() {
	port, err := kit.RequirePort()
	if err != nil {
		kit.LogEvent(serviceName, "ERROR", "missing_port", "positive integer PORT required", nil)
		os.Exit(2)
	}
	logger := kit.NewLogger(serviceName)
	root := kit.Env("BENCH_ROOT", "..")
	targets := httpapi.BuildEndpoints(
		kit.Env("BFF_STORE_URL", ""),
		kit.Env("BFF_ADMIN_URL", ""),
		kit.Env("WEB_STORE_URL", ""),
		kit.Env("WEB_ADMIN_URL", ""),
	)
	table := router.NewTable(targets)
	breakThreshold := kit.EnvInt("BREAKER_FAILURE_THRESHOLD", 5)
	breakCooldown := kit.EnvMillis("BREAKER_COOLDOWN_MS", 5*time.Second)
	healthTTL := kit.EnvMillis("HEALTH_CACHE_TTL_MS", 250*time.Millisecond)
	app, err := httpapi.NewApp(httpapi.Config{
		Table:    table,
		Health:   router.NewHealthTracker(targets, healthTTL, nil),
		Breakers: router.NewBreakerBank(breakThreshold, breakCooldown),
		Metrics:  router.NewProxyMetrics(),
		Logger:   logger,
	})
	if err != nil {
		logger.Error("E_EDGE_INIT", "edge application failed to initialise", map[string]any{"error": err.Error()})
		os.Exit(2)
	}
	code := kit.RunHTTP(kit.ServerOptions{
		Service: serviceName, Root: root, Port: port, Handler: app.Handler(), Logger: logger, Chatter: true,
	})
	os.Exit(code)
}
