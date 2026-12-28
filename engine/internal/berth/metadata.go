package berth

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/sheathedsharp/option-berth/engine/internal/paths"
)

const berthMetaFile = "berth.json"

// NativeRunRecord tracks one OS-supervised native process launched by a Berth
// so `berth down` can terminate it deterministically without `kill` guesses.
type NativeRunRecord struct {
	Name      string    `json:"name"`
	RunID     string    `json:"run_id"`
	PID       int       `json:"pid"`
	Cmd       string    `json:"cmd"`
	Argv      []string  `json:"argv,omitempty"`
	Cwd       string    `json:"cwd"`
	Ports     []int     `json:"ports,omitempty"`
	LogPath   string    `json:"log_path,omitempty"`
	LogOffset int64     `json:"log_offset,omitempty"`
	StartedAt time.Time `json:"started_at"`
}

// CheckpointRecord tracks one named state+runtime checkpoint for a Berth.
type CheckpointRecord struct {
	Name      string    `json:"name"`
	CreatedAt time.Time `json:"created_at"`
	StateUnit string    `json:"state_unit,omitempty"`
	ShieldDir string    `json:"shield_dir,omitempty"`
}

// BerthRecord is the durable per-worktree ownership ledger stored strictly
// under `$BERTH_HOME/berths/<wt_id>/berth.json` (0600).
type BerthRecord struct {
	WorktreeID        string              `json:"worktree_id"`
	Root              string              `json:"root"`
	Name              string              `json:"name"`
	Slug              string              `json:"slug"`
	Branch            string              `json:"branch,omitempty"`
	ParentID          string              `json:"parent_id,omitempty"`
	ParentRoot        string              `json:"parent_root,omitempty"`
	ComposeProject    string              `json:"compose_project,omitempty"`
	ComposeFile       string              `json:"compose_file,omitempty"`
	NodeModes         map[string]NodeMode `json:"node_modes,omitempty"`
	PortAllocations   map[string][]int    `json:"port_allocations,omitempty"`
	RemappedPorts     map[int]int         `json:"remapped_ports,omitempty"`
	BorrowedEndpoints map[string]int      `json:"borrowed_endpoints,omitempty"`
	NativeRuns        []NativeRunRecord   `json:"native_runs,omitempty"`
	StateUnits        []StateUnitStatus   `json:"state_units,omitempty"`
	IsolatedVolumes   map[string]string   `json:"isolated_volumes,omitempty"`
	ShieldRedirects   map[string]string   `json:"shield_redirects,omitempty"`
	Checkpoints       []CheckpointRecord  `json:"checkpoints,omitempty"`
	UpdatedAt         time.Time           `json:"updated_at"`
}

// LoadRecord reads one berth's ownership ledger if present.
func LoadRecord(worktreeID string) (*BerthRecord, bool, error) {
	p := filepath.Join(paths.BerthDir(worktreeID), berthMetaFile)
	raw, err := os.ReadFile(p)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, false, nil
		}
		return nil, false, err
	}
	var rec BerthRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		return nil, false, err
	}
	return &rec, true, nil
}

// SaveRecord atomically writes a berth's ownership ledger under `$BERTH_HOME`.
func SaveRecord(rec *BerthRecord) error {
	if rec == nil || strings.TrimSpace(rec.WorktreeID) == "" {
		return nil
	}
	rec.UpdatedAt = time.Now().UTC()
	dir := paths.BerthDir(rec.WorktreeID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return err
	}
	tmp := filepath.Join(dir, berthMetaFile+".tmp")
	dst := filepath.Join(dir, berthMetaFile)
	if err := os.WriteFile(tmp, append(data, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, dst)
}

// DeleteRecord removes the berth ledger file (leaving no orphan records when
// a berth is fully torn down).
func DeleteRecord(worktreeID string) error {
	p := filepath.Join(paths.BerthDir(worktreeID), berthMetaFile)
	err := os.Remove(p)
	if os.IsNotExist(err) {
		return nil
	}
	return err
}

// ListRecords returns all known berth ownership ledgers under `$BERTH_HOME/berths/`.
func ListRecords() ([]BerthRecord, error) {
	root := paths.BerthsDir()
	entries, err := os.ReadDir(root)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var out []BerthRecord
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		rec, ok, rErr := LoadRecord(e.Name())
		if rErr == nil && ok && rec != nil {
			out = append(out, *rec)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].WorktreeID < out[j].WorktreeID })
	return out, nil
}
