# Storage Design

This document describes how Rewind stores snapshot data on disk: the
directory layout, the content-addressable blob store, manifests,
deduplication, crash safety, and integrity verification. It separates what
is implemented today from planned improvements.

Related: [DATABASE_DESIGN.md](DATABASE_DESIGN.md) (metadata database) ·
[SECURITY.md](SECURITY.md) · [LLD.md](LLD.md) · [HLD.md](HLD.md) ·
[ROADMAP.md](ROADMAP.md)

## Summary

| Mechanism | Status |
|---|---|
| XDG directory layout, private permissions | ✅ Implemented |
| Content-addressable blob store (SHA-256) | ✅ Implemented |
| Cross-snapshot and cross-workspace deduplication | ✅ Implemented |
| Crash-safe blob writes and save ordering | ✅ Implemented |
| Validated, versioned JSON manifests | ✅ Implemented |
| Integrity verification (on load, before restore, on demand) | ✅ Implemented |
| Recovery snapshots before restore | ✅ Implemented |
| Compression | ⏳ Planned |
| Pack files for small blobs | ⏳ Planned |
| Garbage collection | ⏳ Planned |
| Retention policies | ⏳ Planned |
| Stat cache to skip re-hashing unchanged files | ⏳ Planned |
| Encryption at rest | ⏳ Planned (see [SECURITY.md](SECURITY.md#encryption-strategy)) |

## Directory layout

Rewind follows the XDG Base Directory Specification
([`internal/xdg`](../internal/xdg/xdg.go)). Relative values in `XDG_*`
variables are ignored, as the spec requires.

```text
$XDG_DATA_HOME/rewind/            default ~/.local/share/rewind     (0700)
├── metadata.db                   SQLite metadata database (WAL mode)
├── metadata.db-wal, -shm         SQLite WAL files
├── blobs/                        (0700)
│   └── ab/                       shard: first two hex chars of the hash (0700)
│       └── abcdef0123…           one blob, named by its full SHA-256 (0400)
└── temporary/                    in-progress blob writes, same filesystem (0700)

$XDG_STATE_HOME/rewind/           default ~/.local/state/rewind     (0700)
└── <workspace-id>.lock           flock(2) lock file per workspace (0600)

$XDG_CONFIG_HOME/rewind/          resolved, not used yet (global config is planned)
$XDG_CACHE_HOME/rewind/           resolved, not used yet

<project>/.rewind/config.yaml     per-workspace settings, safe to commit (0644)
```

- **The data and state directories are created with mode 0700.** If an existing
  directory is accessible by group or other users, Rewind **refuses to run**
  rather than silently changing its permissions (`xdg.EnsurePrivateDir`).
- **Snapshot data is never written inside the project.** `rewind init` refuses
  workspace roots that contain the data directory or lie inside it.
- **`.rewind/` holds only settings.** It is never captured or restored (see
  [SECURITY.md](SECURITY.md#workspace-isolation)).

## Content-addressable blob store

Source: [`internal/storage/blob`](../internal/storage/blob/blob.go).

Every blob is named by the **SHA-256 of its uncompressed content**. The same
content always has the same name, so it is stored once no matter how many
snapshots or workspaces reference it. Corruption is detectable by re-hashing.

### Write path (`Store.Put`)

```mermaid
flowchart LR
    A["Reader (file, git object, pg_dump stream)"] --> B["Create temp file<br/>in temporary/"]
    B --> C["Copy while hashing<br/>(io.MultiWriter)"]
    C --> D["chmod 0400, fsync"]
    D --> E{"link(2) to<br/>blobs/ab/abcd…"}
    E -- created --> F["fsync shard dir<br/>Ref.New = true"]
    E -- EEXIST --> G["Already stored<br/>(deduplicated)"]
    F --> H["Remove temp name"]
    G --> H
```

- **`temporary/` is on the same filesystem as `blobs/`,** so `link(2)` works and
  is atomic.
- **`link(2)` fails with `EEXIST` instead of overwriting.** "Is it already
  stored?" and "store it" therefore happen in one atomic step, even with
  concurrent writers.
- **A crash at any point leaves at most a stray file in `temporary/`,** never a
  partial blob under a valid name.

### Hash validation

Hashes come from manifests on disk, so they are untrusted input. `ValidHash`
requires exactly 64 lowercase hex characters before a hash is turned into a
path. A crafted manifest therefore cannot reference `../../etc/passwd`.

### Reading and verification

| Function | Behavior | Used by |
|---|---|---|
| `Open` | Raw reader, no verification | Restore streams (hash re-checked while copying) |
| `ReadAll` | Reads fully and verifies the hash; returns `ErrCorrupt` on mismatch | Manifests |
| `Verify` | Re-hashes on demand; returns `ErrNotFound` or `ErrCorrupt` | `inspect --verify`, pre-restore checks |
| `Has`, `Size` | Existence and size | Dedup fast path, save statistics |

## File capture and deduplication

Source: [`internal/provider/filesystem`](../internal/provider/filesystem/filesystem.go).

Capture has two steps:
- **`Scan`** decides what to capture and reads no content.
- **`Store`** stores content in the blob store.

`diff` reuses `Scan` with hashing only (`Hash`), so it never writes.

For each file, `Store`:

1. **Hashes the file** (one read) through an `os.Root`.
2. **Skips the write if the store already has that hash.** Unchanged files cost
   one read and no writes.
3. **Otherwise reopens and streams the file into `Put`.** If the hash from step
   1 differs from `Put`'s, or the size changed since `Scan`, the file changed
   during capture. A warning is recorded and the snapshot is marked `partial`.
   The stored blob is still self-consistent.

**Deduplication behavior:**

| Content | Deduplicated? |
|---|---|
| Identical files within a snapshot | Yes |
| Unchanged files across snapshots | Yes (measured: second save of 20,000 files wrote 0 bytes) |
| Identical files across workspaces | Yes (one store per user) |
| Staged Git blobs | Yes |
| PostgreSQL dumps | **No**: custom-format dumps embed a timestamp, so every save stores a new dump |
| Manifests | Rarely: they contain the snapshot ID and time |

## Manifests

Source: [`internal/manifest`](../internal/manifest/manifest.go).

A manifest is a JSON document stored as a blob. It is the **source of truth**
for a snapshot; the metadata database is an index over manifests.

| Field | Content |
|---|---|
| `format` | Format version (currently `1`). Older formats are accepted; newer ones are refused with "upgrade rewind" |
| `id`, `name`, `workspace`, `created_at`, `tool` | Identity, canonical root at capture time, rewind version |
| `status` | `complete` or `partial` |
| `files[]` | `path` (relative, slash-separated), `type` (`file`/`symlink`), `mode` (permission bits only), `size`, `hash` (files) or `target` (symlinks), `mtime`, `sensitive` |
| `skipped[]` | Paths not captured and why: `sensitive`, `too_large`, `special`, `unreadable`. Paths only, never content |
| `git` | Repo root, prefix, HEAD, branch, upstream, ahead/behind, and per-path staged/unstaged status with the staged blob's hash |
| `providers` | Opaque JSON section per service provider (`docker`, `postgres`) |
| `provider_blobs` | Blob hashes each provider's state references (e.g. dumps) |
| `warnings[]` | Human-readable capture warnings |

- **Deterministic:** `Sort()` puts every list in canonical order before
  encoding. JSON map keys (`providers`) are sorted by the encoder.
- **Validated on encode and decode:**
  - paths must be clean, relative, NUL-free and must not contain `..`, unique,
    and sorted
  - modes must be permission bits only
  - hashes must be valid
  - symlinks must have targets
  - provider names must match `^[a-z][a-z0-9_-]{0,31}$`, and provider state must
    be valid JSON
  - `provider_blobs` may only name providers that have a state section

  Restore relies on this validation in addition to its own `os.Root`
  confinement.
- **Forward-compatible for providers:** readers ignore unknown provider
  sections, so adding a provider does not change the format version.

## Save ordering (crash safety)

```mermaid
sequenceDiagram
    participant E as snapshot.Engine
    participant L as lock (flock)
    participant B as Blob store
    participant D as Metadata DB
    E->>L: Acquire <workspace-id>.lock (non-blocking)
    E->>D: Name already taken? (fail fast)
    E->>B: Put staged Git blobs
    E->>B: Put file blobs (dedup)
    E->>B: Put provider blobs (e.g. pg_dump stream)
    E->>B: Put manifest blob
    E->>D: BEGIN, INSERT snapshot + snapshot_blobs, COMMIT
    E->>L: Release
```

A crash before the commit leaves only unreferenced blobs, which planned
garbage collection will reclaim. A crash can never produce a snapshot row
that points at missing content.

**Capture is sequential, not atomic.** Files are read one at a time, and
databases and containers are captured at their own moments. Rewind never
claims a point-in-time-consistent snapshot across files, Git, services and
databases.

## Atomic writes outside the blob store

| Where | Mechanism |
|---|---|
| `rewind init` writing `.rewind/config.yaml` | `fsutil.CreateFileAtomic`: temp file, fsync, `link(2)` (never overwrites an existing config), fsync directory |
| Restore writing workspace files | Temp file `.rewind-tmp-<random>` in the target directory via `os.Root`, hash verified while copying, `chmod`, fsync, then `rename(2)` over the target, then fsync the directory. Symlinks are created at a temp name and renamed too. Scans ignore leftover `.rewind-tmp-*` files. |
| PostgreSQL restore | Restore into a temporary database, swap by `ALTER DATABASE … RENAME` (see [SECURITY.md](SECURITY.md#database-restoration-restrictions)) |

## Integrity verification

| When | What is verified |
|---|---|
| Every manifest load | Manifest blob hash (`ReadAll`), manifest structure (`Validate`), `id` matches the index row |
| `rewind inspect --verify` | Every blob the manifest references, re-hashed. Exits non-zero on failure |
| Before any restore change | Every file blob the plan will write, plus every provider blob of each provider being restored. Any failure aborts with nothing changed (`ErrIntegrity`) |
| While restoring a file | The content is hashed while it is copied to the temp file, and compared before the rename |
| After restore | Every changed path is re-inspected against the snapshot; databases are checked by table names and row counts |

## Recovery snapshots

Before changing anything, restore saves a **recovery snapshot** of the current
state (`kind = recovery`, name `recovery-YYYYMMDD-HHMMSS[-N]`). It is an
ordinary snapshot, so `rewind restore recovery-…` undoes a restore.

- **Paths the restore will overwrite or delete are force-included** through
  anchored, metacharacter-escaped patterns (`pathmatch.Literal`). That covers
  paths the current rules would skip, such as a file that is excluded *now* but
  was captured *then*.
- **After saving, `uncovered()` checks** that the recovery manifest holds the
  exact planned-for content of every such path. If not, the restore aborts with
  nothing changed (`ErrRecoveryIncomplete`).
- **Providers being restored must be present** in the recovery manifest. For
  PostgreSQL this means a successful dump of the current database, so a
  database is never replaced without a backup.

## Deletion

`rewind delete` removes the snapshot's index row; its `snapshot_blobs` rows go
by cascade. **The blob files stay on disk** until garbage collection exists.
Deleting snapshots does not free disk space today.

## Compression ⏳ Planned

- **Algorithm:** Zstandard (good speed and ratio; pure-Go implementations exist).
- **Blob names stay the hash of the uncompressed content.** Compression changes
  only the on-disk encoding, so deduplication and verification semantics do not
  change.
- **On-disk format:** blobs need a self-describing encoding, e.g. a small magic
  header that distinguishes raw from zstd. Existing raw blobs must stay readable.
- **What to compress first:** manifests (highly compressible JSON, ~3.5 MB per
  20k-file snapshot today). Already-compressed content (images, archives, custom
  dumps) should be stored raw.

## Garbage collection ⏳ Planned

Design constraints for a future `rewind gc`:

1. **Store-wide lock.** Per-workspace locks are not enough, because the blob
   store is shared by all workspaces. GC must exclude concurrent saves and
   restores in *every* workspace.
2. **Mark from the index.** A blob is live if any `snapshot_blobs` row
   references it (index `snapshot_blobs_by_hash`).
3. **Grace period for in-flight saves.** A save writes blobs before committing
   its row. Unreferenced blobs newer than a grace period, and everything in
   `temporary/`, must be kept or handled carefully, so GC never deletes content
   a save is about to reference.
4. **Sweep in a separate pass,** and report reclaimed bytes. Blobs are 0400, so
   deletion requires write permission on the shard directory, not on the file.

## Retention ⏳ Planned

Rewind does not prune snapshots automatically. Planned policies include
keeping the last N recovery snapshots, age-based limits, and per-workspace size
budgets. The `kind` column already distinguishes recovery snapshots from user
snapshots, so they can be treated differently.

## Known limitations (measured)

Measured on 20,000 small files (7 MB of content):

| Limitation | Measurement | Planned fix |
|---|---|---|
| Small-file overhead: one file per blob costs a full filesystem block (4 KiB on ext4) | 86 MB on disk for 7 MB of content | Pack small blobs into pack files (as Git and restic do) |
| Manifest size: uncompressed JSON stored in full for every snapshot | ~3.5 MB per 20k-file snapshot | zstd compression; possibly tree-structured manifests that share unchanged subtrees |
| Index size: `snapshot_blobs` stores hex hashes | ~9 MB for 40k rows | Store 32-byte binary hashes |
| No garbage collection | `delete` frees no disk space | `rewind gc` (above) |
| Every save re-hashes every file | O(total bytes) per save; 20k small files ≈ 0.7 s | Stat cache keyed on (path, size, mtime, ctime, inode) |
| Database dumps are not deduplicated | One full dump per save per database | Retention policies; possibly plain-format dumps with compression |
