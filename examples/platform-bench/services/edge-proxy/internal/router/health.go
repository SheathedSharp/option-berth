package router

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"time"
)

// ProbeFunc checks one upstream base URL and returns whether it is healthy.
type ProbeFunc func(ctx context.Context, baseURL string) bool

// HealthState is the cached probe outcome for one upstream.
type HealthState struct {
	OK        bool    `json:"ok"`
	CheckedAt string  `json:"checked_at"`
	LatencyMs float64 `json:"latency_ms"`
	Error     string  `json:"error,omitempty"`
}

// HealthTracker caches upstream health probe results for a TTL window and
// probes all targets concurrently.
type HealthTracker struct {
	mu      sync.Mutex
	targets Targets
	probe   ProbeFunc
	ttl     time.Duration
	cache   map[Target]HealthState
	now     func() time.Time
}

// NewHealthTracker builds a tracker. When probe is nil an HTTP /health probe
// expecting 200 with {"ok":true} is used.
func NewHealthTracker(targets Targets, ttl time.Duration, probe ProbeFunc) *HealthTracker {
	if ttl <= 0 {
		ttl = 250 * time.Millisecond
	}
	if probe == nil {
		probe = HTTPHealthProbe(nil)
	}
	return &HealthTracker{targets: targets, probe: probe, ttl: ttl, cache: map[Target]HealthState{}, now: time.Now}
}

// HTTPHealthProbe returns a probe that performs GET <base>/health and requires
// HTTP 200 with a JSON body whose ok field is true.
func HTTPHealthProbe(client *http.Client) ProbeFunc {
	if client == nil {
		client = &http.Client{Timeout: 1500 * time.Millisecond, Transport: &http.Transport{Proxy: nil}}
	}
	return func(ctx context.Context, baseURL string) bool {
		if strings.TrimSpace(baseURL) == "" {
			return false
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(baseURL, "/")+"/health", nil)
		if err != nil {
			return false
		}
		resp, err := client.Do(req)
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
		if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
			return false
		}
		return body.OK
	}
}

// CheckTarget probes one target, using the cached state while fresh.
func (h *HealthTracker) CheckTarget(ctx context.Context, target Target) HealthState {
	now := h.now()
	h.mu.Lock()
	cached, ok := h.cache[target]
	h.mu.Unlock()
	if ok && now.Sub(parseCheckedAt(cached.CheckedAt)) < h.ttl {
		return cached
	}
	base := h.targets[target]
	start := time.Now()
	timeoutCtx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel()
	healthy := h.probe(timeoutCtx, base)
	state := HealthState{
		OK: healthy, CheckedAt: now.UTC().Format(time.RFC3339Nano),
		LatencyMs: float64(time.Since(start).Microseconds()) / 1000.0,
	}
	if !healthy {
		state.Error = "unhealthy"
	}
	h.mu.Lock()
	h.cache[target] = state
	h.mu.Unlock()
	return state
}

// CheckAll probes every configured upstream concurrently and returns the map
// consumed by /health.
func (h *HealthTracker) CheckAll(ctx context.Context) map[Target]HealthState {
	targetList := []Target{TargetBFFStore, TargetBFFAdmin, TargetWebStore, TargetWebAdmin}
	results := make([]HealthState, len(targetList))
	var wg sync.WaitGroup
	for i, target := range targetList {
		wg.Add(1)
		go func(index int, name Target) {
			defer wg.Done()
			results[index] = h.CheckTarget(ctx, name)
		}(i, target)
	}
	wg.Wait()
	out := make(map[Target]HealthState, len(targetList))
	for i, target := range targetList {
		out[target] = results[i]
	}
	return out
}

// Deps returns the boolean dependency map used by GET /health.
func (h *HealthTracker) Deps(ctx context.Context) map[string]bool {
	states := h.CheckAll(ctx)
	deps := map[string]bool{}
	for target, state := range states {
		deps[string(target)] = state.OK
	}
	return deps
}

// Snapshot returns cached states without probing.
func (h *HealthTracker) Snapshot() map[string]HealthState {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make(map[string]HealthState, len(h.cache))
	for target, state := range h.cache {
		out[string(target)] = state
	}
	return out
}

// Invalidate clears cached probe results.
func (h *HealthTracker) Invalidate() {
	h.mu.Lock()
	h.cache = map[Target]HealthState{}
	h.mu.Unlock()
}

func parseCheckedAt(raw string) time.Time {
	parsed, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		return time.Time{}
	}
	return parsed
}
