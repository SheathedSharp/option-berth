package repository

import (
	"sync"
	"time"
)

// IdempotencyCache remembers recent dispatch results keyed by order id so a
// retried dispatch returns the same tracking code without regenerating it.
type IdempotencyCache struct {
	mu      sync.Mutex
	entries map[string]idempotencyEntry
	ttl     time.Duration
	now     func() time.Time
	hits    int64
	misses  int64
	stored  int64
	evicted int64
}

type idempotencyEntry struct {
	shipment  Shipment
	expiresAt time.Time
}

// NewIdempotencyCache returns a cache with the given TTL (default 10 minutes).
func NewIdempotencyCache(ttl time.Duration) *IdempotencyCache {
	if ttl <= 0 {
		ttl = 10 * time.Minute
	}
	return &IdempotencyCache{entries: map[string]idempotencyEntry{}, ttl: ttl, now: time.Now}
}

// SetClock overrides the time source for deterministic tests.
func (c *IdempotencyCache) SetClock(clock func() time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if clock == nil {
		c.now = time.Now
		return
	}
	c.now = clock
}

// Get returns a cached shipment when present and unexpired.
func (c *IdempotencyCache) Get(orderID string) (Shipment, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[orderID]
	if !ok {
		c.misses++
		return Shipment{}, false
	}
	if c.now().After(entry.expiresAt) {
		delete(c.entries, orderID)
		c.evicted++
		c.misses++
		return Shipment{}, false
	}
	c.hits++
	return entry.shipment, true
}

// Put stores a shipment result until it expires.
func (c *IdempotencyCache) Put(orderID string, shipment Shipment) {
	if orderID == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.entries) >= 1024 {
		c.evictExpiredLocked()
		if len(c.entries) >= 1024 {
			var oldestKey string
			var oldest time.Time
			for key, entry := range c.entries {
				if oldestKey == "" || entry.expiresAt.Before(oldest) {
					oldestKey, oldest = key, entry.expiresAt
				}
			}
			delete(c.entries, oldestKey)
			c.evicted++
		}
	}
	c.entries[orderID] = idempotencyEntry{shipment: shipment, expiresAt: c.now().Add(c.ttl)}
	c.stored++
}

// Invalidate removes one order entry.
func (c *IdempotencyCache) Invalidate(orderID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.entries[orderID]; ok {
		delete(c.entries, orderID)
		c.evicted++
	}
}

func (c *IdempotencyCache) evictExpiredLocked() {
	now := c.now()
	for key, entry := range c.entries {
		if now.After(entry.expiresAt) {
			delete(c.entries, key)
			c.evicted++
		}
	}
}

// Stats reports cache behavior diagnostics.
func (c *IdempotencyCache) Stats() map[string]any {
	c.mu.Lock()
	defer c.mu.Unlock()
	return map[string]any{
		"entries": len(c.entries),
		"hits":    c.hits,
		"misses":  c.misses,
		"stored":  c.stored,
		"evicted": c.evicted,
		"ttl_s":   int(c.ttl.Seconds()),
	}
}
