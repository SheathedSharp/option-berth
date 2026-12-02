package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"meridian/services/go-shared/kit"
)

const serviceName = "edge-proxy"

type routes struct {
	BFFStore string
	BFFAdmin string
	WebStore string
	WebAdmin string
}

func main() {
	port, err := strconv.Atoi(os.Getenv("PORT"))
	if err != nil || port <= 0 {
		kit.LogEvent(serviceName, "ERROR", "missing_port", "positive integer PORT required", nil)
		os.Exit(2)
	}
	root := envOr("BENCH_ROOT", "..")
	rt := routes{
		BFFStore: strings.TrimRight(os.Getenv("BFF_STORE_URL"), "/"),
		BFFAdmin: strings.TrimRight(os.Getenv("BFF_ADMIN_URL"), "/"),
		WebStore: strings.TrimRight(os.Getenv("WEB_STORE_URL"), "/"),
		WebAdmin: strings.TrimRight(os.Getenv("WEB_ADMIN_URL"), "/"),
	}
	client := &http.Client{
		Timeout:   2 * time.Second,
		Transport: &http.Transport{Proxy: nil},
	}
	mux := http.NewServeMux()

	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		deps := map[string]bool{}
		allOK := true
		for name, base := range map[string]string{
			"bff_store": rt.BFFStore, "bff_admin": rt.BFFAdmin, "web_store": rt.WebStore, "web_admin": rt.WebAdmin,
		} {
			ok := probe(client, base)
			deps[name] = ok
			allOK = allOK && ok
		}
		status := http.StatusOK
		if !allOK {
			status = http.StatusServiceUnavailable
		}
		writeJSON(w, status, map[string]any{"ok": allOK, "service": serviceName, "deps": deps})
	})

	mux.HandleFunc("/routes", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{
			"ok": true,
			"routes": []map[string]string{
				{"path": "/api/store/*", "target": rt.BFFStore + "/api/*"},
				{"path": "/api/admin/version", "target": rt.BFFAdmin + "/version"},
				{"path": "/api/admin/*", "target": rt.BFFAdmin + "/api/*"},
				{"path": "/store", "target": rt.WebStore},
				{"path": "/admin", "target": rt.WebAdmin},
				{"path": "/", "target": rt.WebStore + "/"},
			},
		})
	})

	mux.Handle("/api/store/", makeProxy(rt.BFFStore, func(path string) string {
		return "/api/" + strings.TrimPrefix(path, "/api/store/")
	}))
	mux.Handle("/api/admin/version", makeProxy(rt.BFFAdmin, func(path string) string {
		return "/version"
	}))
	mux.Handle("/api/admin/", makeProxy(rt.BFFAdmin, func(path string) string {
		return "/api/" + strings.TrimPrefix(path, "/api/admin/")
	}))
	mux.Handle("/store", makeProxy(rt.WebStore, stripStore))
	mux.Handle("/store/", makeProxy(rt.WebStore, stripStore))
	mux.Handle("/admin", makeProxy(rt.WebAdmin, stripAdmin))
	mux.Handle("/admin/", makeProxy(rt.WebAdmin, stripAdmin))
	mux.Handle("/", makeProxy(rt.WebStore, func(path string) string { return path }))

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

func makeProxy(target string, rewrite func(string) string) http.Handler {
	if !strings.HasPrefix(target, "http://") && !strings.HasPrefix(target, "https://") {
		target = "http://" + target
	}
	u, err := url.Parse(target)
	if err != nil {
		panic(err)
	}
	proxy := httputil.NewSingleHostReverseProxy(u)
	proxy.Transport = &http.Transport{Proxy: nil}
	proxy.Director = func(req *http.Request) {
		req.URL.Scheme = u.Scheme
		req.URL.Host = u.Host
		req.Host = u.Host
		req.URL.Path = rewrite(req.URL.Path)
	}
	return proxy
}

func stripStore(path string) string {
	if path == "/store" {
		return "/"
	}
	return strings.TrimPrefix(path, "/store")
}

func stripAdmin(path string) string {
	if path == "/admin" {
		return "/"
	}
	return strings.TrimPrefix(path, "/admin")
}

func probe(client *http.Client, base string) bool {
	if base == "" {
		return false
	}
	resp, err := client.Get(base + "/health")
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false
	}
	var body struct {
		OK bool `json:"ok"`
	}
	return json.NewDecoder(resp.Body).Decode(&body) == nil && body.OK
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