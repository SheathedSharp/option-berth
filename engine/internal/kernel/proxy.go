package kernel

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/sheathedsharp/option-berth/engine/internal/berth"
)

// DefaultProxyPort is the fixed unprivileged loopback port hosting `*.localhost`
// virtual routes (zero sudo, zero /etc/hosts mutations, RFC 6761 compliant).
const DefaultProxyPort = 17000

// RouteEntry maps one virtual `<svc>.<slug>.localhost` (or `<slug>.localhost`)
// host header to a live local target address.
type RouteEntry struct {
	Host       string `json:"host"`
	Target     string `json:"target"`
	WorktreeID string `json:"worktree_id"`
	Slug       string `json:"slug"`
	Node       string `json:"node"`
}

// Proxy is the built-in zero-privilege HTTP & WebSocket reverse proxy for
// `http://<svc>.<wt_slug>.localhost:<port>`.
type Proxy struct {
	mu     sync.RWMutex
	routes map[string]RouteEntry // lowercase host (no port) -> route
	hub    *EventHub
	srv    *http.Server
	ln     net.Listener
	port   int
}

// AttachEventHub exposes real-time SSE events at `http://127.0.0.1:<port>/_berth/events`.
func (p *Proxy) AttachEventHub(hub *EventHub) {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.hub = hub
	p.mu.Unlock()
}

// StartProxy binds 127.0.0.1:<preferredPort> (falling back to an ephemeral
// loopback port if occupied so the kernel never fails to boot).
func StartProxy(preferredPort int) (*Proxy, error) {
	if preferredPort <= 0 {
		if raw := strings.TrimSpace(os.Getenv("BERTH_PROXY_PORT")); raw != "" {
			if parsed, err := strconv.Atoi(raw); err == nil && parsed > 0 && parsed < 65536 {
				preferredPort = parsed
			}
		}
	}
	if preferredPort <= 0 {
		preferredPort = DefaultProxyPort
	}
	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", preferredPort))
	if err != nil {
		// Preferred port busy: fall back cleanly to any free loopback port.
		ln, err = net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			return nil, fmt.Errorf("bind localhost proxy: %w", err)
		}
	}
	tcpAddr, _ := ln.Addr().(*net.TCPAddr)
	p := &Proxy{
		routes: map[string]RouteEntry{},
		ln:     ln,
		port:   tcpAddr.Port,
	}
	p.srv = &http.Server{
		Handler:           p,
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() {
		_ = p.srv.Serve(ln)
	}()
	return p, nil
}

// Port returns the live loopback TCP port bound by this proxy.
func (p *Proxy) Port() int {
	if p == nil {
		return 0
	}
	return p.port
}

// Close shuts down the HTTP proxy cleanly.
func (p *Proxy) Close(ctx context.Context) error {
	if p == nil || p.srv == nil {
		return nil
	}
	return p.srv.Shutdown(ctx)
}

// SetRoutes atomically replaces the virtual host routing table.
func (p *Proxy) SetRoutes(entries []RouteEntry) {
	if p == nil {
		return
	}
	next := make(map[string]RouteEntry, len(entries))
	for _, e := range entries {
		h := normalizeHost(e.Host)
		if h == "" || e.Target == "" {
			continue
		}
		e.Host = h
		next[h] = e
	}
	p.mu.Lock()
	p.routes = next
	p.mu.Unlock()
}

// Routes returns a sorted snapshot of active virtual host routes.
func (p *Proxy) Routes() []RouteEntry {
	if p == nil {
		return nil
	}
	p.mu.RLock()
	out := make([]RouteEntry, 0, len(p.routes))
	for _, r := range p.routes {
		out = append(out, r)
	}
	p.mu.RUnlock()
	sort.Slice(out, func(i, j int) bool { return out[i].Host < out[j].Host })
	return out
}

// BuildRoutesFromRecords derives `<svc>.<slug>.localhost` and default
// `<slug>.localhost` routes from durable berth records plus optional live states.
func BuildRoutesFromRecords(records []berth.BerthRecord, live map[string]berth.BerthState) []RouteEntry {
	var out []RouteEntry
	seen := map[string]bool{}
	add := func(e RouteEntry) {
		h := normalizeHost(e.Host)
		if h == "" || seen[h] {
			return
		}
		seen[h] = true
		e.Host = h
		out = append(out, e)
	}

	// Prefer live BerthState nodes first (exact current container/native/borrowed ports).
	liveWorktrees := map[string]bool{}
	liveIDs := make([]string, 0, len(live))
	for id := range live {
		liveIDs = append(liveIDs, id)
	}
	sort.Strings(liveIDs)
	for _, id := range liveIDs {
		st := live[id]
		if st.Worktree.ID != "" {
			liveWorktrees[st.Worktree.ID] = true
		}
		liveWorktrees[id] = true
		slug := strings.ToLower(strings.TrimSpace(st.Worktree.Slug))
		if slug == "" {
			continue
		}
		var primary *RouteEntry
		bestScore := -1
		for _, n := range st.Nodes {
			if !n.Ready || len(n.Ports) == 0 {
				continue
			}
			udpSet := map[int]bool{}
			for _, up := range n.UDPPorts {
				udpSet[up] = true
			}
			port := firstHTTPPortExcluding(n.Ports, udpSet)
			if port <= 0 {
				continue
			}
			svcSlug := sanitizeHostLabel(n.Name)
			entry := RouteEntry{
				Host:       fmt.Sprintf("%s.%s.localhost", svcSlug, slug),
				Target:     fmt.Sprintf("http://127.0.0.1:%d", port),
				WorktreeID: st.Worktree.ID,
				Slug:       slug,
				Node:       n.Name,
			}
			add(entry)
			score := primaryNodeScore(n.Name, slug, port)
			if primary == nil || score > bestScore || (score == bestScore && n.Name < primary.Node) {
				cp := entry
				primary = &cp
				bestScore = score
			}
		}
		if primary != nil {
			add(RouteEntry{
				Host:       slug + ".localhost",
				Target:     primary.Target,
				WorktreeID: primary.WorktreeID,
				Slug:       slug,
				Node:       primary.Node,
			})
		}
	}

	// Fill any additional active records from disk whose live state was not yet sampled.
	for _, rec := range records {
		if liveWorktrees[rec.WorktreeID] {
			continue
		}
		slug := strings.ToLower(strings.TrimSpace(rec.Slug))
		if slug == "" {
			continue
		}
		var primary *RouteEntry
		bestScore := -1
		svcNames := make([]string, 0, len(rec.PortAllocations))
		for svc := range rec.PortAllocations {
			svcNames = append(svcNames, svc)
		}
		sort.Strings(svcNames)
		for _, svc := range svcNames {
			if rec.NodeModes != nil && rec.NodeModes[svc] == berth.ModeObserve {
				continue
			}
			port := firstHTTPPort(rec.PortAllocations[svc])
			if port <= 0 {
				continue
			}
			svcSlug := sanitizeHostLabel(svc)
			entry := RouteEntry{
				Host:       fmt.Sprintf("%s.%s.localhost", svcSlug, slug),
				Target:     fmt.Sprintf("http://127.0.0.1:%d", port),
				WorktreeID: rec.WorktreeID,
				Slug:       slug,
				Node:       svc,
			}
			add(entry)
			score := primaryNodeScore(svc, slug, port)
			if primary == nil || score > bestScore || (score == bestScore && svc < primary.Node) {
				cp := entry
				primary = &cp
				bestScore = score
			}
		}
		for svc, port := range rec.BorrowedEndpoints {
			if !isHTTPProxyPort(port) {
				continue
			}
			svcSlug := sanitizeHostLabel(svc)
			add(RouteEntry{
				Host:       fmt.Sprintf("%s.%s.localhost", svcSlug, slug),
				Target:     fmt.Sprintf("http://127.0.0.1:%d", port),
				WorktreeID: rec.WorktreeID,
				Slug:       slug,
				Node:       svc,
			})
		}
		if primary != nil {
			add(RouteEntry{
				Host:       slug + ".localhost",
				Target:     primary.Target,
				WorktreeID: primary.WorktreeID,
				Slug:       slug,
				Node:       primary.Node,
			})
		}
	}
	return out
}

func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	host := normalizeHost(r.Host)
	if host == "" || host == "localhost" || host == "127.0.0.1" {
		if r.URL.Path == "/_berth/routes" {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"proxy_port": p.port,
				"routes":     p.Routes(),
			})
			return
		}
		if r.URL.Path == "/_berth/events" {
			p.mu.RLock()
			hub := p.hub
			p.mu.RUnlock()
			if hub != nil {
				hub.ServeSSE(w, r)
				return
			}
		}
	}

	p.mu.RLock()
	entry, ok := p.routes[host]
	p.mu.RUnlock()
	if !ok {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"error":  fmt.Sprintf("no active berth route for host %q", host),
			"routes": p.Routes(),
		})
		return
	}

	targetURL, err := url.Parse(entry.Target)
	if err != nil {
		http.Error(w, "invalid berth target route", http.StatusBadGateway)
		return
	}
	rp := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(targetURL)
			pr.SetXForwarded()
			pr.Out.Host = targetURL.Host
		},
		ErrorHandler: func(rw http.ResponseWriter, _ *http.Request, proxyErr error) {
			rw.Header().Set("Content-Type", "application/json")
			rw.WriteHeader(http.StatusBadGateway)
			_ = json.NewEncoder(rw).Encode(map[string]any{
				"error":  fmt.Sprintf("berth node %s (%s) unreachable: %v", entry.Node, entry.Target, proxyErr),
				"host":   entry.Host,
				"target": entry.Target,
				"berth":  entry.WorktreeID,
			})
		},
	}
	rp.ServeHTTP(w, r)
}

func normalizeHost(h string) string {
	h = strings.ToLower(strings.TrimSpace(h))
	if h == "" {
		return ""
	}
	if hostOnly, _, err := net.SplitHostPort(h); err == nil {
		h = hostOnly
	}
	return strings.TrimSuffix(h, ".")
}

func sanitizeHostLabel(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(strings.TrimSpace(s)) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	out := strings.Trim(b.String(), "-")
	if out == "" {
		return "svc"
	}
	return out
}

func firstHTTPPort(ports []int) int {
	return firstHTTPPortExcluding(ports, nil)
}

func firstHTTPPortExcluding(ports []int, exclude map[int]bool) int {
	for _, p := range ports {
		if exclude != nil && exclude[p] {
			continue
		}
		if isHTTPProxyPort(p) {
			return p
		}
	}
	return 0
}

func isHTTPProxyPort(p int) bool {
	switch p {
	case 5432, 3306, 6379, 27017, 5672, 9092, 11211:
		return false
	default:
		return p > 0
	}
}

func primaryNodeScore(name, slug string, port int) int {
	n := strings.ToLower(strings.TrimSpace(name))
	s := strings.ToLower(strings.TrimSpace(slug))
	score := 0
	switch n {
	case "web", "frontend", "app", "ui", "client", "site", "server", "api", "gateway", "http", "proxy":
		score += 100
	}
	if len(n) >= 3 && s != "" && strings.Contains(s, n) {
		score += 80
	}
	basePort := port
	if basePort >= 10000 && basePort < 40000 {
		basePort = basePort % 10000
	}
	switch basePort {
	case 80, 443, 3000, 3001, 4000, 4321, 5000, 5173, 8000, 8080, 8787:
		score += 20
	}
	return score
}
