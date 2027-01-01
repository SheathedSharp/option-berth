package statebranch

import (
	"errors"
	"fmt"
	"os"

	"github.com/sheathedsharp/option-berth/engine/internal/groups"
)

// A worktree token locates the unit. Only the original checkout may reuse it.
// Never replace an existing marker on fork, even when unit.json is missing.
func (m *Manager) claimCheckout(id, root string) error {
	key, err := groups.DirectoryIdentity(root)
	if err != nil {
		return fmt.Errorf("identify checkout %s: %w", root, err)
	}
	dir := m.UnitDir(id)
	if err := os.Mkdir(dir, 0o700); errors.Is(err, os.ErrExist) {
		if err := requireDirectory(dir); err != nil {
			return err
		}
		return matchCheckout(dir, id, root, key)
	} else if err != nil {
		return err
	}
	if err := WriteOwnerMarker(dir, OwnerMarker{WorktreeID: id, Worktree: root, CheckoutID: key}); err != nil {
		return errors.Join(err, os.Remove(dir))
	}
	return nil
}

func matchCheckout(dir, id, root, key string) error {
	marker, err := VerifyOwnerMarker(dir)
	if err != nil {
		return err
	}
	if marker.WorktreeID != id || marker.Worktree != root || marker.Resource != "" || marker.Driver != "" {
		return fmt.Errorf("ownership mismatch at %s", dir)
	}
	if marker.CheckoutID == "" {
		return fmt.Errorf("missing checkout identity at %s; preserve the branch and verify its original checkout before migration", dir)
	}
	if marker.CheckoutID != key {
		return fmt.Errorf("checkout at %s was replaced; restore the original directory before controlling %s", root, id)
	}
	return nil
}

func (m *Manager) checkCheckout(id string, unit UnitRecord) error {
	if unit.WorktreeID != id || groups.WorktreeToken(unit.WorktreeRoot) != id {
		return fmt.Errorf("checkout identity mismatch for %s", id)
	}
	key, err := groups.DirectoryIdentity(unit.WorktreeRoot)
	if err != nil {
		return fmt.Errorf("cannot verify checkout for %s: %v", id, err)
	}
	if err := matchCheckout(m.UnitDir(id), id, unit.WorktreeRoot, key); err != nil {
		// A missing marker is not a missing unit. Callers may initialize a new
		// unit only when the metadata itself does not exist.
		return fmt.Errorf("cannot verify checkout for %s: %v", id, err)
	}
	return nil
}

func (m *Manager) loadCheckoutUnit(id string) (UnitRecord, error) {
	unit, err := m.loadUnit(id)
	if errors.Is(err, os.ErrNotExist) {
		return UnitRecord{}, fmt.Errorf("no state branch exists for worktree %s; run oberth state fork first: %w", id, err)
	}
	if err != nil {
		return UnitRecord{}, err
	}
	if err := m.checkCheckout(id, unit); err != nil {
		return UnitRecord{}, err
	}
	return unit, nil
}

// Recheck between provider calls. A revived checkout must interrupt a prune
// even if the previous resource already completed its own teardown.
func (m *Manager) checkDestroyTarget(unit UnitRecord) error {
	if unit.Exists {
		return m.checkCheckout(unit.WorktreeID, unit)
	}
	exists, err := checkoutExists(unit.WorktreeRoot)
	if err != nil {
		return err
	}
	if exists {
		return fmt.Errorf("checkout %s reappeared; keep remaining state and inspect before retrying", unit.WorktreeRoot)
	}
	return nil
}
