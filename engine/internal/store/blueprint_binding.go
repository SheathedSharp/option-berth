package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// BlueprintBinding is the checkout's selected declaration, not a claim that
// any service is running. Revision and generation are both zero before binding.
type BlueprintBinding struct {
	Repository string
	Checkout   string
	Revision   int64
	Generation int64
}

var ErrBindingConflict = errors.New("checkout binding changed: inspect the checkout before binding again")

func validBindingIdentity(repository, checkout string) bool {
	return repository != "" && checkout != "" && validBlueprintText(repository) && validBlueprintText(checkout)
}

// BlueprintBinding reads a pin without falling back to the repository head.
func (s *Store) BlueprintBinding(ctx context.Context, repository, checkout string) (BlueprintBinding, error) {
	if !validBindingIdentity(repository, checkout) {
		return BlueprintBinding{}, errors.New("missing or invalid repository or checkout identity")
	}
	b := BlueprintBinding{Repository: repository, Checkout: checkout}
	err := s.db.QueryRowContext(ctx, `
		SELECT revision, generation FROM blueprint_bindings
		WHERE repository=? AND checkout=?`, repository, checkout).Scan(&b.Revision, &b.Generation)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return BlueprintBinding{}, fmt.Errorf("reading checkout binding: %w", err)
	}
	return b, nil
}

// BindBlueprint changes a pin only if both the revision and generation observed
// by the caller are still current. Re-selecting the current pin is a no-op.
func (s *Store) BindBlueprint(ctx context.Context, expected BlueprintBinding, revision int64) (BlueprintBinding, error) {
	if !s.owned {
		return BlueprintBinding{}, errors.New("binding a blueprint requires the Runtime Service storage owner")
	}
	if !validBindingIdentity(expected.Repository, expected.Checkout) || revision <= 0 ||
		expected.Generation < 0 || expected.Revision < 0 || (expected.Generation == 0) != (expected.Revision == 0) {
		return BlueprintBinding{}, errors.New("invalid blueprint binding")
	}
	// Revisions are immutable. Verify the target before taking the writer lock.
	if _, ok, err := s.BlueprintAt(ctx, expected.Repository, revision); err != nil {
		return BlueprintBinding{}, err
	} else if !ok {
		return BlueprintBinding{}, fmt.Errorf("blueprint revision %d does not exist in this repository", revision)
	}
	next := expected
	next.Revision = revision
	err := s.writeLocked(func() error {
		var row *sql.Row
		if expected.Generation == 0 {
			row = s.db.QueryRowContext(ctx, `
				INSERT INTO blueprint_bindings(repository, checkout, revision, generation)
				VALUES(?, ?, ?, 1) ON CONFLICT(repository, checkout) DO NOTHING
				RETURNING generation`, next.Repository, next.Checkout, revision)
		} else {
			row = s.db.QueryRowContext(ctx, `
				UPDATE blueprint_bindings SET revision=?1, generation=generation+(revision<>?1)
				WHERE repository=?2 AND checkout=?3 AND revision=?4 AND generation=?5
				RETURNING generation`, revision, next.Repository, next.Checkout, expected.Revision, expected.Generation)
		}
		return row.Scan(&next.Generation)
	})
	if errors.Is(err, sql.ErrNoRows) {
		return BlueprintBinding{}, ErrBindingConflict
	}
	if err != nil {
		return BlueprintBinding{}, fmt.Errorf("binding blueprint: %w", err)
	}
	return next, nil
}
