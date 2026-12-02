package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"meridian/services/go-shared/kit"
	"meridian/services/go-shared/natswire"
	"meridian/services/go-shared/pgwire"
)

const serviceName = "svc-shipping"

func benchRoot() string {
	if v := os.Getenv("BENCH_ROOT"); v != "" {
		return v
	}
	return ".."
}

type dispatchBody struct {
	OrderID  string `json:"order_id"`
	Priority string `json:"priority"`
}

func main() {
	port, err := strconv.Atoi(os.Getenv("PORT"))
	if err != nil || port <= 0 {
		kit.LogEvent(serviceName, "ERROR", "missing_port", "positive integer PORT required", nil)
		os.Exit(2)
	}
	pgHost := envOr("PG_HOST", "127.0.0.1")
	pgPort, _ := strconv.Atoi(envOr("PG_PORT", "5432"))
	pgDB := envOr("PG_DB", "plat_main")
	natsHost := envOr("NATS_HOST", "127.0.0.1")
	natsPort, _ := strconv.Atoi(envOr("NATS_PORT", "4222"))
	root := benchRoot()

	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		pgOK := true
		if _, err := pgwire.Query(pgHost, pgPort, "plat", pgDB, "SELECT 1"); err != nil {
			pgOK = false
		}
		natsOK := natswire.Ping(natsHost, natsPort) == nil
		ok := pgOK && natsOK
		status := http.StatusOK
		if !ok {
			status = http.StatusServiceUnavailable
		}
		writeJSON(w, status, map[string]any{
			"ok": ok, "service": serviceName,
			"deps": map[string]string{
				"postgres": mapBool(pgOK),
				"nats":       mapBool(natsOK),
			},
		})
	})

	mux.HandleFunc("/dispatch", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false})
			return
		}
		var body dispatchBody
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false})
			return
		}
		orderID := strings.TrimSpace(body.OrderID)
		priority := strings.TrimSpace(body.Priority)
		if priority == "" {
			priority = "standard"
		}
		if orderID == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false})
			return
		}
		shipmentID := fmt.Sprintf("shp-%s", orderID)
		tracking := fmt.Sprintf("TRK-%s", randomAlpha(8))
		carrier := "meridian-ground"
		fee := 500
		if priority == "express" {
			carrier = "meridian-express"
			fee = 1200
		}
		_, err := pgwire.Query(
			pgHost, pgPort, "plat", pgDB,
			"INSERT INTO shipments (id, order_id, carrier, tracking_code, fee_cents, status) VALUES ("+
				pgwire.Quote(shipmentID)+", "+pgwire.Quote(orderID)+", "+pgwire.Quote(carrier)+", "+
				pgwire.Quote(tracking)+", "+strconv.Itoa(fee)+", 'dispatched') ON CONFLICT (order_id) DO NOTHING",
		)
		if err != nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{"ok": false})
			return
		}
		payload, _ := json.Marshal(map[string]any{
			"shipment_id": shipmentID, "order_id": orderID, "carrier": carrier, "tracking_code": tracking,
		})
		_ = natswire.Publish(natsHost, natsPort, "meridian.shipments.dispatched", payload)
		writeJSON(w, http.StatusCreated, map[string]any{
			"ok": true, "shipment_id": shipmentID, "order_id": orderID,
			"carrier": carrier, "tracking_code": tracking, "fee_cents": fee, "status": "dispatched",
		})
	})

	mux.HandleFunc("/shipments", func(w http.ResponseWriter, r *http.Request) {
		rows, err := pgwire.Query(pgHost, pgPort, "plat", pgDB,
			"SELECT id, order_id, carrier, tracking_code, fee_cents, status, created_at "+
				"FROM shipments ORDER BY created_at DESC LIMIT 50")
		if err != nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{"ok": false})
			return
		}
		out := make([]map[string]any, 0, len(rows))
		for _, row := range rows {
			item := map[string]any{}
			for k, v := range row {
				if v == nil {
					item[k] = nil
					continue
				}
				item[k] = *v
			}
			out = append(out, item)
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "shipments": out})
	})

	server := &http.Server{Addr: fmt.Sprintf("127.0.0.1:%d", port), Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	go func() {
		<-ctx.Done()
		kit.RemoveLive(root, serviceName)
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = server.Shutdown(shutdownCtx)
	}()
	ln, err := net.Listen("tcp", server.Addr)
	if err != nil {
		kit.LogEvent(serviceName, "ERROR", "bind_failed", "listen failed", map[string]any{"error": err.Error()})
		os.Exit(1)
	}
	_ = kit.WriteLive(root, serviceName, port, nil)
	kit.LogEvent(serviceName, "INFO", "", "listening", map[string]any{"port": port})
	if err := server.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		kit.RemoveLive(root, serviceName)
		os.Exit(1)
	}
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	data, _ := json.Marshal(payload)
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

func mapBool(ok bool) string {
	if ok {
		return "ok"
	}
	return "unavailable"
}

func randomAlpha(n int) string {
	const letters = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"
	out := make([]byte, n)
	for i := 0; i < n; i++ {
		idx, _ := rand.Int(rand.Reader, big.NewInt(int64(len(letters))))
		out[i] = letters[idx.Int64()]
	}
	return string(out)
}