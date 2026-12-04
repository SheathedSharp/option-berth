package model

import (
	"sync"
	"time"
)

const (
	// DefaultBreakerThreshold is the consecutive transport failures that trip
	// the breaker into Open.
	DefaultBreakerThreshold = 3
	// DefaultBreakerCooldown is the initial open duration before admitting one
	// half-open probe.
	DefaultBreakerCooldown = 60 * time.Second
	// DefaultBreakerMaxMultiplier caps exponential backoff across repeated
	// failed half-open probes (e.g. 60s -> 120s -> 240s -> 480s).
	DefaultBreakerMaxMultiplier = 8
)

// BreakerSlot is an exclusive call permit acquired before invoking the upstream
// provider. Releasing an unused or non-transport probe permit is generational so
// one worker can never clear a later probe's slot.
type BreakerSlot struct {
	Acquired bool
	Probe    bool
	gen      uint64
}

// CircuitBreaker shields upstream Attention endpoints during outages: after
// threshold consecutive transport failures it opens for cooldown, then admits at
// most one half-open probe at a time and backs off exponentially when probes
// fail, closing immediately once a probe succeeds.
type CircuitBreaker struct {
	mu         sync.Mutex
	cooldown   time.Duration
	threshold  int
	failures   int
	openStreak int
	openUntil  time.Time
	probing    bool
	probeGen   uint64
	lastReason string
}

// NewCircuitBreaker constructs a circuit breaker with sane positive defaults.
func NewCircuitBreaker(cooldown time.Duration, threshold int) *CircuitBreaker {
	if cooldown <= 0 {
		cooldown = DefaultBreakerCooldown
	}
	if threshold <= 0 {
		threshold = DefaultBreakerThreshold
	}
	return &CircuitBreaker{
		cooldown:  cooldown,
		threshold: threshold,
	}
}

// IsTransportFailure reports whether err reflects upstream reachability or
// capacity failure rather than a local config issue or malformed model output.
func IsTransportFailure(err error) bool {
	switch ReasonFor(err) {
	case ReasonTimeout, ReasonNetwork, ReasonProvider,
		ReasonRateLimited, ReasonUnauthorized:
		return true
	}
	return false
}

// Open reports whether calls are currently suppressed (inside cooldown or while
// a single half-open probe is already in flight).
func (b *CircuitBreaker) Open(now time.Time) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return (b.openStreak >= 1 && now.Before(b.openUntil)) || b.probing
}

// LastReason returns the fixed reason from the most recent transport failure,
// defaulting to ReasonProvider if none has been recorded yet.
func (b *CircuitBreaker) LastReason() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.lastReason == "" {
		return ReasonProvider
	}
	return b.lastReason
}

// Acquire grants either a normal permit (when closed) or the single half-open
// probe permit (once openUntil has elapsed), rejecting concurrent callers while
// open or while a probe is active.
func (b *CircuitBreaker) Acquire(now time.Time) (BreakerSlot, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.openStreak >= 1 && now.Before(b.openUntil) {
		return BreakerSlot{}, false
	}
	if b.openStreak >= 1 {
		if b.probing {
			return BreakerSlot{}, false
		}
		b.probing = true
		b.probeGen++
		return BreakerSlot{Acquired: true, Probe: true, gen: b.probeGen}, true
	}
	return BreakerSlot{Acquired: true}, true
}

// Release releases a probe slot if the caller returns without recording a
// transport outcome (for example, context cancellation or stale artifact).
func (b *CircuitBreaker) Release(slot BreakerSlot) {
	if !slot.Probe {
		return
	}
	b.mu.Lock()
	if b.probing && b.probeGen == slot.gen {
		b.probing = false
	}
	b.mu.Unlock()
}

// RecordOutcome updates the breaker after one attempted upstream call and
// reports whether the breaker transitioned (or extended) into Open.
func (b *CircuitBreaker) RecordOutcome(now time.Time, slot BreakerSlot, err error) (tripped bool, openStreak int, delay time.Duration) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if err == nil {
		b.failures = 0
		b.openStreak = 0
		b.openUntil = time.Time{}
		b.probing = false
		b.lastReason = ""
		return false, 0, 0
	}
	if !IsTransportFailure(err) {
		if slot.Probe && b.probing && b.probeGen == slot.gen {
			b.probing = false
		}
		return false, 0, 0
	}
	b.lastReason = ReasonFor(err)
	if slot.Probe && b.probeGen == slot.gen {
		b.openStreak++
		delay = breakerDuration(b.openStreak, b.cooldown)
		b.openUntil = now.Add(delay)
		b.probing = false
		b.failures = 0
		return true, b.openStreak, delay
	}
	if b.openStreak >= 1 && now.Before(b.openUntil) {
		// Pre-open in-flight call finished after cooldown had already opened.
		return false, 0, 0
	}
	b.failures++
	if b.failures >= b.threshold {
		b.openStreak = 1
		delay = breakerDuration(b.openStreak, b.cooldown)
		b.openUntil = now.Add(delay)
		b.failures = 0
		b.probing = false
		return true, b.openStreak, delay
	}
	return false, 0, 0
}

func breakerDuration(streak int, base time.Duration) time.Duration {
	if streak < 1 {
		streak = 1
	}
	shift := streak - 1
	if shift > 3 {
		shift = 3
	}
	d := base << shift
	ceiling := base * DefaultBreakerMaxMultiplier
	if d > ceiling {
		return ceiling
	}
	return d
}
