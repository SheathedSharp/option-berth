package store_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"meridian/services/svc-pricing/internal/store"
)

const validTaxJSON = `{
  "schema_version": 1,
  "default_region": "US-CA",
  "regions": {"US-CA": 825, "US-NY": 888}
}`

func writeFile(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "tax_tables.json")
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLoadTaxStoreValidatesAndReloads(t *testing.T) {
	path := writeFile(t, validTaxJSON)
	store, err := store.LoadTaxStore(path)
	if err != nil {
		t.Fatalf("LoadTaxStore: %v", err)
	}
	table, ok := store.Table()
	if !ok || table.Regions["US-NY"] != 888 {
		t.Fatalf("table = %+v, ok=%v", table, ok)
	}
	digest := store.Digest()
	if len(digest) != 64 {
		t.Fatalf("digest = %q", digest)
	}
	// Reloading unchanged content must not bump the reload counter.
	if err := store.Reload(); err != nil {
		t.Fatalf("Reload: %v", err)
	}
	if store.ReloadCount() != 0 {
		t.Fatalf("reloads = %d", store.ReloadCount())
	}
	updated := strings.Replace(validTaxJSON, `"US-CA": 825`, `"US-CA": 800`, 1)
	if err := os.WriteFile(path, []byte(updated), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := store.Reload(); err != nil {
		t.Fatalf("Reload updated: %v", err)
	}
	if store.ReloadCount() != 1 {
		t.Fatalf("reloads = %d", store.ReloadCount())
	}
	if regions := store.Regions(); regions["US-CA"] != 800 {
		t.Fatalf("regions = %v", regions)
	}
	// Invalid content must leave the previous valid table loaded.
	if err := os.WriteFile(path, []byte(`{"schema_version": 1, "default_region": "X", "regions": {"US-CA": 825}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := store.Reload(); err == nil {
		t.Fatal("invalid reload should fail")
	}
	table, _ = store.Table()
	if table.Regions["US-CA"] != 800 {
		t.Fatalf("previous table lost after invalid reload: %+v", table)
	}
}

func TestLoadTaxStoreRejectsMissingFile(t *testing.T) {
	if _, err := store.LoadTaxStore(filepath.Join(t.TempDir(), "missing.json")); err == nil {
		t.Fatal("missing file should fail")
	}
	var nilStore *store.TaxStore
	if _, err := nilStore.MustTable(); err == nil {
		t.Fatal("nil store MustTable should fail")
	}
	if nilStore.Digest() != "" || nilStore.Path() != "" || nilStore.ReloadCount() != 0 {
		t.Fatal("nil store accessors mismatch")
	}
}

func TestPriceCacheTTLAndEviction(t *testing.T) {
	now := time.Unix(0, 0)
	cache := store.NewPriceCache(time.Second)
	cache.SetClock(func() time.Time { return now })
	if _, _, _, ok := cache.Lookup("sku-a"); ok {
		t.Fatal("empty cache should miss")
	}
	cache.Store("sku-a", 12900, "Keyboard", "peripherals")
	price, name, category, ok := cache.Lookup("sku-a")
	if !ok || price != 12900 || name != "Keyboard" || category != "peripherals" {
		t.Fatalf("Lookup = %d %q %q %v", price, name, category, ok)
	}
	now = now.Add(2 * time.Second)
	if _, _, _, ok := cache.Lookup("sku-a"); ok {
		t.Fatal("expired entry should miss")
	}
	cache.Store("sku-b", 100, "B", "cat")
	cache.Invalidate("sku-b")
	if _, _, _, ok := cache.Lookup("sku-b"); ok {
		t.Fatal("invalidated entry should miss")
	}
	stats := cache.Stats()
	if stats["hits"].(int64) != 1 || stats["entries"].(int) != 0 {
		t.Fatalf("stats = %v", stats)
	}
	cache.Store("", 100, "", "")
	if cache.Stats()["entries"].(int) != 0 {
		t.Fatal("empty sku must not be cached")
	}
	for i := 0; i < 520; i++ {
		cache.Store("sku-"+string(rune('a'+i%26))+string(rune('a'+(i/26)%26)), i+1, "", "")
	}
	if entries := cache.Stats()["entries"].(int); entries > 512 {
		t.Fatalf("cache exceeded bound: %d", entries)
	}
	cache.InvalidateAll()
	if entries := cache.Stats()["entries"].(int); entries != 0 {
		t.Fatalf("InvalidateAll left %d entries", entries)
	}
}

func TestWatcherDetectsChanges(t *testing.T) {
	path := writeFile(t, "one")
	changes := make(chan string, 4)
	watcher := store.NewWatcher(path, 5*time.Millisecond, nil, func(digest string) {
		changes <- digest
	})
	initial := watcher.Prime()
	if len(initial) != 64 {
		t.Fatalf("prime digest = %q", initial)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go watcher.Run(ctx)
	time.Sleep(20 * time.Millisecond)
	if err := os.WriteFile(path, []byte("two"), 0o644); err != nil {
		t.Fatal(err)
	}
	select {
	case digest := <-changes:
		if digest == initial {
			t.Fatal("expected changed digest")
		}
	case <-time.After(time.Second):
		t.Fatal("watcher did not report a change")
	}
	cancel()
	time.Sleep(15 * time.Millisecond)
}
