package store

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestBlueprintRevisionMigration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ledger.db")
	db := openRawBase(t, path)
	if err := ensureSchemaTable(db); err != nil {
		t.Fatal(err)
	}
	for _, m := range registry.all() {
		if m.Version >= 12 {
			break
		}
		if err := applyMigration(db, m); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec(addRootSQL, "demo", nowString()); err != nil {
		t.Fatal(err)
	}
	closeDB(t, db, "v11 ledger")
	ro, err := OpenReadOnly(path)
	if err != nil {
		t.Fatal(err)
	}
	if schemaObjectExists(t, ro.DB(), "blueprint_revisions") {
		t.Error("read-only open migrated the database")
	}
	if err := ro.Close(); err != nil {
		t.Fatal(err)
	}
	s := mustOpenPath(t, path, "pre-blueprint database")
	requireSchemaObjects(t, s.DB(), "blueprint_revisions", "blueprint_no_update", "blueprint_no_delete", "blueprint_no_replace")
	if roots, err := s.Roots(); err != nil || len(roots) != 1 || roots[0] != "demo" {
		t.Fatalf("roots after migration: %v, %v", roots, err)
	}
}

func TestBlueprintRevisionCannotBeRewritten(t *testing.T) {
	db := openTemp(t).DB()
	const row = `INTO blueprint_revisions VALUES ('repo',1,0,'manifest','{"services":[]}',?)`
	if _, err := db.Exec("INSERT "+row, strings.Repeat("a", 64)); err != nil {
		t.Fatal(err)
	}
	for _, query := range []string{
		"UPDATE blueprint_revisions SET source='changed'",
		"DELETE FROM blueprint_revisions",
		"INSERT OR REPLACE INTO blueprint_revisions SELECT * FROM blueprint_revisions",
	} {
		if _, err := db.Exec(query); err == nil || !strings.Contains(err.Error(), "immutable") {
			t.Fatalf("%s: %v", query, err)
		}
	}
}
