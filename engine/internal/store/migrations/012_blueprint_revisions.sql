-- The highest revision in a repository is the published head. A checkout
-- pins a specific revision and never follows this head implicitly.
CREATE TABLE blueprint_revisions (
    repository  TEXT NOT NULL CHECK (length(repository) > 0),
    revision    INTEGER NOT NULL CHECK (revision > 0),
    parent      INTEGER NOT NULL CHECK (parent = revision - 1),
    source      TEXT NOT NULL CHECK (length(source) > 0),
    declaration TEXT NOT NULL CHECK (json_valid(declaration) AND json_type(declaration) = 'object'),
    spec_hash   TEXT NOT NULL CHECK (length(spec_hash) = 64),
    PRIMARY KEY (repository, revision)
) STRICT, WITHOUT ROWID;

CREATE TRIGGER blueprint_no_update BEFORE UPDATE ON blueprint_revisions
BEGIN
    SELECT RAISE(ABORT, 'published blueprint revisions are immutable');
END;

CREATE TRIGGER blueprint_no_delete BEFORE DELETE ON blueprint_revisions
BEGIN
    SELECT RAISE(ABORT, 'published blueprint revisions are immutable');
END;

-- SQLite's INSERT OR REPLACE can bypass delete triggers.
CREATE TRIGGER blueprint_no_replace BEFORE INSERT ON blueprint_revisions
WHEN EXISTS (SELECT 1 FROM blueprint_revisions
             WHERE repository = NEW.repository AND revision = NEW.revision)
BEGIN
    SELECT RAISE(ABORT, 'published blueprint revisions are immutable');
END;
