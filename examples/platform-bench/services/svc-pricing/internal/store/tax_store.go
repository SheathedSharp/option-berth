package store

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sync/atomic"

	"meridian/services/svc-pricing/internal/domain"
)

// TaxStore holds the current validated tax table and its content digest. It
// supports lock-free reads and atomic replacement for hot reloads.
type TaxStore struct {
	path    string
	current atomic.Pointer[snapshot]
	reloads atomic.Int64
}

type snapshot struct {
	table  domain.TaxTable
	digest string
	raw    []byte
}

// LoadTaxStore reads, parses and validates the tax table file.
func LoadTaxStore(path string) (*TaxStore, error) {
	store := &TaxStore{path: path}
	if err := store.Reload(); err != nil {
		return nil, err
	}
	return store, nil
}

// Reload re-reads the file and swaps the snapshot only when the content is
// valid. A rejected reload leaves the previous valid table in place and
// returns an error so the caller can log it.
func (s *TaxStore) Reload() error {
	raw, err := os.ReadFile(s.path)
	if err != nil {
		return fmt.Errorf("read tax tables %s: %w", s.path, err)
	}
	var table domain.TaxTable
	if err := json.Unmarshal(raw, &table); err != nil {
		return fmt.Errorf("decode tax tables %s: %w", s.path, err)
	}
	if err := table.Validate(); err != nil {
		return fmt.Errorf("validate tax tables %s: %w", s.path, err)
	}
	sum := sha256.Sum256(raw)
	digest := hex.EncodeToString(sum[:])
	previous := s.current.Load()
	if previous != nil && previous.digest == digest {
		return nil
	}
	s.current.Store(&snapshot{table: table, digest: digest, raw: raw})
	if previous != nil {
		s.reloads.Add(1)
	}
	return nil
}

// Table returns the active tax table. The bool is false before the first
// successful load.
func (s *TaxStore) Table() (domain.TaxTable, bool) {
	if s == nil {
		return domain.TaxTable{}, false
	}
	snap := s.current.Load()
	if snap == nil {
		return domain.TaxTable{}, false
	}
	return snap.table, true
}

// Digest returns the SHA-256 hex digest of the active file contents.
func (s *TaxStore) Digest() string {
	if s == nil {
		return ""
	}
	snap := s.current.Load()
	if snap == nil {
		return ""
	}
	return snap.digest
}

// Path returns the configured tax table path.
func (s *TaxStore) Path() string {
	if s == nil {
		return ""
	}
	return s.path
}

// ReloadCount reports how many times the snapshot changed after startup.
func (s *TaxStore) ReloadCount() int64 {
	if s == nil {
		return 0
	}
	return s.reloads.Load()
}

// Regions returns the active region map for diagnostics. The returned map is
// a copy and safe to serialise.
func (s *TaxStore) Regions() map[string]int {
	table, ok := s.Table()
	if !ok {
		return map[string]int{}
	}
	out := make(map[string]int, len(table.Regions))
	for region, rate := range table.Regions {
		out[region] = rate
	}
	return out
}

// ErrNoTaxTable is returned when a store has no loaded snapshot.
var ErrNoTaxTable = errors.New("no tax table loaded")

// MustTable returns the current table or an error.
func (s *TaxStore) MustTable() (domain.TaxTable, error) {
	table, ok := s.Table()
	if !ok {
		return domain.TaxTable{}, ErrNoTaxTable
	}
	return table, nil
}
