package main

import (
	"context"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"meridian/services/go-shared/contracts"
	"meridian/services/go-shared/kit"
	"meridian/services/svc-pricing/internal/httpapi"
	"meridian/services/svc-pricing/internal/policy"
	"meridian/services/svc-pricing/internal/store"
)

const serviceName = httpapi.ServiceName

func mustBenchRoot() string {
	return kit.Env("BENCH_ROOT", "..")
}

func main() {
	port, err := kit.RequirePort()
	if err != nil {
		kit.LogEvent(serviceName, "ERROR", "missing_port", "positive integer PORT required", nil)
		os.Exit(2)
	}
	logger := kit.NewLogger(serviceName)
	benchRoot := mustBenchRoot()
	taxPath := kit.ResolveBenchPath("TAX_TABLES_FILE", filepath.Join("config", "tax_tables.json"), benchRoot)
	taxStore, err := store.LoadTaxStore(taxPath)
	if err != nil {
		logger.Error("E_TAX_TABLES_MISSING", "tax tables file missing or invalid", map[string]any{
			"path": taxPath, "error": err.Error(),
		})
		os.Exit(2)
	}
	table, err := taxStore.MustTable()
	if err != nil {
		logger.Error("E_TAX_TABLES_MISSING", "tax tables file missing or invalid", map[string]any{"error": err.Error()})
		os.Exit(2)
	}
	engine, err := policy.NewEngine(table)
	if err != nil {
		logger.Error("E_TAX_TABLES_INVALID", "tax table failed policy validation", map[string]any{"error": err.Error()})
		os.Exit(2)
	}
	catalogURL := kit.Env("CATALOG_URL", "")
	identityURL := kit.Env("IDENTITY_URL", "")
	app, err := httpapi.NewApp(httpapi.Config{
		CatalogURL:  catalogURL,
		IdentityURL: identityURL,
		TaxStore:    taxStore,
		Engine:      engine,
		Logger:      logger,
	})
	if err != nil {
		logger.Error("E_PRICING_INIT", "pricing application failed to initialise", map[string]any{"error": err.Error()})
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	go func() {
		interval := kit.EnvMillis("TAX_WATCH_INTERVAL_MS", 2*time.Second)
		watcher := store.NewWatcher(taxPath, interval, logger, func(digest string) {
			if err := taxStore.Reload(); err != nil {
				logger.Warn("E_TAX_RELOAD_REJECTED", "tax table reload rejected; keeping previous table", map[string]any{
					"error": err.Error(),
				})
				return
			}
			updated, err := taxStore.MustTable()
			if err != nil {
				return
			}
			fresh, err := policy.NewEngine(updated)
			if err != nil {
				logger.Warn("E_TAX_RELOAD_REJECTED", "rebuilt tax policy failed validation", map[string]any{
					"error": err.Error(),
				})
				return
			}
			app.SetEngine(fresh)
			logger.Info("tax_table_reloaded", "tax tables reloaded", map[string]any{"digest": digest})
		})
		watcher.Run(ctx)
	}()
	code := kit.RunHTTP(kit.ServerOptions{
		Service:  serviceName,
		Root:     benchRoot,
		Port:     port,
		Handler:  app.Handler(),
		Metadata: map[string]any{"contract_version": contracts.ContractVersion},
		Logger:   logger,
		Chatter:  true,
	})
	os.Exit(code)
}
