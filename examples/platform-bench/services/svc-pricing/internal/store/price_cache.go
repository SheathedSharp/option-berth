package store

import (
	"sync"
	"time"
)

// PriceCache is a small TTL cache for catalog lookups made by the pricing
// service. Keeping prices cached briefly avoids a catalog round trip for every
// quote preview while still refreshing within the configured window.
type PriceCache struct {
	mu       sync.Mutex
	entries  map[string]priceEntry
	ttl      time.Duration
	now      func() time.Time
	hits     int64
	misses   int64
	evictions int64
}

type priceEntry struct {
	priceCents int
	name       string
	category   string
	expiresAt  time.Time
}

// NewPriceCache creates a cache with the given TTL (default 15 seconds).
func NewPriceCache(ttl time.Duration) *PriceCache {
	if ttl <= 0 {
		ttl = 15 * time.Second
	}
	return &PriceCache{entries: map[string]priceEntry{}, ttl: ttl, now: time.Now}
}

// SetClock overrides the cache's time source. It is intended for tests and
// deterministic replays; passing nil restores time.Now.
func (c *PriceCache) SetClock(clock func() time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if clock == nil {
		c.now = time.Now
		return
	}
	c.now = clock
}

// Lookup returns a cached item price when present and unexpired.
func (c *PriceCache) Lookup(sku string) (priceCents int, name, category string, ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, found := c.entries[sku]
	if !found {
		c.misses++
		return 0, "", "", false
	}
	if c.now().After(entry.expiresAt) {
		delete(c.entries, sku)
		c.evictions++
		c.misses++
		return 0, "", "", false
	}
	c.hits++
	return entry.priceCents, entry.name, entry.category, true
}

// Store inserts or refreshes a cached price.
func (c *PriceCache) Store(sku string, priceCents int, name, category string) {
	if sku == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.entries) >= 512 {
		c.purgeExpiredLocked()
		if len(c.entries) >= 512 {
			// Drop the oldest entry deterministically by SKU ordering.
			var oldestKey string
			var oldest time.Time
			for key, entry := range c.entries {
				if oldestKey == "" || entry.expiresAt.Before(oldest) {
					oldestKey, oldest = key, entry.expiresAt
				}
			}
			delete(c.entries, oldestKey)
			c.evictions++
		}
	}
	c.entries[sku] = priceEntry{
		priceCents: priceCents, name: name, category: category,
		expiresAt: c.now().Add(c.ttl),
	}
}

// Invalidate removes one SKU from the cache.
func (c *PriceCache) Invalidate(sku string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.entries[sku]; ok {
		delete(c.entries, sku)
		c.evictions++
	}
}

// InvalidateAll clears the cache.
func (c *PriceCache) InvalidateAll() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.evictions += int64(len(c.entries))
	c.entries = map[string]priceEntry{}
}

func (c *PriceCache) purgeExpiredLocked() {
	now := c.now()
	for key, entry := range c.entries {
		if now.After(entry.expiresAt) {
			delete(c.entries, key)
			c.evictions++
		}
	}
}

// Stats reports cache counters and entry count.
func (c *PriceCache) Stats() map[string]any {
	c.mu.Lock()
	defer c.mu.Unlock()
	return map[string]any{
		"entries":   len(c.entries),
		"hits":      c.hits,
		"misses":    c.misses,
		"evictions": c.evictions,
		"ttl_ms":    c.ttl.Milliseconds(),
	}
}
