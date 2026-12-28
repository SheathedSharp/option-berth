package kernel

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/sheathedsharp/option-berth/engine/internal/berth"
	"github.com/sheathedsharp/option-berth/engine/internal/docker"
	"github.com/sheathedsharp/option-berth/engine/internal/paths"
)

// ProtocolVersion is the Berth Kernel IPC/SSE wire protocol version.
const ProtocolVersion = "5.0.0"

// DefaultIdleTimeout shuts the Berth Kernel down cleanly when zero active
// berths and zero event subscribers remain for this duration.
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

// HealthStatus is returned by the kernel `health` RPC.
type HealthStatus struct {
	OK           bool         `json:"ok"`
	PID          int          `json:"pid"`
	Socket       string       `json:"socket"`
	ProxyPort    int          `json:"proxy_port"`
	StartedAt    string       `json:"started_at"`
	ActiveBerths int          `json:"active_berths"`
	Routes       []RouteEntry `json:"routes,omitempty"`
}

type rpcRequest struct {
	Method string          `json:"method"`
	Params json.RawMessage `json:"params,omitempty"`
}

type rpcResponse struct {
	OK     bool   `json:"ok"`
	Result any    `json:"result,omitempty"`
	Error  string `json:"error,omitempty"`
}

// Server is the single-writer, event-driven Berth Kernel serving newline-delimited
// JSON-RPC over a user-only local socket (0600 Unix socket / Windows SDDL pipe)
// plus loopback `*.localhost` reverse proxy and SSE (`/_berth/events`).
type Server struct {
	opts      Options
	lock      *InstanceLock
	ln        net.Listener
	proxy     *Proxy
	hub       *EventHub
	startedAt time.Time

	applyMu    sync.Mutex
	stateMu    sync.RWMutex
	liveStates map[string]berth.BerthState
	lastActive time.Time

	ctx      context.Context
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
		_ = lk.Release()
		return nil, err
	}

	hub := NewEventHub()
	var proxy *Proxy
	if !opts.DisableProxy {
		proxy, err = StartProxy(opts.ProxyPort)
		if err != nil {
			_ = ln.Close()
			cleanupIPC(opts.SocketPath)
			_ = lk.Release()
			return nil, err
		}
		proxy.AttachEventHub(hub)
	}

	ctx, cancel := context.WithCancel(parentCtx)
	s := &Server{
		opts:       opts,
		lock:       lk,
		ln:         ln,
		proxy:      proxy,
		hub:        hub,
		startedAt:  time.Now().UTC(),
		liveStates: map[string]berth.BerthState{},
		lastActive: time.Now(),
		ctx:        ctx,
		cancel:     cancel,
		done:       make(chan struct{}),
	}

	s.syncProxyRoutes()

	go s.acceptLoop()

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

// Done is closed once the kernel IPC listener has exited.
func (s *Server) Done() <-chan struct{} { return s.done }

// Stop gracefully shuts down the IPC listener, proxy, Docker watcher, and releases the lock.
func (s *Server) Stop(ctx context.Context) error {
	if s == nil {
		return nil
	}
	s.stopOnce.Do(func() {
		s.cancel()
		if s.ln != nil {
			_ = s.ln.Close()
		}
		if ctx == nil {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
		}
		if s.proxy != nil {
			_ = s.proxy.Close(ctx)
		}
		cleanupIPC(s.opts.SocketPath)
		_ = s.lock.Release()
	})
	return nil
}

func (s *Server) acceptLoop() {
	defer close(s.done)
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			return
		}
		go s.serveConn(conn)
	}
}

func (s *Server) serveConn(conn net.Conn) {
	defer conn.Close()
	scanner := bufio.NewScanner(conn)
	scanner.Buffer(make([]byte, 0, 16*1024), 4<<20)
	enc := json.NewEncoder(conn)
	enc.SetEscapeHTML(false)

	if !scanner.Scan() {
		return
	}
	var req rpcRequest
	if err := json.Unmarshal(scanner.Bytes(), &req); err != nil {
		_ = enc.Encode(rpcResponse{OK: false, Error: "invalid request JSON: " + err.Error()})
		return
	}
	s.touchActivity()

	if req.Method == "events" {
		s.streamEventsToConn(conn, enc)
		return
	}

	result, err := s.dispatchRPC(s.ctx, req)
	if err != nil {
		_ = enc.Encode(rpcResponse{OK: false, Error: err.Error()})
		return
	}
	_ = enc.Encode(rpcResponse{OK: true, Result: result})
}

func (s *Server) streamEventsToConn(conn net.Conn, enc *json.Encoder) {
	ch := s.hub.Subscribe()
	defer s.hub.Unsubscribe(ch)

	hello := Event{
		Type:      "kernel.connected",
		Timestamp: time.Now().UTC().Format(time.RFC3339),
		Message:   "subscribed to berth kernel event stream",
	}
	if err := enc.Encode(hello); err != nil {
		return
	}
	for {
		select {
		case <-s.ctx.Done():
			return
		case ev, open := <-ch:
			if !open {
				return
			}
			_ = conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
			if err := enc.Encode(ev); err != nil {
				return
			}
		}
	}
}

func (s *Server) dispatchRPC(ctx context.Context, req rpcRequest) (any, error) {
	switch req.Method {
	case "health":
		recs, _ := berth.ListRecords()
		var routes []RouteEntry
		if s.proxy != nil {
			routes = s.proxy.Routes()
		}
		return HealthStatus{
			OK:           true,
			PID:          os.Getpid(),
			Socket:       s.opts.SocketPath,
			ProxyPort:    s.ProxyPort(),
			StartedAt:    s.startedAt.Format(time.RFC3339),
			ActiveBerths: len(recs),
			Routes:       routes,
		}, nil

	case "sense":
		var p berth.SenseRequest
		if len(req.Params) > 0 {
			if err := json.Unmarshal(req.Params, &p); err != nil {
				return nil, err
			}
		}
		if p.ProxyPort <= 0 {
			p.ProxyPort = s.ProxyPort()
		}
		st, err := berth.Sense(ctx, p)
		if err != nil {
			return nil, err
		}
		s.stateMu.Lock()
		s.liveStates[st.Worktree.ID] = st
		s.stateMu.Unlock()
		s.syncProxyRoutes()
		return st, nil

	case "sense_all":
		var p struct {
			BaseDir   string `json:"base_dir"`
			ProxyPort int    `json:"proxy_port"`
		}
		if len(req.Params) > 0 {
			_ = json.Unmarshal(req.Params, &p)
		}
		if p.ProxyPort <= 0 {
			p.ProxyPort = s.ProxyPort()
		}
		return berth.SenseAll(ctx, p.BaseDir, p.ProxyPort)

	case "apply":
		var p berth.ApplyRequest
		if err := json.Unmarshal(req.Params, &p); err != nil {
			return nil, err
		}
		if p.ProxyPort <= 0 {
			p.ProxyPort = s.ProxyPort()
		}
		s.applyMu.Lock()
		receipt, err := berth.Apply(ctx, p)
		if receipt.WorktreeID != "" {
			if p.Action == berth.ActionDown {
				s.stateMu.Lock()
				delete(s.liveStates, receipt.WorktreeID)
				s.stateMu.Unlock()
			} else if st, sErr := berth.Sense(ctx, berth.SenseRequest{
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
		return receipt, nil

	case "verify":
		var p berth.VerifyRequest
		if len(req.Params) > 0 {
			if err := json.Unmarshal(req.Params, &p); err != nil {
				return nil, err
			}
		}
		if p.ProxyPort <= 0 {
			p.ProxyPort = s.ProxyPort()
		}
		return berth.Verify(ctx, p)

	case "protected":
		var p struct {
			ActiveRoot string `json:"active_root"`
		}
		if len(req.Params) > 0 {
			_ = json.Unmarshal(req.Params, &p)
		}
		targets := berth.CollectProtectedTargets(ctx, p.ActiveRoot)
		return map[string]any{"targets": targets}, nil

	case "shutdown":
		go func() {
			time.Sleep(20 * time.Millisecond)
			_ = s.Stop(context.Background())
		}()
		return map[string]any{"ok": true}, nil

	default:
		return nil, fmt.Errorf("unknown kernel RPC method %q", req.Method)
	}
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
