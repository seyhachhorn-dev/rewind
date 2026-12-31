# Database Design

Rewind keeps a small SQLite **metadata database** that indexes workspaces and
snapshots. It holds no file content: snapshot content lives in the
content-addressable [blob store](STORAGE_DESIGN.md), and every snapshot's
full record is its **manifest**, which is itself a blob.

Source: [`internal/storage/metadata`](../internal/storage/metadata/)
(`metadata.go` and `migrations/*.sql`).

Related: [STORAGE_DESIGN.md](STORAGE_DESIGN.md) · [LLD.md](LLD.md) ·
[HLD.md](HLD.md) · [SECURITY.md](SECURITY.md)

## Why SQLite

| Requirement | How SQLite meets it |
|---|---|
| Local-first, offline | Embedded library, no server process, nothing to install or start |
| One user, one machine | A single file (`metadata.db`) in the private data directory |
| Crash safety | ACID transactions; a snapshot is either fully indexed or absent |
| Concurrent CLI processes | WAL mode plus a busy timeout. Writers are serialized; readers are not blocked |
| Static, portable binary | `modernc.org/sqlite` is a pure-Go translation of SQLite, so `CGO_ENABLED=0` builds work and no C toolchain is needed |

The trade-off of the pure-Go driver is a larger binary and somewhat slower
queries than cgo SQLite (`mattn/go-sqlite3`). That does not matter at Rewind's
query volume: a handful of statements per command.

## Why metadata only

- **Content is large and immutable.** It belongs in content-addressed blobs,
  where identical content is stored once and verified by its hash. Putting it
  in SQLite would bloat the database, slow down vacuuming, and give up
  deduplication across snapshots and workspaces.
- **The manifest is the source of truth.** The `snapshots` row stores only
  what `list` and `status` need (name, time, counts, Git summary) plus
  `manifest_hash`. Everything else is read from the manifest blob, whose hash
  is verified on every load.
- **The index can be rebuilt in principle.** Every field in `snapshots` and
  `snapshot_blobs` can be derived from manifests. ⏳ Planned: no rebuild
  command exists yet, so losing `metadata.db` today means losing the index
  of snapshots, even though their blobs are still on disk.

## Schema

The schema is derived from the two migrations in
`internal/storage/metadata/migrations/`. Migration `0002` added the `kind`
column.

```mermaid
erDiagram
    workspaces ||--o{ snapshots : "has"
    snapshots ||--o{ snapshot_blobs : "references"

    workspaces {
        TEXT id PK "128-bit random, 32 hex chars"
        TEXT root UK "canonical absolute path"
        TEXT created_at "fixed-width UTC"
    }
    snapshots {
        TEXT id PK "128-bit random, 32 hex chars"
        TEXT workspace_id FK "workspaces.id, ON DELETE CASCADE"
        TEXT name "UNIQUE with workspace_id"
        TEXT created_at "fixed-width UTC"
        TEXT status "complete or partial"
        TEXT manifest_hash "SHA-256 of manifest blob"
        INTEGER file_count
        INTEGER total_bytes
        TEXT git_head "empty if none"
        TEXT git_branch "empty if detached or none"
        TEXT kind "user or recovery (0002)"
    }
    snapshot_blobs {
        TEXT snapshot_id PK,FK "snapshots.id, ON DELETE CASCADE"
        TEXT hash PK "SHA-256 hex"
    }
```

### `workspaces`

| Column | Type | Constraints | Meaning |
|---|---|---|---|
| `id` | TEXT | PRIMARY KEY | Random 128-bit ID (32 hex chars), generated on registration |
| `root` | TEXT | NOT NULL, UNIQUE | Canonical (absolute, symlink-free) workspace root path |
| `created_at` | TEXT | NOT NULL | Registration time (see [Time format](#time-format)) |

A workspace is registered by `rewind init`, and on first use by any
workspace command if it is missing (e.g. a workspace initialized before the
registry existed, or a reset data directory). Concurrent registration uses
`INSERT … ON CONFLICT (root) DO NOTHING` and then re-reads the row.

### `snapshots`

| Column | Type | Constraints | Meaning |
|---|---|---|---|
| `id` | TEXT | PRIMARY KEY | Random 128-bit ID; also the manifest's `id` |
| `workspace_id` | TEXT | NOT NULL, REFERENCES `workspaces(id)` ON DELETE CASCADE | Owning workspace |
| `name` | TEXT | NOT NULL, UNIQUE (`workspace_id`, `name`) | User-chosen or generated (`recovery-YYYYMMDD-HHMMSS[-N]`) |
| `created_at` | TEXT | NOT NULL | Capture time |
| `status` | TEXT | NOT NULL, CHECK IN ('complete', 'partial') | `partial` means some files could not be captured faithfully |
| `manifest_hash` | TEXT | NOT NULL | Blob hash of the manifest |
| `file_count` | INTEGER | NOT NULL | Captured files and symlinks |
| `total_bytes` | INTEGER | NOT NULL | Sum of captured file sizes |
| `git_head` | TEXT | NOT NULL DEFAULT '' | HEAD commit, empty outside Git or before the first commit |
| `git_branch` | TEXT | NOT NULL DEFAULT '' | Branch, empty when detached |
| `kind` | TEXT | NOT NULL DEFAULT 'user', CHECK IN ('user', 'recovery') | Added by `0002`; recovery snapshots are created automatically by restore |

### `snapshot_blobs`

| Column | Type | Constraints | Meaning |
|---|---|---|---|
| `snapshot_id` | TEXT | NOT NULL, REFERENCES `snapshots(id)` ON DELETE CASCADE | Referencing snapshot |
| `hash` | TEXT | NOT NULL | Referenced blob (64 lowercase hex chars) |

- **Primary key:** (`snapshot_id`, `hash`). The table is `WITHOUT ROWID`, so the
  primary key *is* the storage order and there is no hidden rowid column.
- **Rows per snapshot:** every blob the snapshot references. That covers file
  contents, staged Git blobs, service provider blobs (e.g. PostgreSQL dumps)
  and the manifest blob itself. Rows are inserted with `INSERT OR IGNORE`, so
  duplicates collapse.
- **Purpose:** this is the reference set that ⏳ planned garbage collection will
  use. A blob no row references is unreachable.

### Indexes

| Index | Columns | Serves |
|---|---|---|
| `snapshots_by_workspace` | (`workspace_id`, `created_at`) | `ListSnapshots` (newest first) and `status` |
| `snapshot_blobs_by_hash` | (`hash`) | Planned GC reachability checks ("is this hash still referenced?") |
| implicit | `workspaces.root` UNIQUE | `WorkspaceByRoot` |
| implicit | `snapshots` UNIQUE (`workspace_id`, `name`) | Name lookup and the duplicate-name check |

## Connection settings

`metadata.Open` builds the DSN with these pragmas:

| Setting | Value | Why |
|---|---|---|
| `foreign_keys` | `1` | SQLite does not enforce `REFERENCES` or `ON DELETE CASCADE` unless enabled per connection |
| `busy_timeout` | `5000` ms | A second `rewind` process waits for the write lock instead of failing immediately |
| `journal_mode` | `WAL` | Readers (e.g. `list`) are not blocked by a writer |
| `synchronous` | `FULL` | Durability over speed. Metadata writes are rare, and losing a committed snapshot row would orphan its blobs |
| `_txlock` | `immediate` | `BEGIN IMMEDIATE` takes the write lock at transaction start, avoiding `SQLITE_BUSY` deadlocks when two connections both try to upgrade a read transaction |

## Transactions

| Operation | Transaction scope |
|---|---|
| `CreateSnapshot` | One transaction: insert the `snapshots` row and all its `snapshot_blobs` rows. A duplicate name is reported as `ErrNameTaken`. |
| `DeleteSnapshot` | A single `DELETE` on `snapshots`; `snapshot_blobs` rows go with it by cascade. Blob files stay on disk (see [STORAGE_DESIGN.md](STORAGE_DESIGN.md#garbage-collection)). |
| `EnsureWorkspace` | A single idempotent insert plus a re-read. |
| Each migration | Its own transaction: run the SQL file, then `PRAGMA user_version = N`, then commit. |

The snapshot row is written **last** in a save. Content blobs and the manifest
blob are stored first, so a crash before the commit leaves only unreferenced
blobs, never a row that points at missing content.

## Identifiers and lookup

- **IDs:** `NewID()` returns 16 bytes from `crypto/rand`, hex-encoded (32 chars).
  Users see the first 12 characters (`ShortID`).
- **Snapshot references** (`FindSnapshot`) resolve in this order:
  1. an exact **name** match within the workspace;
  2. otherwise, if the reference is at least **4 hex characters**, an ID-prefix
     match (case-insensitive). Two matches give `ErrAmbiguous`;
  3. otherwise `ErrNotFound`. The CLI wraps this with "Did you mean …?"
     suggestions based on edit distance.
- Lookups are always scoped to one workspace. A snapshot from another
  workspace is never found, even with its exact ID.

## Time format

Timestamps are stored as fixed-width UTC strings using the layout
`2006-01-02T15:04:05.000000000Z`. A fixed width makes lexical order equal
chronological order, so `ORDER BY created_at` is correct on TEXT columns.

## Data integrity rules

- `status` and `kind` are constrained by `CHECK`.
- Snapshot names are unique per workspace (enforced by the database), and
  validated by the snapshot engine as `^[A-Za-z0-9][A-Za-z0-9._-]{0,99}$`.
- `manifest_hash` is never trusted blindly. `snapshot.Engine.Load` reads the
  blob with hash verification, validates the manifest, and checks that the
  manifest's `id` matches the row's `id`.
- Deleting a workspace row (not exposed by the CLI today) would cascade to its
  snapshots and their blob references.

## Migration strategy

- Migrations are numbered SQL files (`NNNN_description.sql`), embedded in the
  binary with `//go:embed`, and applied in lexical order.
- The applied version is SQLite's `PRAGMA user_version`. On open, files whose
  number exceeds `user_version` are applied, each in its own transaction.
- A database whose `user_version` is **newer** than the number of embedded
  migrations is refused with an "upgrade rewind" error. That prevents an old
  binary from writing to a schema it does not understand.

### Adding a migration (contributor how-to)

1. Create `internal/storage/metadata/migrations/0003_<description>.sql`. Never
   edit a migration that has been released.
2. Prefer additive changes (`ADD COLUMN … DEFAULT …`, new tables, new indexes),
   so existing rows stay valid.
3. Update `snapshotColumns`, `scanSnapshot`, and the `INSERT` in `metadata.go`
   if you add a `snapshots` column.
4. Update the expected `user_version` in `TestMigrationsAreIdempotent`, and add
   a test for the new behavior.
5. Document the change in this file and in the ER diagram.

## Known limitations

| Limitation | Impact | Status |
|---|---|---|
| `snapshot_blobs.hash` stores 64-char hex text | About 9 MB of index for ~40k rows (two 20k-file snapshots) | ⏳ Planned: store 32-byte binary hashes |
| Workspace identity is keyed by root path | Moving or renaming a project registers a new workspace; old snapshots are orphaned in the index | ⏳ Planned: a `relink` command |
| No index rebuild from manifests | A lost or corrupted `metadata.db` loses the snapshot index | ⏳ Planned |
| No CLI for removing workspaces | Stale workspace rows accumulate | ⏳ Planned |
