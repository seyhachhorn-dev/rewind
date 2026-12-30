# Storage Design

```text
$XDG_DATA_HOME/rewind/              (0700)
├── metadata.db                     SQLite index (WAL mode)
├── blobs/ab/abcdef…                content-addressed blobs (0400)
└── temporary/                      in-progress writes, same filesystem
$XDG_STATE_HOME/rewind/
└── <workspace-id>.lock             flock(2) per-workspace locks
```

## Blobs

- Named by the SHA-256 of their **uncompressed** content. Identical content
  is stored once, across all snapshots and all workspaces.
- Write path: stream to `temporary/` while hashing → fsync → chmod 0400 →
  `link(2)` into `blobs/xx/` → fsync the shard directory. `EEXIST` means
  the content is already stored (deduplicated). A crash leaves at most a
  stray temp file, never a partial blob under a valid name.
- Hashes read from manifests are validated (64 lowercase hex) before being
  turned into paths, so a crafted manifest cannot cause path traversal.
- Read path: `ReadAll` verifies the hash (used for manifests); `Verify`
  re-hashes on demand (`rewind inspect --verify`).

## Manifests

A snapshot's manifest is a JSON blob listing every captured file (path,
type, mode, size, hash or symlink target, mtime), skipped paths (names
only, never content), Git state (HEAD, branch, per-path staged/unstaged
status, and the hash of each staged blob), and warnings.

The manifest is the **source of truth**. SQLite is an index over manifests,
so it could be rebuilt from them. Manifests are validated on encode and
decode: paths must be clean, relative, and free of `..`. Restore will rely on
this, in addition to its own `os.Root` confinement.

`format` is versioned. Readers accept older formats and reject newer ones
with an "upgrade rewind" error.

## Metadata (SQLite)

| Table | Purpose |
|---|---|
| `workspaces` | random ID ↔ canonical root path |
| `snapshots` | index row per snapshot: name (unique per workspace), status, manifest hash, counts, Git summary |
| `snapshot_blobs` | every blob each snapshot references; the basis for garbage collection |

Schema migrations are embedded SQL files applied in order and tracked with
`PRAGMA user_version`. A database newer than the binary is refused.

## Save ordering (crash safety)

1. Acquire the workspace lock (non-blocking; fails fast if held).
2. Store staged Git blobs and file blobs.
3. Store the manifest blob.
4. Insert the snapshot row and its blob references in **one transaction**.

A crash before step 4 leaves only unreferenced blobs. A snapshot row never
points at missing content.

## Capture is sequential, not atomic

Files are read one at a time. Each file is hashed, then copied only if the
hash is new. If its size or hash changes between the reads, the stored copy
is kept, a warning is recorded, and the snapshot is marked `partial`.
Rewind never claims a point-in-time-consistent snapshot.

## Known limitations (addressed in Phase 6)

Measured on 20,000 small files (7 MB of content):

- **Small-file overhead.** One file per blob costs a full filesystem block
  (4 KiB on ext4). That's 86 MB on disk for 7 MB of data. Fix: pack small
  blobs into pack files, as Git and restic do.
- **Manifest size.** About 3.5 MB of uncompressed JSON per 20k-file snapshot,
  stored in full for every snapshot. Fix: zstd compression; later,
  possibly tree-structured manifests that share unchanged subtrees.
- **Index size.** `snapshot_blobs` stores hex hashes (about 9 MB for 40k
  rows). Fix: store 32-byte binary hashes.
- **No garbage collection yet.** `rewind delete` removes the index entry.
  Blobs no longer referenced stay on disk until `rewind gc` exists. GC must
  take a store-wide lock so it cannot delete blobs written by an in-flight
  save that has not committed yet.
- **Re-hashing every file on every save.** Cost is O(total bytes). Fix: a
  stat cache keyed on (path, size, mtime, ctime, inode).
