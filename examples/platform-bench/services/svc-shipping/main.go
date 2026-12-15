package main

import (
	"context"
	"os"
	"time"

	"meridian/services/go-shared/kit"
	"meridian/services/go-shared/natswire"
	"meridian/services/svc-shipping/internal/events"
	"meridian/services/svc-shipping/internal/httpapi"
	"meridian/services/svc-shipping/internal/repository"
)

const serviceName = httpapi.ServiceName

func benchRoot() string {
	return kit.Env("BENCH_ROOT", "..")
}

func main() {
	port, err := kit.RequirePort()
	if err != nil {
		kit.LogEvent(serviceName, "ERROR", "missing_port", "positive integer PORT required", nil)
		os.Exit(2)
	}
	logger := kit.NewLogger(serviceName)
	pgHost := kit.Env("PG_HOST", "127.0.0.1")
	pgPort := kit.EnvInt("PG_PORT", 5432)
	pgDB := kit.Env("PG_DB", "plat_main")
	natsHost := kit.Env("NATS_HOST", "127.0.0.1")
	natsPort := kit.EnvInt("NATS_PORT", 4222)
	root := benchRoot()

	repo := repository.NewPGRepository(pgHost, pgPort, pgDB)
	publisher := events.NewNATSPublisher(natsHost, natsPort)
	defer func() { _ = publisher.Close() }()
	app, err := httpapi.NewApp(httpapi.Config{
		Repository: repo,
		Publisher:  publisher,
		PostgresOK: func(ctx context.Context) bool {
			probeCtx, cancel := context.WithTimeout(ctx, time.Second)
			defer cancel()
			return repo.Ping(probeCtx) == nil
		},
		NATSOK: func(ctx context.Context) bool {
			deadline := time.Now().Add(time.Second)
			_ = ctx
			for time.Now().Before(deadline) {
				if natswire.Ping(natsHost, natsPort) == nil {
					return true
				}
				time.Sleep(50 * time.Millisecond)
			}
			return false
		},
		Logger: logger,
	})
	if err != nil {
		logger.Error("E_SHIPPING_INIT", "shipping application failed to initialise", map[string]any{"error": err.Error()})
		os.Exit(2)
	}
	code := kit.RunHTTP(kit.ServerOptions{
		Service: serviceName, Root: root, Port: port, Handler: app.Handler(), Logger: logger, Chatter: true,
	})
	os.Exit(code)
}
