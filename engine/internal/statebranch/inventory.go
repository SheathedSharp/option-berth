package statebranch

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/sheathedsharp/option-berth/engine/internal/groups"
)

// A missing mount, a broken symlink or an inaccessible ancestor cannot
// establish that the checkout itself was deleted.
func checkoutExists(root string) (bool, error) {
	if !filepath.IsAbs(root) || filepath.Clean(root) != root {
		return false, fmt.Errorf("invalid checkout path %q", root)
	}
	info, err := os.Lstat(root)
	if errors.Is(err, os.ErrNotExist) {
		parent := filepath.Dir(root)
		if err := requireDirectory(parent); err != nil {
			return false, fmt.Errorf("cannot confirm checkout removal: %w", err)
		}
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !info.IsDir() {
		return false, fmt.Errorf("expected checkout directory at %s", root)
	}
	return true, nil
}

func requireDirectory(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("expected directory at %s", path)
	}
	return nil
}

// Validate the complete inventory before deciding which bases are unreferenced.
// Skipping an unreadable unit would silently drop every reference it holds.
func (m *Manager) inspectUnit(id string) (UnitRecord, error) {
	dir := m.UnitDir(id)
	if err := requireDirectory(dir); err != nil {
		return UnitRecord{}, err
	}
	u, err := m.loadUnit(id)
	if err != nil {
		return UnitRecord{}, err
	}
	return m.validateUnit(id, u, "")
}

func (m *Manager) validateUnit(id string, u UnitRecord, staging string) (UnitRecord, error) {
	dir := m.UnitDir(id)
	if err := requireDirectory(dir); err != nil {
		return UnitRecord{}, err
	}
	if u.WorktreeID != id || groups.WorktreeToken(u.WorktreeRoot) != id {
		return UnitRecord{}, fmt.Errorf("checkout identity mismatch at %s", dir)
	}
	if err := checkOwner(dir, u, "", ""); err != nil {
		return UnitRecord{}, err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return UnitRecord{}, err
	}
	for _, entry := range entries {
		if entry.Name() == staging && entry.IsDir() {
			continue
		}
		if _, ok := u.Branches[entry.Name()]; !ok && (entry.IsDir() || entry.Type()&os.ModeSymlink != 0) {
			return UnitRecord{}, fmt.Errorf("unrecorded branch %q in %s", entry.Name(), dir)
		}
	}
	for name, r := range u.Branches {
		if !filepath.IsLocal(name) || filepath.Base(name) != name || name == "." || r.BranchDir != filepath.Join(dir, name) {
			return UnitRecord{}, fmt.Errorf("unexpected branch path for %q in %s", name, dir)
		}
		if r.Resource != name || r.WorktreeID != id || r.WorktreeRoot != u.WorktreeRoot || r.Driver == "" {
			return UnitRecord{}, fmt.Errorf("branch identity mismatch for %q in %s", name, dir)
		}
		if r.BaseSnapshotDir != "" && filepath.Dir(filepath.Dir(r.BaseSnapshotDir)) == m.BasesRoot {
			if r.BaseSnapshotDir != filepath.Join(m.BasesRoot, r.BaseSnapshotID, "data") {
				return UnitRecord{}, fmt.Errorf("base reference mismatch for %q in %s", name, dir)
			}
			if err := verifyBase(m.BasesRoot, r.BaseSnapshotID, r.Driver); err != nil {
				return UnitRecord{}, err
			}
		}
		if err := requireDirectory(r.BranchDir); err != nil {
			return UnitRecord{}, err
		}
		if err := checkOwner(r.BranchDir, u, name, r.Driver); err != nil {
			return UnitRecord{}, err
		}
	}
	u.Exists, err = checkoutExists(u.WorktreeRoot)
	return u, err
}

func checkOwner(dir string, u UnitRecord, resource, driver string) error {
	marker, err := VerifyOwnerMarker(dir)
	if err != nil {
		return err
	}
	if marker.WorktreeID != u.WorktreeID || marker.Worktree != u.WorktreeRoot || marker.Resource != resource || !strings.EqualFold(marker.Driver, driver) {
		return fmt.Errorf("ownership mismatch at %s", dir)
	}
	return nil
}

func verifyBase(root, id, driver string) error {
	if !strings.HasPrefix(id, "base_") || filepath.Base(id) != id {
		return fmt.Errorf("invalid base id %q", id)
	}
	dir := filepath.Join(root, id)
	if err := requireDirectory(dir); err != nil {
		return err
	}
	marker, err := VerifyOwnerMarker(dir)
	if err != nil {
		return err
	}
	if marker.WorktreeID != "golden-base-pool" || marker.Worktree != root || marker.Resource != id || marker.Driver != driver {
		return fmt.Errorf("base ownership mismatch at %s", dir)
	}
	return nil
}

// Prune pins by ID, while rewind reads a path. Check both against the same
// complete inventory before any deletion, including when the source checkout
// is gone but its branch is still a live consumer's rewind target.
func (m *Manager) checkSiblingReferences(units []UnitRecord) error {
	byID := make(map[string]UnitRecord, len(units))
	for _, u := range units {
		byID[u.WorktreeID] = u
	}
	for _, u := range units {
		for name, r := range u.Branches {
			// Only a physical fork consumes a sibling's directory. Shared
			// compute and ephemeral resources can carry ForkedFrom without
			// keeping any base. External providers can use opaque references.
			rel, err := filepath.Rel(m.BranchesRoot, r.BaseSnapshotDir)
			managed := r.BaseSnapshotDir != "" && err == nil && filepath.IsLocal(rel)
			source, label, checkpoint := strings.Cut(r.BaseSnapshotID, ":")
			if !managed {
				if r.StorageStrategy == StrategyExternal {
					continue
				}
				physicalFork := r.Mode == ModeBranch && r.Compute != ComputeShared && strings.HasPrefix(r.ForkedFrom, "wt_")
				if !physicalFork && !strings.HasPrefix(source, "wt_") {
					continue
				}
			}
			parent, ok := byID[source].Branches[name]
			if !ok || source == u.WorktreeID || (r.ForkedFrom != "" && r.ForkedFrom != r.BaseSnapshotID) {
				return fmt.Errorf("cannot verify sibling base for %s/%s; check source ID and resource before pruning", u.WorktreeID, name)
			}
			expected := parent.DataDir
			if checkpoint {
				cp, found := findCheckpoint(parent, label)
				if !found || label == "" || sanitizeCheckpointLabel(label) != label || cp.Path != filepath.Join(parent.BranchDir, "checkpoints", label) {
					return fmt.Errorf("cannot verify sibling checkpoint for %s/%s; check the source unit before pruning", u.WorktreeID, name)
				}
				expected = cp.Path
			}
			if expected == "" || expected != r.BaseSnapshotDir {
				return fmt.Errorf("sibling base path mismatch for %s/%s; check the source unit before pruning", u.WorktreeID, name)
			}
		}
	}
	return nil
}

// Reclaim consumers before their source units. A checkout that reappears
// during the sweep can then keep its entire chain of rewind targets alive.
func pruneOrder(units []UnitRecord) ([]UnitRecord, error) {
	consumers := make(map[string][]UnitRecord)
	for _, u := range units {
		for _, r := range u.Branches {
			source, _, _ := strings.Cut(r.BaseSnapshotID, ":")
			if strings.HasPrefix(source, "wt_") {
				consumers[source] = append(consumers[source], u)
			}
		}
	}
	var ordered []UnitRecord
	seen := make(map[string]bool)
	var visit func(UnitRecord) error
	visit = func(u UnitRecord) error {
		id := u.WorktreeID
		if done, ok := seen[id]; ok {
			if !done {
				return fmt.Errorf("cyclic state references at %s; preserve units", id)
			}
			return nil
		}
		seen[id] = false
		for _, child := range consumers[id] {
			if err := visit(child); err != nil {
				return err
			}
		}
		seen[id] = true
		ordered = append(ordered, u)
		return nil
	}
	for _, u := range units {
		if err := visit(u); err != nil {
			return nil, err
		}
	}
	return ordered, nil
}
