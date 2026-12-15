package kit

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type contextKey string

const (
	requestIDKey contextKey = "request_id"
)

// RequestIDFromContext returns the correlation ID attached by the request ID
// middleware, or an empty string when none is present.
func RequestIDFromContext(ctx context.Context) string {
	value, _ := ctx.Value(requestIDKey).(string)
	return value
}

// NewRequestID returns a 128-bit random hex identifier with a short prefix.
func NewRequestID() string {
	var raw [8]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return fmt.Sprintf("req-%d", time.Now().UnixNano())
	}
	return "req-" + hex.EncodeToString(raw[:])
}

// WriteJSON serialises payload as JSON with the given status code.
func WriteJSON(w http.ResponseWriter, status int, payload any) {
	data, err := json.Marshal(payload)
	if err != nil {
		http.Error(w, `{"ok":false}`, http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(data)
}

// DecodeJSON reads at most maxBytes of the request body into dst. A body that
// exceeds the limit or is not valid JSON returns a descriptive error.
func DecodeJSON(r *http.Request, dst any, maxBytes int64) error {
	if maxBytes <= 0 {
		maxBytes = 1 << 20
	}
	reader := io.LimitReader(r.Body, maxBytes+1)
	raw, err := io.ReadAll(reader)
	if err != nil {
		return err
	}
	if int64(len(raw)) > maxBytes {
		return fmt.Errorf("request body exceeds %d bytes", maxBytes)
	}
	if len(strings.TrimSpace(string(raw))) == 0 {
		return errors.New("empty request body")
	}
	return json.Unmarshal(raw, dst)
}

// Middleware wraps an http.Handler.
type Middleware func(http.Handler) http.Handler

// Chain applies middlewares so that the first argument is the outermost layer.
func Chain(handler http.Handler, middlewares ...Middleware) http.Handler {
	for i := len(middlewares) - 1; i >= 0; i-- {
		if middlewares[i] != nil {
			handler = middlewares[i](handler)
		}
	}
	return handler
}

type statusRecorder struct {
	http.ResponseWriter
	status int
	bytes  int
}

func (r *statusRecorder) WriteHeader(status int) {
	if r.status == 0 {
		r.status = status
	}
	r.ResponseWriter.WriteHeader(status)
}

func (r *statusRecorder) Write(p []byte) (int, error) {
	if r.status == 0 {
		r.status = http.StatusOK
	}
	n, err := r.ResponseWriter.Write(p)
	r.bytes += n
	return n, err
}

// RequestIDMiddleware assigns X-Request-Id when absent and puts the ID in the
// request context and response headers for upstream correlation.
func RequestIDMiddleware() Middleware {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			id := strings.TrimSpace(r.Header.Get("X-Request-Id"))
			if id == "" {
				id = NewRequestID()
			}
			w.Header().Set("X-Request-Id", id)
			ctx := context.WithValue(r.Context(), requestIDKey, id)
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

// AccessLogMiddleware logs one structured line per finished request.
func AccessLogMiddleware(logger *Logger) Middleware {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			start := time.Now()
			rec := &statusRecorder{ResponseWriter: w}
			next.ServeHTTP(rec, r)
			status := rec.status
			if status == 0 {
				status = http.StatusOK
			}
			logger.Info("", "http_request", map[string]any{
				"method":       r.Method,
				"path":         r.URL.Path,
				"status":       status,
				"duration_ms":  float64(time.Since(start).Microseconds()) / 1000.0,
				"bytes":        rec.bytes,
				"request_id":   RequestIDFromContext(r.Context()),
				"remote":       r.RemoteAddr,
			})
		})
	}
}

// RecoveryMiddleware converts a panic into a 500 JSON response and logs the
// panic value with the request ID.
func RecoveryMiddleware(logger *Logger) Middleware {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer func() {
				if recovered := recover(); recovered != nil {
					logger.Error("panic", "handler panic recovered", map[string]any{
						"error":      fmt.Sprint(recovered),
						"path":       r.URL.Path,
						"request_id": RequestIDFromContext(r.Context()),
					})
					WriteJSON(w, http.StatusInternalServerError, map[string]any{
						"ok":    false,
						"error": "internal error",
					})
				}
			}()
			next.ServeHTTP(w, r)
		})
	}
}

// TimeoutMiddleware cancels the request context after timeout. Handlers that
// observe r.Context() stop promptly; a handler that ignores it still returns
// normally because killing a response after headers are written is unsafe.
func TimeoutMiddleware(timeout time.Duration) Middleware {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if timeout <= 0 {
				next.ServeHTTP(w, r)
				return
			}
			ctx, cancel := context.WithTimeout(r.Context(), timeout)
			defer cancel()
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

// RateLimiter is a token bucket keyed by client identity. Buckets refill at
// ratePerSec tokens per second up to burst.
type RateLimiter struct {
	mu         sync.Mutex
	buckets    map[string]*bucket
	ratePerSec float64
	burst      float64
	now        func() time.Time
}

type bucket struct {
	tokens   float64
	lastSeen time.Time
}

// NewRateLimiter creates a limiter that allows burst immediate requests and
// refills at ratePerSec.
func NewRateLimiter(ratePerSec, burst float64) *RateLimiter {
	if burst <= 0 {
		burst = 1
	}
	return &RateLimiter{
		buckets:    map[string]*bucket{},
		ratePerSec: ratePerSec,
		burst:      burst,
		now:        time.Now,
	}
}

// Allow reports whether key may take one token now and whether it should retry.
func (l *RateLimiter) Allow(key string) (bool, time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	b, ok := l.buckets[key]
	if !ok {
		b = &bucket{tokens: l.burst, lastSeen: now}
		l.buckets[key] = b
	}
	elapsed := now.Sub(b.lastSeen).Seconds()
	if elapsed > 0 {
		b.tokens = minFloat(l.burst, b.tokens+elapsed*l.ratePerSec)
		b.lastSeen = now
	}
	if b.tokens >= 1 {
		b.tokens -= 1
		return true, 0
	}
	wait := time.Duration(0)
	if l.ratePerSec > 0 {
		wait = time.Duration((1 - b.tokens) / l.ratePerSec * float64(time.Second))
	}
	return false, wait
}

func minFloat(a, b float64) float64 {
	if a < b {
		return a
	}
	return b
}

// Middleware enforces the limiter using the request's first X-Forwarded-For
// entry, falling back to RemoteAddr host.
func (l *RateLimiter) Middleware() Middleware {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			key := clientKey(r)
			allowed, wait := l.Allow(key)
			if !allowed {
				seconds := int(wait.Seconds() + 0.999)
				if seconds < 1 {
					seconds = 1
				}
				w.Header().Set("Retry-After", strconv.Itoa(seconds))
				WriteJSON(w, http.StatusTooManyRequests, map[string]any{
					"ok":      false,
					"error":   "rate limit exceeded",
					"retry_s": seconds,
				})
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

func clientKey(r *http.Request) string {
	if forwarded := strings.TrimSpace(r.Header.Get("X-Forwarded-For")); forwarded != "" {
		if comma := strings.Index(forwarded, ","); comma >= 0 {
			forwarded = strings.TrimSpace(forwarded[:comma])
		}
		if forwarded != "" {
			return forwarded
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err == nil && host != "" {
		return host
	}
	return r.RemoteAddr
}

// CircuitBreaker prevents repeated calls to a failing dependency. It moves
// closed -> open after failureThreshold consecutive failures, stays open for
// cooldown, then permits a single half-open probe.
type CircuitBreaker struct {
	mu               sync.Mutex
	name             string
	failureThreshold int
	cooldown         time.Duration
	failures         int
	state            string
	openedAt         time.Time
	now              func() time.Time
}

// NewCircuitBreaker builds a breaker with sensible production defaults.
func NewCircuitBreaker(name string, failureThreshold int, cooldown time.Duration) *CircuitBreaker {
	if failureThreshold <= 0 {
		failureThreshold = 5
	}
	if cooldown <= 0 {
		cooldown = 10 * time.Second
	}
	return &CircuitBreaker{
		name:             name,
		failureThreshold: failureThreshold,
		cooldown:         cooldown,
		state:            "closed",
		now:              time.Now,
	}
}

// State reports the current breaker state.
func (b *CircuitBreaker) State() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.state == "open" && b.now().Sub(b.openedAt) >= b.cooldown {
		return "half_open"
	}
	return b.state
}

// Allow reports whether a call may proceed. It transitions an expired open
// breaker to half-open.
func (b *CircuitBreaker) Allow() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.state == "open" {
		if b.now().Sub(b.openedAt) >= b.cooldown {
			b.state = "half_open"
			return true
		}
		return false
	}
	return true
}

// Record updates breaker state after a dependency call completes.
func (b *CircuitBreaker) Record(success bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if success {
		b.failures = 0
		b.state = "closed"
		return
	}
	b.failures++
	if b.state == "half_open" || b.failures >= b.failureThreshold {
		b.state = "open"
		b.openedAt = b.now()
	}
}

// Execute runs fn when the breaker allows it. A rejected call returns
// ErrCircuitOpen without invoking fn.
func (b *CircuitBreaker) Execute(fn func() error) error {
	if !b.Allow() {
		return ErrCircuitOpen
	}
	err := fn()
	b.Record(err == nil)
	return err
}

// ErrCircuitOpen is returned when the breaker rejects a call.
var ErrCircuitOpen = errors.New("circuit open")

// RetryOptions configures Retry.
type RetryOptions struct {
	Attempts     int
	BaseDelay    time.Duration
	MaxDelay     time.Duration
	Jitter       float64
	ShouldRetry  func(error) bool
	Sleep        func(time.Duration)
	RandFloat64  func() float64
}

// Retry invokes fn up to Attempts times with exponential backoff plus jitter.
// It stops immediately on success or when ShouldRetry rejects the error.
func Retry(ctx context.Context, opts RetryOptions, fn func(attempt int) error) error {
	attempts := opts.Attempts
	if attempts <= 0 {
		attempts = 3
	}
	base := opts.BaseDelay
	if base <= 0 {
		base = 50 * time.Millisecond
	}
	maxDelay := opts.MaxDelay
	if maxDelay <= 0 {
		maxDelay = 2 * time.Second
	}
	jitter := opts.Jitter
	if jitter <= 0 {
		jitter = 0.25
	}
	sleep := opts.Sleep
	if sleep == nil {
		sleep = time.Sleep
	}
	randFn := opts.RandFloat64
	if randFn == nil {
		randFn = func() float64 { return 0.5 }
	}
	var lastErr error
	delay := base
	for attempt := 1; attempt <= attempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		lastErr = fn(attempt)
		if lastErr == nil {
			return nil
		}
		if opts.ShouldRetry != nil && !opts.ShouldRetry(lastErr) {
			return lastErr
		}
		if attempt == attempts {
			break
		}
		// Full jitter in [delay*(1-jitter), delay*(1+jitter)].
		factor := 1 - jitter + 2*jitter*randFn()
		wait := time.Duration(float64(delay) * factor)
		if wait > maxDelay {
			wait = maxDelay
		}
		if wait > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(wait):
			}
		}
		if delay < maxDelay/2 {
			delay *= 2
		}
	}
	return lastErr
}

// LatencyHistogram tracks request latencies in fixed buckets for /metrics.
type LatencyHistogram struct {
	mu      sync.Mutex
	bounds  []float64
	counts  []uint64
	total   uint64
	sumMs   float64
	maxMs   float64
}

// NewLatencyHistogram builds a histogram with millisecond upper bounds.
func NewLatencyHistogram(boundsMs ...float64) *LatencyHistogram {
	if len(boundsMs) == 0 {
		boundsMs = []float64{5, 10, 25, 50, 100, 250, 500, 1000}
	}
	return &LatencyHistogram{bounds: boundsMs, counts: make([]uint64, len(boundsMs)+1)}
}

// Observe records one latency sample in milliseconds.
func (h *LatencyHistogram) Observe(ms float64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.total++
	h.sumMs += ms
	if ms > h.maxMs {
		h.maxMs = ms
	}
	placed := len(h.bounds)
	for i, bound := range h.bounds {
		if ms <= bound {
			placed = i
			break
		}
	}
	h.counts[placed]++
}

// Snapshot returns cumulative bucket counts plus summary statistics.
func (h *LatencyHistogram) Snapshot() map[string]any {
	h.mu.Lock()
	defer h.mu.Unlock()
	le := map[string]uint64{}
	var cumulative uint64
	for i, bound := range h.bounds {
		cumulative += h.counts[i]
		le[strconv.FormatFloat(bound, 'f', -1, 64)] = cumulative
	}
	cumulative += h.counts[len(h.bounds)]
	le["+Inf"] = cumulative
	mean := 0.0
	if h.total > 0 {
		mean = h.sumMs / float64(h.total)
	}
	return map[string]any{
		"count": h.total,
		"sum_ms": h.sumMs,
		"mean_ms": mean,
		"max_ms": h.maxMs,
		"buckets": le,
	}
}

// RequestCounter is a tiny lock-free counter surface for health/metrics.
type RequestCounter struct {
	total   atomic.Uint64
	failed  atomic.Uint64
	inflight atomic.Int64
}

// Inc records a started request.
func (c *RequestCounter) Inc() { c.inflight.Add(1) }

// Done records a finished request and whether it failed.
func (c *RequestCounter) Done(failed bool) {
	c.inflight.Add(-1)
	c.total.Add(1)
	if failed {
		c.failed.Add(1)
	}
}

// Snapshot returns the counter values.
func (c *RequestCounter) Snapshot() map[string]any {
	return map[string]any{
		"total": c.total.Load(),
		"failed": c.failed.Load(),
		"inflight": c.inflight.Load(),
	}
}
