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
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"meridian/services/go-shared/contracts"
	"meridian/services/go-shared/kit"
)

const serviceName = "svc-pricing"

type taxTables struct {
	Regions map[string]int `json:"regions"`
}

type quoteRequest struct {
	SKU            string `json:"sku"`
	Qty            int    `json:"qty"`
	PromoCode      string `json:"promo_code"`
	Region         string `json:"region"`
	UnitPriceCents int    `json:"unit_price_cents"`
}

func mustBenchRoot() string {
	if raw := os.Getenv("BENCH_ROOT"); raw != "" {
		return raw
	}
	return ".."
}

func loadTaxTables(path string) (taxTables, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return taxTables{}, err
	}
	var doc taxTables
	if err := json.Unmarshal(raw, &doc); err != nil {
		return taxTables{}, err
	}
	if doc.Regions == nil {
		return taxTables{}, errors.New("regions missing")
	}
	return doc, nil
}

func main() {
	portStr := os.Getenv("PORT")
	port, err := strconv.Atoi(portStr)
	if err != nil || port <= 0 {
		kit.LogEvent(serviceName, "ERROR", "missing_port", "positive integer PORT required", nil)
		os.Exit(2)
	}
	benchRoot := mustBenchRoot()
	taxPath := os.Getenv("TAX_TABLES_FILE")
	if taxPath == "" {
		taxPath = filepath.Join(benchRoot, "config", "tax_tables.json")
	}
	tables, err := loadTaxTables(taxPath)
	if err != nil {
		kit.LogEvent(serviceName, "ERROR", "E_TAX_TABLES_MISSING", "tax tables file missing or invalid", nil)
		os.Exit(2)
	}
	catalogURL := strings.TrimRight(os.Getenv("CATALOG_URL"), "/")
	identityURL := strings.TrimRight(os.Getenv("IDENTITY_URL"), "/")
	client := &http.Client{
		Timeout:   2500 * time.Millisecond,
		Transport: &http.Transport{Proxy: nil},
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		deps := map[string]string{}
		ok := true
		for name, base := range map[string]string{"catalog": catalogURL, "identity": identityURL} {
			if probeHealth(client, base) != nil {
				deps[name] = "unavailable"
				ok = false
			} else {
				deps[name] = "ok"
			}
		}
		payload := map[string]any{
			"ok":               ok,
			"service":          serviceName,
			"contract_version": contracts.ContractVersion,
			"tax_rate_bps":     contracts.TaxRateBps,
			"deps":             deps,
		}
		status := http.StatusOK
		if !ok {
			status = http.StatusServiceUnavailable
		}
		writeJSON(w, status, payload)
	})

	mux.HandleFunc("/quote", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false})
			return
		}
		var body quoteRequest
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false})
			return
		}
		if body.Qty <= 0 {
			body.Qty = 1
		}
		unit := body.UnitPriceCents
		if unit <= 0 {
			if body.SKU == "" {
				writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "sku required"})
				return
			}
			price, err := fetchItemPrice(client, catalogURL, body.SKU)
			if err != nil {
				writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": "catalog unavailable"})
				return
			}
			unit = price
		}
		rate := contracts.TaxRateBps
		if body.Region != "" {
			if regionRate, found := tables.Regions[body.Region]; found {
				rate = regionRate
			}
		}
		quote := CalculateQuote(unit, body.Qty, body.PromoCode, rate)
		out := map[string]any{"ok": true}
		data, _ := json.Marshal(quote)
		_ = json.Unmarshal(data, &out)
		writeJSON(w, http.StatusOK, out)
	})

	server := &http.Server{
		Addr:              fmt.Sprintf("127.0.0.1:%d", port),
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		kit.RemoveLive(benchRoot, serviceName)
		_ = server.Shutdown(shutdownCtx)
	}()

	ln, err := net.Listen("tcp", server.Addr)
	if err != nil {
		kit.LogEvent(serviceName, "ERROR", "bind_failed", "listen failed", map[string]any{"error": err.Error()})
		os.Exit(1)
	}
	kit.LogEvent(serviceName, "INFO", "", "listening", map[string]any{"port": port})
	_ = kit.WriteLive(benchRoot, serviceName, port, map[string]any{"contract_version": contracts.ContractVersion})
	if err := server.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		kit.RemoveLive(benchRoot, serviceName)
		kit.LogEvent(serviceName, "ERROR", "", "server stopped with error", map[string]any{"error": err.Error()})
		os.Exit(1)
	}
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
	var body struct {
		OK bool `json:"ok"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return err
	}
	if !body.OK {
		return errors.New("ok=false")
	}
	return nil
}

func fetchItemPrice(client *http.Client, base, sku string) (int, error) {
	resp, err := client.Get(base + "/items/" + sku)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("status %d", resp.StatusCode)
	}
	var body struct {
		Item struct {
			PriceCents int `json:"price_cents"`
		} `json:"item"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		return 0, err
	}
	return body.Item.PriceCents, nil
}