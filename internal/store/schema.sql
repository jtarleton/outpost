-- Outpost local state. Lives at .ddev/outpost/state.db, outside Drupal's
-- database, because a pull overwrites Drupal's database (and prod's state
-- tables would otherwise report prod's values).

PRAGMA journal_mode = WAL;
PRAGMA foreign_keys = ON;

-- One row per operation (pull, undo). name is deterministic and written
-- before any step runs, so a crash leaves a record the next start marks
-- interrupted rather than an invisible half-import.
CREATE TABLE IF NOT EXISTS ops (
    id           INTEGER PRIMARY KEY,
    name         TEXT    NOT NULL UNIQUE,
    kind         TEXT    NOT NULL,              -- pull | undo
    source       TEXT    NOT NULL DEFAULT '',
    actor        TEXT    NOT NULL,              -- cli | web | drupal:<user>
    request      TEXT    NOT NULL DEFAULT '{}', -- JSON
    plan         TEXT    NOT NULL DEFAULT '[]', -- JSON ordered steps
    state        TEXT    NOT NULL,
    step         TEXT    NOT NULL DEFAULT '',
    error        TEXT    NOT NULL DEFAULT '',
    snapshot_id  INTEGER REFERENCES snapshots(id),
    started_at   TEXT    NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
    finished_at  TEXT
);
CREATE INDEX IF NOT EXISTS ops_state ON ops(state);

CREATE TABLE IF NOT EXISTS op_steps (
    op_id        INTEGER NOT NULL REFERENCES ops(id) ON DELETE CASCADE,
    seq          INTEGER NOT NULL,
    step         TEXT    NOT NULL,
    state        TEXT    NOT NULL,              -- running | succeeded | failed | skipped
    detail       TEXT    NOT NULL DEFAULT '{}',
    started_at   TEXT    NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
    finished_at  TEXT,
    PRIMARY KEY (op_id, seq)
);

-- The operation log, shaped like Stagecoach's.
CREATE TABLE IF NOT EXISTS audit (
    id      INTEGER PRIMARY KEY,
    actor   TEXT NOT NULL,
    action  TEXT NOT NULL,
    target  TEXT NOT NULL DEFAULT '',
    detail  TEXT NOT NULL DEFAULT '{}',
    at      TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now'))
);

CREATE TABLE IF NOT EXISTS snapshots (
    id          INTEGER PRIMARY KEY,
    path        TEXT    NOT NULL UNIQUE,        -- relative to the state dir
    bytes       INTEGER NOT NULL DEFAULT 0,
    op_id       INTEGER REFERENCES ops(id),
    git_head    TEXT    NOT NULL DEFAULT '',
    git_branch  TEXT    NOT NULL DEFAULT '',
    -- The local_db record describing what this snapshot holds, so undo can
    -- put provenance back along with the data. NULL: unknown provenance.
    local_db    TEXT,
    created_at  TEXT    NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
    deleted_at  TEXT
);

-- What the local database holds right now. Singleton (id = 1).
CREATE TABLE IF NOT EXISTS local_db (
    id              INTEGER PRIMARY KEY CHECK (id = 1),
    source          TEXT NOT NULL,
    bucket          TEXT NOT NULL DEFAULT '',
    backup_key      TEXT NOT NULL,
    backup_time     TEXT NOT NULL,
    backup_time_src TEXT NOT NULL DEFAULT '',
    backup_sha      TEXT NOT NULL DEFAULT '',
    backup_release  TEXT NOT NULL DEFAULT '',
    backup_ref      TEXT NOT NULL DEFAULT '',
    sha_probe       TEXT NOT NULL DEFAULT '',
    sha_confidence  TEXT NOT NULL DEFAULT 'unknown',
    sha_reason      TEXT NOT NULL DEFAULT '',
    sanitized       INTEGER NOT NULL DEFAULT 0,
    op_id           INTEGER REFERENCES ops(id),
    at              TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now'))
);

-- What the local files setup reflects right now. Singleton (id = 1).
CREATE TABLE IF NOT EXISTS local_files (
    id         INTEGER PRIMARY KEY CHECK (id = 1),
    source     TEXT NOT NULL,
    strategy   TEXT NOT NULL,
    location   TEXT NOT NULL DEFAULT '',      -- proxy origin or s3://bucket/prefix
    objects    INTEGER NOT NULL DEFAULT 0,
    op_id      INTEGER REFERENCES ops(id),
    at         TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now'))
);
