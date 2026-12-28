package kernel

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/sheathedsharp/option-berth/engine/internal/berth"
	"github.com/sheathedsharp/option-berth/engine/internal/docker"
	"github.com/sheathedsharp/option-berth/engine/internal/paths"
)

// ProtocolVersion is the Berth Kernel HTTP/SSE/IPC wire protocol version.
const ProtocolVersion = "5.0.0"

// DefaultIdleTimeout shuts the Berth Kernel down cleanly when zero active
// berths and zero SSE subscribers remain for this duration.
const DefaultIdleTimeout = 15 * time.Minute

// Options configures a Berth Kernel Server instance.
type Options struct {
	SocketPath         string
	LockPath           string
	ProxyPort          int
	DisableProxy       bool
	DisableDockerWatch bool
	IdleTimeout        time.Duration // <0 disables idle auto-exit; 0 uses DefaultIdleTimeout
}

// HealthStatus is returned by `GET /v5/health`.
type HealthStatus struct {
	OK           bool         `json:"ok"`
	PID          int          `json:"pid"`
	Socket       string       `json:"socket"`
	ProxyPort    int          `json:"proxy_port"`
	StartedAt    string       `json:"started_at"`
	ActiveBerths int          `json:"active_berths"`
	Routes       []RouteEntry `json:"routes,omitempty"`
}

// Server is the single-writer, event-driven Berth Kernel.
type Server struct {
	opts      Options
	lock      *InstanceLock
	ln        net.Listener
	httpSrv   *http.Server
	proxy     *Proxy
	hub       *EventHub
	startedAt time.Time

	applyMu    sync.Mutex // Serializes mutations so parallel agents never race port/state allocation
	stateMu    sync.RWMutex
	liveStates map[string]berth.BerthState
	lastActive time.Time

	cancel   context.CancelFunc
	done     chan struct{}
	stopOnce sync.Once
}

// Start creates and starts the single-writer Berth Kernel.
func Start(parentCtx context.Context, opts Options) (*Server, error) {
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	if strings.TrimSpace(opts.SocketPath) == "" {
		opts.SocketPath = paths.KernelSocket()
	}
	if strings.TrimSpace(opts.LockPath) == "" {
		opts.LockPath = paths.KernelLock(opts.SocketPath)
	}
	if opts.IdleTimeout == 0 {
		opts.IdleTimeout = DefaultIdleTimeout
	}

	lk, err := acquireLock(opts.LockPath)
	if err != nil {
		return nil, err
	}
	ln, err := listenIPC(opts.SocketPath)
	if err != nil {
		lk.Release()
		return nil, err
	}

	var proxy *Proxy
	if !opts.DisableProxy {
		proxy, err = StartProxy(opts.ProxyPort)
		if err != nil {
			_ = ln.Close()
			cleanupIPC(opts.SocketPath)
			lk.Release()
			return nil, err
		}
	}

	ctx, cancel := context.WithCancel(parentCtx)
	s := &Server{
		opts:       opts,
		lock:       lk,
		ln:         ln,
		proxy:      proxy,
		hub:        NewEventHub(),
		startedAt:  time.Now().UTC(),
		liveStates: map[string]berth.BerthState{},
		lastActive: time.Now(),
		cancel:     cancel,
		done:       make(chan struct{}),
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/v5/health", s.handleHealth)
	mux.HandleFunc("/v5/sense", s.handleSense)
	mux.HandleFunc("/v5/sense-all", s.handleSenseAll)
	mux.HandleFunc("/v5/apply", s.handleApply)
	mux.HandleFunc("/v5/verify", s.handleVerify)
	mux.HandleFunc("/v5/protected", s.handleProtected)
	mux.HandleFunc("/v5/events", s.handleEvents)
	mux.HandleFunc("/v5/shutdown", s.handleShutdown)

	s.httpSrv = &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}

	s.syncProxyRoutes()

	go func() {
		defer close(s.done)
		_ = s.httpSrv.Serve(ln)
	}()

	if !opts.DisableDockerWatch {
		go watchDockerEvents(ctx, s.onDockerEvent)
	}
	if opts.IdleTimeout > 0 {
		go s.idleReaper(ctx, opts.IdleTimeout)
	}

	s.hub.Publish(Event{
		Type:    "kernel.ready",
		Message: fmt.Sprintf("berth kernel listening (proxy=:%d)", s.ProxyPort()),
	})
	return s, nil
}

// SocketPath returns the IPC address this kernel listens on.
func (s *Server) SocketPath() string { return s.opts.SocketPath }

// ProxyPort returns the live loopback port of the `*.localhost` proxy (0 if disabled).
func (s *Server) ProxyPort() int {
	if s.proxy == nil {
		return 0
	}
	return s.proxy.Port()
}

// Done is closed once the kernel HTTP listener has exited.
func (s *Server) Done() <-chan struct{} { return s.done }

// Stop gracefully shuts down the HTTP server, proxy, Docker watcher, and releases the lock.
func (s *Server) Stop(ctx context.Context) error {
	if s == nil {
		return nil
	}
	s.stopOnce.Do(func() {
		s.cancel()
		if ctx == nil {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
		}
		if s.httpSrv != nil {
			_ = s.httpSrv.Shutdown(ctx)
		}
		if s.proxy != nil {
			_ = s.proxy.Close(ctx)
		}
		cleanupIPC(s.opts.SocketPath)
		s.lock.Release()
	})
	return nil
}

func (s *Server) touchActivity() {
	s.stateMu.Lock()
	s.lastActive = time.Now()
	s.stateMu.Unlock()
}

func (s *Server) syncProxyRoutes() {
	if s.proxy == nil {
		return
	}
	recs, _ := berth.ListRecords()
	s.stateMu.RLock()
	liveCopy := make(map[string]berth.BerthState, len(s.liveStates))
	for k, v := range s.liveStates {
		liveCopy[k] = v
	}
	s.stateMu.RUnlock()
	s.proxy.SetRoutes(BuildRoutesFromRecords(recs, liveCopy))
}

func (s *Server) onDockerEvent(ev docker.EngineEvent) {
	s.syncProxyRoutes()
	s.hub.Publish(Event{
		Type:    "container.event",
		Node:    ev.ComposeService,
		Action:  ev.Action,
		Message: fmt.Sprintf("container %s %s", ev.ContainerName, ev.Action),
		Payload: ev,
	})
}

func (s *Server) idleReaper(ctx context.Context, idleLimit time.Duration) {
	interval := idleLimit / 3
	if interval < 100*time.Millisecond {
		interval = 100 * time.Millisecond
	}
	if interval > 30*time.Second {
		interval = 30 * time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if s.hub.SubscriberCount() > 0 {
				s.touchActivity()
				continue
			}
			recs, _ := berth.ListRecords()
			if len(recs) > 0 {
				continue
			}
			s.stateMu.RLock()
			idle := time.Since(s.lastActive)
			s.stateMu.RUnlock()
			if idle >= idleLimit {
				go func() { _ = s.Stop(context.Background()) }()
				return
			}
		}
	}
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	s.touchActivity()
	recs, _ := berth.ListRecords()
	var routes []RouteEntry
	if s.proxy != nil {
		routes = s.proxy.Routes()
	}
	writeJSON(w, http.StatusOK, HealthStatus{
		OK:           true,
		PID:          os.Getpid(),
		Socket:       s.opts.SocketPath,
		ProxyPort:    s.ProxyPort(),
		StartedAt:    s.startedAt.Format(time.RFC3339),
		ActiveBerths: len(recs),
		Routes:       routes,
	})
}

func (s *Server) handleSense(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	s.touchActivity()
	var req berth.SenseRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, err)
		return
	}
	if req.ProxyPort <= 0 {
		req.ProxyPort = s.ProxyPort()
	}
	st, err := berth.Sense(r.Context(), req)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err)
		return
	}
	s.stateMu.Lock()
	s.liveStates[st.Worktree.ID] = st
	s.stateMu.Unlock()
	s.syncProxyRoutes()
	writeJSON(w, http.StatusOK, st)
}

func (s *Server) handleSenseAll(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	s.touchActivity()
	var req struct {
		BaseDir   string `json:"base_dir"`
		ProxyPort int    `json:"proxy_port"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	if req.ProxyPort <= 0 {
		req.ProxyPort = s.ProxyPort()
	}
	res, err := berth.SenseAll(r.Context(), req.BaseDir, req.ProxyPort)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleApply(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	s.touchActivity()
	var req berth.ApplyRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, err)
		return
	}
	if req.ProxyPort <= 0 {
		req.ProxyPort = s.ProxyPort()
	}

	s.applyMu.Lock()
	receipt, err := berth.Apply(r.Context(), req)
	if receipt.WorktreeID != "" {
		if req.Action == berth.ActionDown {
			s.stateMu.Lock()
			delete(s.liveStates, receipt.WorktreeID)
			s.stateMu.Unlock()
		} else if st, sErr := berth.Sense(r.Context(), berth.SenseRequest{
			WorktreeRoot: receipt.Root,
			ProxyPort:    s.ProxyPort(),
		}); sErr == nil {
			s.stateMu.Lock()
			s.liveStates[st.Worktree.ID] = st
			s.stateMu.Unlock()
		}
	}
	s.syncProxyRoutes()
	s.applyMu.Unlock()

	s.hub.Publish(Event{
		Type:       "berth.applied",
		WorktreeID: receipt.WorktreeID,
		Slug:       receipt.Slug,
		Action:     string(receipt.Action),
		Health:     string(receipt.Health),
		Payload:    receipt,
	})

	if err != nil && receipt.Error == "" {
		receipt.Error = err.Error()
	}
	writeJSON(w, http.StatusOK, receipt)
}

func (s *Server) handleVerify(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	s.touchActivity()
	var req berth.VerifyRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, err)
		return
	}
	if req.ProxyPort <= 0 {
		req.ProxyPort = s.ProxyPort()
	}
	receipt, err := berth.Verify(r.Context(), req)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, receipt)
}

func (s *Server) handleProtected(w http.ResponseWriter, r *http.Request) {
	s.touchActivity()
	activeRoot := r.URL.Query().Get("active_root")
	targets := berth.CollectProtectedTargets(r.Context(), activeRoot)
	writeJSON(w, http.StatusOK, map[string]any{"targets": targets})
}

func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request) {
	s.touchActivity()
	s.hub.ServeSSE(w, r)
}

func (s *Server) handleShutdown(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	go func() {
		time.Sleep(20 * time.Millisecond)
		_ = s.Stop(context.Background())
	}()
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeJSONError(w http.ResponseWriter, code int, err error) {
	if err == nil {
		err = errors.New("unknown error")
	}
	writeJSON(w, code, map[string]any{"ok": false, "error": err.Error()})
}
