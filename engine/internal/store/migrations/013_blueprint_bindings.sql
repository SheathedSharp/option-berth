-- One explicit pin per physical checkout. Publishing never writes this table.
CREATE TABLE blueprint_bindings (
    repository TEXT NOT NULL,
    checkout   TEXT NOT NULL CHECK (length(checkout) > 0),
    revision   INTEGER NOT NULL,
    generation INTEGER NOT NULL CHECK (generation > 0),
    PRIMARY KEY (repository, checkout),
    FOREIGN KEY (repository, revision) REFERENCES blueprint_revisions(repository, revision)
) STRICT, WITHOUT ROWID;
