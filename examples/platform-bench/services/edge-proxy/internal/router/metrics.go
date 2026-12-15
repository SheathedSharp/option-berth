package router

import (
	"sync"
	"time"
)

// UpstreamMetrics tracks request outcomes for one upstream target.
type UpstreamMetrics struct {
	Requests      int64            `json:"requests"`
	Errors        int64            `json:"errors"`
	Retries       int64            `json:"retries"`
	BreakerRejects int64           `json:"breaker_rejects"`
	StatusClasses map[string]int64 `json:"status_classes"`
	LatencyMs     float64          `json:"latency_ms"`
}

// ProxyMetrics aggregates per-upstream counters and latency histograms.
type ProxyMetrics struct {
	mu       sync.Mutex
	started  time.Time
	upstream map[Target]*UpstreamMetrics
	latency  map[Target][]float64
}

// NewProxyMetrics creates an empty metrics registry.
func NewProxyMetrics() *ProxyMetrics {
	return &ProxyMetrics{
		started:  time.Now(),
		upstream: map[Target]*UpstreamMetrics{},
		latency:  map[Target][]float64{},
	}
}

func (m *ProxyMetrics) ensure(target Target) *UpstreamMetrics {
	entry, ok := m.upstream[target]
	if !ok {
		entry = &UpstreamMetrics{StatusClasses: map[string]int64{}}
		m.upstream[target] = entry
	}
	return entry
}

// ObserveRequest records one finished forward attempt.
func (m *ProxyMetrics) ObserveRequest(target Target, status int, duration time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	entry := m.ensure(target)
	entry.Requests++
	entry.LatencyMs += float64(duration.Microseconds()) / 1000.0
	if status >= 500 || status == 0 {
		entry.Errors++
	}
	class := statusClass(status)
	entry.StatusClasses[class]++
	samples := m.latency[target]
	samples = append(samples, float64(duration.Microseconds())/1000.0)
	if len(samples) > 200 {
		samples = samples[len(samples)-200:]
	}
	m.latency[target] = samples
}

// ObserveRetry records one retry attempt.
func (m *ProxyMetrics) ObserveRetry(target Target) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ensure(target).Retries++
}

// ObserveBreakerReject records one request rejected by an open breaker.
func (m *ProxyMetrics) ObserveBreakerReject(target Target) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ensure(target).BreakerRejects++
}

func statusClass(status int) string {
	switch {
	case status == 0:
		return "error"
	case status < 200:
		return "1xx"
	case status < 300:
		return "2xx"
	case status < 400:
		return "3xx"
	case status < 500:
		return "4xx"
	default:
		return "5xx"
	}
}

// Snapshot returns a copy of all counters with percentile summaries.
func (m *ProxyMetrics) Snapshot() map[string]any {
	m.mu.Lock()
	defer m.mu.Unlock()
	upstreams := map[string]any{}
	for target, entry := range m.upstream {
		copied := *entry
		copied.StatusClasses = map[string]int64{}
		for key, value := range entry.StatusClasses {
			copied.StatusClasses[key] = value
		}
		var p50, p95 float64
		samples := append([]float64(nil), m.latency[target]...)
		if len(samples) > 0 {
			sortFloats(samples)
			p50 = samples[(len(samples)-1)*50/100]
			p95 = samples[(len(samples)-1)*95/100]
		}
		upstreams[string(target)] = map[string]any{
			"metrics":    copied,
			"latency_p50_ms": p50,
			"latency_p95_ms": p95,
			"samples":    len(samples),
		}
	}
	return map[string]any{
		"service":  "edge-proxy",
		"uptime_s": time.Since(m.started).Seconds(),
		"upstreams": upstreams,
	}
}

// TotalRequests sums request counters across upstreams.
func (m *ProxyMetrics) TotalRequests() int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	var total int64
	for _, entry := range m.upstream {
		total += entry.Requests
	}
	return total
}

func sortFloats(values []float64) {
	for i := 1; i < len(values); i++ {
		for j := i; j > 0 && values[j] < values[j-1]; j-- {
			values[j], values[j-1] = values[j-1], values[j]
		}
	}
}
