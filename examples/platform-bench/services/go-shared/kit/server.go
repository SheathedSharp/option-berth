package kit

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"
)

// ServerOptions configures RunHTTP.
type ServerOptions struct {
	Service     string
	Root        string
	Port        int
	Handler     http.Handler
	Metadata    map[string]any
	Shutdown    time.Duration
	ReadTimeout time.Duration
	Chatter     bool
	Logger      *Logger
}

// RunHTTP binds the listener, records the live registry file, starts optional
// operational chatter and serves until SIGINT/SIGTERM, then shuts down
// gracefully and removes the live file. It returns the process exit code.
func RunHTTP(opts ServerOptions) int {
	logger := opts.Logger
	if logger == nil {
		logger = NewLogger(opts.Service)
	}
	if opts.Shutdown <= 0 {
		opts.Shutdown = 3 * time.Second
	}
	if opts.ReadTimeout <= 0 {
		opts.ReadTimeout = 5 * time.Second
	}
	addr := fmt.Sprintf("127.0.0.1:%d", opts.Port)
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	chatterStop := make(chan struct{})
	if opts.Chatter {
		StartOperationalChatter(ChatterConfig{
			Service: opts.Service,
			Logger:  logger,
			Stop:    chatterStop,
		})
	}

	ln, err := net.Listen("tcp", addr)
	if err != nil {
		logger.Error("bind_failed", "listen failed", map[string]any{"error": err.Error(), "addr": addr})
		close(chatterStop)
		return 1
	}
	server := &http.Server{
		Addr:              addr,
		Handler:           opts.Handler,
		ReadHeaderTimeout: opts.ReadTimeout,
	}
	if err := WriteLive(opts.Root, opts.Service, opts.Port, opts.Metadata); err != nil {
		logger.Warn("live_write_failed", "could not write live registry file", map[string]any{"error": err.Error()})
	}
	logger.Info("", "listening", map[string]any{"port": opts.Port, "host": "127.0.0.1"})

	go func() {
		<-ctx.Done()
		close(chatterStop)
		shutdownCtx, cancel := context.WithTimeout(context.Background(), opts.Shutdown)
		defer cancel()
		RemoveLive(opts.Root, opts.Service)
		_ = server.Shutdown(shutdownCtx)
	}()

	err = server.Serve(ln)
	if err != nil && !errors.Is(err, http.ErrServerClosed) {
		RemoveLive(opts.Root, opts.Service)
		logger.Error("", "server stopped with error", map[string]any{"error": err.Error()})
		return 1
	}
	logger.Info("", "stopped", nil)
	return 0
}

// StartChatter launches operational chatter bound to ctx and returns a stop
// function. It is a convenience for services built around their own server.
func StartChatter(ctx context.Context, logger *Logger) func() {
	if logger == nil {
		return func() {}
	}
	stop := make(chan struct{})
	StartOperationalChatter(ChatterConfig{Service: logger.service, Logger: logger, Stop: stop})
	return func() {
		select {
		case <-stop:
		default:
			close(stop)
		}
	}
}

// ExitCodeForConfigError maps startup validation errors onto the benchmark's
// convention: 2 for configuration/policy errors, 1 for runtime errors.
func ExitCodeForConfigError(err error) int {
	if err == nil {
		return 0
	}
	return 2
}

// SignalContext exposes a context cancelled on SIGINT/SIGTERM for custom
// servers that do not use RunHTTP.
func SignalContext() (context.Context, context.CancelFunc) {
	return signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
}

// MustGetenv returns the environment variable or exits with code 2 after
// logging a structured error.
func MustGetenv(service, name string) string {
	value := Env(name, "")
	if value == "" {
		LogEvent(service, "ERROR", "missing_env", name+" is required", map[string]any{"env": name})
		os.Exit(2)
	}
	return value
}
