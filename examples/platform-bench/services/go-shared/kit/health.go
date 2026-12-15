package kit

import (
	"context"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"
)

// Probe is a single dependency check registered with a Registry.
type Probe struct {
	Name     string
	Check    func(ctx context.Context) error
	Optional bool
	Timeout  time.Duration
}

type probeResult struct {
	ok       bool
	detail   string
	checked  time.Time
}

// Registry runs named dependency probes with per-probe timeouts and a small
// cache window so health bursts do not fan out to every dependency.
type Registry struct {
	mu      sync.Mutex
	probes  []Probe
	cache   map[string]probeResult
	ttl     time.Duration
	now     func() time.Time
}

// NewRegistry returns an empty probe registry with a cache TTL.
func NewRegistry(ttl time.Duration) *Registry {
	if ttl <= 0 {
		ttl = 250 * time.Millisecond
	}
	return &Registry{cache: map[string]probeResult{}, ttl: ttl, now: time.Now}
}

// Register adds a probe. Later registrations with the same name replace the
// earlier one, which keeps test setup deterministic.
func (r *Registry) Register(probe Probe) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i, existing := range r.probes {
		if existing.Name == probe.Name {
			r.probes[i] = probe
			delete(r.cache, probe.Name)
			return
		}
	}
	r.probes = append(r.probes, probe)
	delete(r.cache, probe.Name)
}

// Report holds probe results in sorted dependency order.
type Report struct {
	OK    bool              `json:"ok"`
	Deps  map[string]string `json:"deps"`
	Failing []string        `json:"failing,omitempty"`
	CheckedAt string        `json:"checked_at"`
}

// Check runs every registered probe and returns a Report. Optional probes are
// reported but never flip the overall OK flag.
func (r *Registry) Check(ctx context.Context) Report {
	r.mu.Lock()
	probes := append([]Probe(nil), r.probes...)
	r.mu.Unlock()
	report := Report{OK: true, Deps: map[string]string{}, CheckedAt: r.now().UTC().Format(time.RFC3339Nano)}
	for _, probe := range probes {
		result := r.runProbe(ctx, probe)
		if result.ok {
			report.Deps[probe.Name] = "ok"
		} else {
			detail := result.detail
			if detail == "" {
				detail = "unavailable"
			}
			report.Deps[probe.Name] = detail
			if !probe.Optional {
				report.OK = false
				report.Failing = append(report.Failing, probe.Name)
			}
		}
	}
	sort.Strings(report.Failing)
	return report
}

func (r *Registry) runProbe(ctx context.Context, probe Probe) probeResult {
	r.mu.Lock()
	cached, ok := r.cache[probe.Name]
	r.mu.Unlock()
	now := r.now()
	if ok && now.Sub(cached.checked) < r.ttl {
		return cached
	}
	timeout := probe.Timeout
	if timeout <= 0 {
		timeout = 1500 * time.Millisecond
	}
	probeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	result := probeResult{ok: true, checked: now}
	if probe.Check != nil {
		done := make(chan error, 1)
		go func() { done <- probe.Check(probeCtx) }()
		select {
		case err := <-done:
			if err != nil {
				result.ok = false
				result.detail = err.Error()
			}
		case <-probeCtx.Done():
			result.ok = false
			result.detail = "timeout"
		}
	}
	r.mu.Lock()
	r.cache[probe.Name] = result
	r.mu.Unlock()
	return result
}

// ResetCache drops cached probe results, used before critical status reads.
func (r *Registry) ResetCache() {
	r.mu.Lock()
	r.cache = map[string]probeResult{}
	r.mu.Unlock()
}

// HealthHandler serves GET /health using the registry and adds extra fields
// such as service name, contract version and per-service metadata.
type HealthHandler struct {
	Service string
	Registry *Registry
	Extra map[string]any
}

// ServeHTTP answers health checks. Only GET/HEAD are accepted.
func (h *HealthHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		WriteJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false})
		return
	}
	report := h.Registry.Check(r.Context())
	payload := map[string]any{
		"ok":              report.OK,
		"service":         h.Service,
		"deps":            report.Deps,
		"checked_at":      report.CheckedAt,
	}
	if len(report.Failing) > 0 {
		payload["failing"] = report.Failing
	}
	for key, value := range h.Extra {
		payload[key] = value
	}
	status := http.StatusOK
	if !report.OK {
		status = http.StatusServiceUnavailable
	}
	WriteJSON(w, status, payload)
}

// ProbeError is a helper that formats a dependency failure detail compactly
// and trims noisy transport wrapping.
type ProbeError struct {
	Dependency string
	Cause      string
}

func (e *ProbeError) Error() string {
	if e.Cause == "" {
		return e.Dependency + " unavailable"
	}
	if strings.Contains(e.Cause, e.Dependency) {
		return e.Cause
	}
	return e.Dependency + ": " + e.Cause
}

// NewProbeError constructs a ProbeError.
func NewProbeError(dep, cause string) error {
	return &ProbeError{Dependency: dep, Cause: cause}
}
