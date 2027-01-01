// Package blueprint resolves a checkout's explicit declaration binding.
// It does not start services or infer that a bound service is healthy.
package blueprint

import (
	"context"
	"fmt"

	"github.com/sheathedsharp/option-berth/engine/internal/git"
	"github.com/sheathedsharp/option-berth/engine/internal/store"
)

// Selection is a snapshot. An unbound checkout has its physical identity
// and zero versions, even if other checkouts have published declarations.
type Selection struct {
	Binding     store.BlueprintBinding
	Declaration store.BlueprintRevision
}

// Inspect works with the host's store or an offline read-only handle.
func Inspect(ctx context.Context, db *store.Store, dir string) (Selection, error) {
	id, err := git.IdentifyCheckout(ctx, dir)
	if err != nil {
		return Selection{}, err
	}
	pin, err := db.BlueprintBinding(ctx, id.Repository, id.Checkout)
	if err != nil {
		return Selection{}, err
	}
	if pin.Generation == 0 {
		return Selection{Binding: pin}, nil
	}
	// The revision cannot change or be deleted between these reads.
	declaration, ok, err := db.BlueprintAt(ctx, id.Repository, pin.Revision)
	if err != nil {
		return Selection{}, err
	}
	if !ok {
		return Selection{}, fmt.Errorf("bound blueprint revision %d is missing; inspect the runtime ledger", pin.Revision)
	}
	return Selection{Binding: pin, Declaration: declaration}, nil
}

// Bind verifies the physical checkout again before the store compares the
// observed generation. The database write is scoped to these physical IDs,
// so replacing a directory cannot transfer the pin to its replacement.
func Bind(ctx context.Context, db *store.Store, dir string, expected store.BlueprintBinding, revision int64) (store.BlueprintBinding, error) {
	id, err := git.IdentifyCheckout(ctx, dir)
	if err != nil {
		return store.BlueprintBinding{}, err
	}
	if expected.Repository != id.Repository || expected.Checkout != id.Checkout {
		return store.BlueprintBinding{}, store.ErrBindingConflict
	}
	return db.BindBlueprint(ctx, expected, revision)
}
