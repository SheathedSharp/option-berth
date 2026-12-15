package router

import (
	"sync"
	"time"

	"meridian/services/go-shared/kit"
)

// BreakerBank keeps one circuit breaker per upstream target. State changes are
// driven passively by proxy outcomes so a failing backend stops receiving
// traffic until its cooldown expires.
type BreakerBank struct {
	mu       sync.Mutex
	breakers map[Target]*kit.CircuitBreaker
	threshold int
	cooldown time.Duration
}

// NewBreakerBank constructs a bank with the given failure threshold and
// cooldown. Values <= 0 fall back to 5 failures / 5 seconds.
func NewBreakerBank(threshold int, cooldown time.Duration) *BreakerBank {
	if threshold <= 0 {
		threshold = 5
	}
	if cooldown <= 0 {
		cooldown = 5 * time.Second
	}
	return &BreakerBank{breakers: map[Target]*kit.CircuitBreaker{}, threshold: threshold, cooldown: cooldown}
}

// For returns (creating on first use) the breaker for a target.
func (b *BreakerBank) For(target Target) *kit.CircuitBreaker {
	b.mu.Lock()
	defer b.mu.Unlock()
	breaker, ok := b.breakers[target]
	if !ok {
		breaker = kit.NewCircuitBreaker(string(target), b.threshold, b.cooldown)
		b.breakers[target] = breaker
	}
	return breaker
}

// Allow reports whether a request may be forwarded to target.
func (b *BreakerBank) Allow(target Target) bool {
	return b.For(target).Allow()
}

// Record updates the breaker after a forward completes.
func (b *BreakerBank) Record(target Target, success bool) {
	b.For(target).Record(success)
}

// State returns the breaker state for a target.
func (b *BreakerBank) State(target Target) string {
	return b.For(target).State()
}

// Snapshot returns the state of every known breaker.
func (b *BreakerBank) Snapshot() map[string]string {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make(map[string]string, len(b.breakers))
	for target, breaker := range b.breakers {
		out[string(target)] = breaker.State()
	}
	return out
}

// Trip forces the breaker for target open, used by operators and tests.
func (b *BreakerBank) Trip(target Target) {
	breaker := b.For(target)
	for i := 0; i < b.threshold; i++ {
		breaker.Record(false)
	}
}

// Reset closes the breaker for target.
func (b *BreakerBank) Reset(target Target) {
	b.For(target).Record(true)
}
