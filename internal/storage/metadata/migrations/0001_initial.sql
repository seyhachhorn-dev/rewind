-- Workspaces are identified by a random ID; root is their current
-- canonical path. Snapshot content lives in the blob store; this database
-- is an index over it.
CREATE TABLE workspaces (
    id         TEXT PRIMARY KEY,
    root       TEXT NOT NULL UNIQUE,
    created_at TEXT NOT NULL
);

CREATE TABLE snapshots (
    id            TEXT PRIMARY KEY,
    workspace_id  TEXT NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    name          TEXT NOT NULL,
    created_at    TEXT NOT NULL,
    status        TEXT NOT NULL CHECK (status IN ('complete', 'partial')),
    manifest_hash TEXT NOT NULL,
    file_count    INTEGER NOT NULL,
    total_bytes   INTEGER NOT NULL,
    git_head      TEXT NOT NULL DEFAULT '',
    git_branch    TEXT NOT NULL DEFAULT '',
    UNIQUE (workspace_id, name)
);

CREATE INDEX snapshots_by_workspace ON snapshots (workspace_id, created_at);

-- Every blob a snapshot references (files, staged content, manifest).
-- Garbage collection deletes blobs that no row references.
CREATE TABLE snapshot_blobs (
    snapshot_id TEXT NOT NULL REFERENCES snapshots(id) ON DELETE CASCADE,
    hash        TEXT NOT NULL,
    PRIMARY KEY (snapshot_id, hash)
) WITHOUT ROWID;

CREATE INDEX snapshot_blobs_by_hash ON snapshot_blobs (hash);
