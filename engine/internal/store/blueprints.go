package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"strings"
	"unicode/utf8"
)

// BlueprintRevision identifies a published declaration by repository and number.
// Zero is reserved for the parent of the first publication. A caller that has
// bound a checkout must read that exact number, even after a newer publication.
type BlueprintRevision struct {
	Repository  string
	Revision    int64
	Parent      int64
	Source      string
	Declaration string
	SpecHash    string
}

var ErrBlueprintConflict = errors.New("blueprint parent changed: read the latest revision before publishing again")

// SQLite JSON functions can accept a valid prefix before an embedded NUL.
// The bytes we validate and fingerprint must describe the same document.
func validBlueprintText(text string) bool {
	return utf8.ValidString(text) && strings.IndexByte(text, 0) < 0
}

func blueprintHash(declaration string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(declaration)))
}

// PublishBlueprint appends a compiled declaration under the Runtime Service
// lease. The compiler supplies the repository key, a source label and a
// validated, deterministic JSON object with secrets replaced by references.
// The store fingerprints its exact bytes. It does not compile raw manifests.
func (s *Store) PublishBlueprint(ctx context.Context, repository string, parent int64, source, declaration string) (BlueprintRevision, error) {
	if !s.owned {
		return BlueprintRevision{}, errors.New("publishing a blueprint requires the Runtime Service storage owner")
	}
	if strings.TrimSpace(repository) == "" || strings.TrimSpace(source) == "" || parent < 0 || parent == math.MaxInt64 {
		return BlueprintRevision{}, errors.New("invalid blueprint repository, source or parent")
	}
	if err := ctx.Err(); err != nil {
		return BlueprintRevision{}, err
	}
	if !validBlueprintText(repository) || !validBlueprintText(source) || !validBlueprintText(declaration) {
		return BlueprintRevision{}, errors.New("blueprint fields require UTF-8 text without NUL bytes")
	}
	r := BlueprintRevision{
		Repository: repository, Revision: parent + 1, Parent: parent,
		Source: source, Declaration: declaration, SpecHash: blueprintHash(declaration),
	}
	// Check the parent in the insert itself. No mutable head or second write
	// can diverge from the history if the transaction fails.
	err := s.writeLocked(func() error {
		result, err := s.db.ExecContext(ctx, `
			INSERT INTO blueprint_revisions(repository, revision, parent, source, declaration, spec_hash)
			SELECT ?1, ?2, ?3, ?4, ?5, ?6
			WHERE ?3 = COALESCE((SELECT MAX(revision) FROM blueprint_revisions WHERE repository = ?1), 0)`,
			r.Repository, r.Revision, r.Parent, r.Source, r.Declaration, r.SpecHash)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if n == 0 {
			return ErrBlueprintConflict
		}
		return nil
	})
	if err != nil {
		return BlueprintRevision{}, fmt.Errorf("publishing blueprint: %w", err)
	}
	return r, nil
}

// LatestBlueprint reads the expected parent for a new publication.
func (s *Store) LatestBlueprint(ctx context.Context, repository string) (BlueprintRevision, bool, error) {
	return readBlueprint(s.db.QueryRowContext(ctx, blueprintSelect+` WHERE repository=? ORDER BY revision DESC LIMIT 1`, repository))
}

// BlueprintAt never substitutes the latest revision for a missing binding.
func (s *Store) BlueprintAt(ctx context.Context, repository string, revision int64) (BlueprintRevision, bool, error) {
	return readBlueprint(s.db.QueryRowContext(ctx, blueprintSelect+` WHERE repository=? AND revision=?`, repository, revision))
}

const blueprintSelect = `SELECT repository, revision, parent, source, declaration, spec_hash FROM blueprint_revisions`

func readBlueprint(row *sql.Row) (BlueprintRevision, bool, error) {
	var r BlueprintRevision
	err := row.Scan(&r.Repository, &r.Revision, &r.Parent, &r.Source, &r.Declaration, &r.SpecHash)
	if errors.Is(err, sql.ErrNoRows) {
		return BlueprintRevision{}, false, nil
	}
	if err != nil {
		return BlueprintRevision{}, false, fmt.Errorf("reading blueprint: %w", err)
	}
	if r.SpecHash != blueprintHash(r.Declaration) {
		return BlueprintRevision{}, false, errors.New("stored blueprint declaration does not match its fingerprint")
	}
	return r, true, nil
}
