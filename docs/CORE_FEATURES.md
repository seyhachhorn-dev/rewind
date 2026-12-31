# Rewind: Core Features

This document describes each Rewind feature: the problem it solves, how it
behaves, how it is implemented, and its limits. For requirements see
[PRD.md](PRD.md). For design see [HLD.md](HLD.md) and [LLD.md](LLD.md).

Status labels: ✅ Implemented · 🟡 Partial · ⏳ Planned · 💡 Proposed.

## Status summary

| # | Feature | Status | Phase | Main packages |
|---|---|---|---|---|
| 1 | [Workspace initialization](#1-workspace-initialization) | ✅ Implemented | 1 | `workspace`, `config`, `cli` |
| 2 | [Workspace discovery](#2-workspace-discovery) | ✅ Implemented | 1–2 | `workspace` |
| 3 | [Git state inspection](#3-git-state-inspection) | ✅ Implemented | 2 | `provider/git` |
| 4 | [Snapshot creation](#4-snapshot-creation) | ✅ Implemented | 2 | `snapshot`, `provider/filesystem` |
| 5 | [Snapshot listing](#5-snapshot-listing) | ✅ Implemented | 2 | `cli`, `storage/metadata` |
| 6 | [Snapshot inspection](#6-snapshot-inspection) | ✅ Implemented | 2 | `cli`, `snapshot` |
| 7 | [Workspace comparison](#7-workspace-comparison) | ✅ Implemented | 3 | `diff` |
| 8 | [Safe restoration](#8-safe-restoration) | ✅ Implemented | 3 | `restore` |
| 9 | [Recovery checkpoints](#9-recovery-checkpoints) | ✅ Implemented | 3 | `restore`, `snapshot` |
| 10 | [Content-addressable storage](#10-content-addressable-storage) | ✅ Implemented | 2 | `storage/blob` |
| 11 | [Deduplication](#11-deduplication) | 🟡 Partial | 2 / 6 | `storage/blob`, `provider/filesystem` |
| 12 | [Docker integration](#12-docker-compose-integration) | ✅ Implemented | 4 | `provider/docker` |
| 13 | [Database snapshots](#13-database-snapshots-postgresql) | ✅ Implemented | 5 | `provider/postgres` |
| 14 | [Workspace context switching](#14-workspace-context-switching) | ⏳ Planned | 7 | none |
| 15 | [AI coding agent checkpoints](#15-ai-coding-agent-checkpoints) | 🟡 Partial | 8 | `cli` (manual workflow) |

---

## 1. Workspace initialization

**Problem.** Rewind needs to know which directory tree it manages and which
rules apply to it, without ever taking over a dangerously broad
directory.

**Description.** `rewind init` marks a directory as a workspace by creating
`.rewind/config.yaml`, registers the workspace in the metadata database,
and reports what it detected: Git, Compose files, and language ecosystems.

**Status.** ✅ Implemented

**Expected behavior.**

```bash
$ rewind init
Initialized Rewind workspace in /home/dev/shop

  Config:   .rewind/config.yaml
  Storage:  /home/dev/.local/share/rewind
  Git:      repository detected
  Compose:  compose.yaml
  Detected: Go (go.mod)
```

Running `init` again on a valid workspace prints *already initialized (no
changes made)*.

**Technical implementation.**
`internal/workspace/workspace.go` (`Init`, `checkSafeRoot`,
`checkExistingConfigDir`), `internal/workspace/detect.go`,
`internal/config/config.go` (`Default`, `Marshal`), and
`internal/fsutil/atomic.go` (`CreateFileAtomic` uses `link(2)`, so the
file is created atomically and is never overwritten).

**Dependencies.** XDG directories (`internal/xdg`) and the metadata
database (`internal/storage/metadata`).

**Acceptance criteria.**
- Refuses `/`, `$HOME` (including through a symlink), paths that overlap
  the data directory, nested workspaces, a symlinked `.rewind`, and a
  `.rewind` that is a file.
- Never overwrites an existing config. Reports an invalid existing config
  as an error.
- Refuses to run as root unless `REWIND_ALLOW_ROOT=1`.

**Limitations.** Only workspaces *above* the target are checked for
nesting, not workspaces below it. Config schema version 1 only.

## 2. Workspace discovery

**Problem.** Commands must work from any subdirectory and must always act
on the right workspace.

**Description.** Each command walks up from the current directory to the
nearest `.rewind/config.yaml`, using canonical (symlink-resolved) paths.
The workspace is registered on first use if needed.

**Status.** ✅ Implemented

**Expected behavior.**

```bash
$ cd internal/pkg && rewind status
Workspace: /home/dev/shop
...
$ cd /tmp && rewind status
rewind: not inside a rewind workspace (run 'rewind init')
```

**Technical implementation.** `workspace.FindRoot` and `canonicalDir` in
`internal/workspace/workspace.go`. `openWorkspace` in `internal/cli/env.go`
calls `metadata.EnsureWorkspace`.

**Dependencies.** Workspace initialization and the metadata database.

**Acceptance criteria.** Works from nested subdirectories. Outside a
workspace, commands fail with `ErrNotWorkspace`.

**Limitations.** Identity is keyed by the canonical root path. Moving a
project creates a new registration, and older snapshots stay with the old
path until a re-link command exists (⏳ Planned).

## 3. Git state inspection

**Problem.** Restoring files without knowing the Git context (branch,
HEAD, staged changes) loses important information and can mislead.

**Description.** The Git provider records branch, HEAD, upstream, and
ahead/behind counts, plus one entry per changed path with its staged and
unstaged status. It also stores the **staged content** of each staged file
as a blob, so staged and unstaged changes can be told apart. Git's ignore
rules decide which untracked files are captured.

**Status.** ✅ Implemented

**Expected behavior.**

```bash
$ rewind inspect before-agent
  Git:      main @ 05288c0 (1 staged, 1 unstaged)
  Upstream: origin/main (ahead 0, behind 0)

Git changes (staged/unstaged):
  .M  Makefile
  M.  README.md
```

**Technical implementation.** `internal/provider/git/git.go` runs the
`git` CLI: `rev-parse --show-toplevel --show-prefix`,
`status --porcelain=v2 -z --branch --untracked-files=no`,
`ls-files --others --ignored --exclude-standard --directory`, and
`cat-file blob`. Every call sets `-c core.fsmonitor=false`,
`GIT_OPTIONAL_LOCKS=0`, `GIT_TERMINAL_PROMPT=0`, and `LC_ALL=C`.

**Dependencies.** The `git` executable. Without it, Git state is skipped
with a warning.

**Acceptance criteria.** Handles repositories with no commits, detached
HEAD, renames, deletions, and workspaces in a repository subdirectory.
Never executes a repository's `core.fsmonitor` hook (tested).

**Limitations.** The Git index, refs, and HEAD are **recorded but never
restored**. Submodule contents are not captured through Git.

## 4. Snapshot creation

**Problem.** Developers need a cheap, reliable checkpoint of their working
state, including untracked work, without copying secrets or build output.

**Description.** `rewind save <name>` captures files, Git state, and the
state of every applicable service provider into a new snapshot.

**Status.** ✅ Implemented

**Expected behavior.** (Example output; the numbers are illustrative.)

```bash
$ rewind save before-migration
Saved snapshot "before-migration" (a8ab67851ead)

  Files:    29 (66.3 KiB, 64.1 KiB new)
  Git:      main @ 05288c0 (1 staged, 1 unstaged)
  Services: 1 of 1 running (db)
  Database: shop (1 tables, 500 rows, 2.1 KiB dump)
  Skipped:  1 sensitive (.env)
  Took:     713ms
```

**Technical implementation.** `snapshot.Engine.Save` in
`internal/snapshot/snapshot.go`:

1. Take the workspace lock.
2. Capture Git state and staged blobs.
3. `filesystem.Scan` decides what to capture.
4. `filesystem.Store` hashes each file and stores new content.
5. Service providers capture their state.
6. Store the manifest blob.
7. Insert the snapshot row and its blob references in one transaction.

Rules come from `internal/pathmatch` (gitignore-style patterns).

**Dependencies.** Blob store, metadata database, lock, Git and service
providers.

**Acceptance criteria.**
- Captures tracked and untracked files, file modes, and symlinks (target
  only).
- Skips `.git/`, `.rewind/`, ignored and excluded paths, sensitive paths,
  files above `max_file_size_mb` (default 100), sockets, FIFOs, and
  devices. Skipped paths are recorded by name only.
- A file that changes during capture is detected, and the snapshot is
  marked `partial` with a warning.
- A crash before the final transaction leaves no snapshot row, only
  unreferenced blobs.

**Limitations.** Capture is sequential, not atomic. Every file is re-hashed
on every save (no stat cache yet). Empty directories are not recorded.

## 5. Snapshot listing

**Problem.** Developers need to see the checkpoints they have.

**Description.** `rewind list` (alias `ls`) shows the workspace's
snapshots, newest first.

**Status.** ✅ Implemented

**Expected behavior.**

```bash
$ rewind list
ID            NAME                      CREATED              FILES  SIZE      GIT             STATUS    KIND
41b4cf665c0a  recovery-20261230-141057  2026-12-30 14:10:57  29     66.3 KiB  main @ 05288c0  complete  recovery
91d9dc287898  before-agent              2026-12-30 14:10:56  29     66.3 KiB  main @ 05288c0  complete  user
```

**Technical implementation.** `internal/cli/list.go` and
`metadata.ListSnapshots`.

**Dependencies.** Metadata database.

**Acceptance criteria.** Shows the kind (`user` / `recovery`) and the
status (`complete` / `partial`). Prints a hint when there are no
snapshots.

**Limitations.** There is no filtering or pagination.

## 6. Snapshot inspection

**Problem.** Before restoring, developers need to know what a snapshot
contains and whether it is intact.

**Description.** `rewind inspect <ref>` shows metadata, Git changes,
service and database state, skipped paths, and warnings. `--files` lists
every entry. `--verify` re-hashes every referenced blob.

**Status.** ✅ Implemented

**Expected behavior.**

```bash
$ rewind inspect before-agent --verify
...
Integrity: OK (29 blobs verified)
```

A reference can be a name or an ID prefix of at least 4 characters.
Unknown names get suggestions:

```bash
$ rewind inspect before-bassic-traning
rewind: snapshot "before-bassic-traning": not found

Did you mean "before-basic-traning" (4883faf56f49)?
```

**Technical implementation.** `internal/cli/inspect.go`,
`internal/cli/suggest.go` (Levenshtein distance), `snapshot.Engine.Load`
(verifies the manifest hash and validates it), and `snapshot.Engine.Verify`.

**Dependencies.** Blob store and metadata database.

**Acceptance criteria.** A corrupt manifest is rejected on load. With
`--verify`, missing or corrupt blobs are reported and the command exits
non-zero.

**Limitations.** No machine-readable (JSON) output yet.

## 7. Workspace comparison

**Problem.** After an agent run or a risky change, developers need a quick,
trustworthy picture of what changed, without secrets appearing in the
output.

**Description.** `rewind diff <ref>` compares the snapshot with the current
workspace. It reports file changes grouped by category (source code,
dependencies, configuration, Docker), Git branch and HEAD drift, Compose
service drift, and database table and row-count changes.

**Status.** ✅ Implemented

**Expected behavior.**

```bash
$ rewind diff before-agent
WORKSPACE DIFF  before-agent (91d9dc287898) → current

Source code:
  1 file modified, 1 file created, 1 file deleted

Dependencies:
  1 file modified

Changes:
  M  go.mod
  M  internal/cli/root.go
  D  internal/lock/lock_test.go
  A  internal/newfeature/x.go
```

`--summary` hides the per-file list.

**Technical implementation.** `diff.Compare` in `internal/diff/diff.go`. It
scans the workspace with the current rules, then probes every snapshot
path directly. A file excluded *now* but captured *then* is therefore
still compared rather than reported as deleted. Paths skipped at snapshot
time are listed as "not comparable". Provider differences come from each
provider's `Diff`.

**Dependencies.** Filesystem provider (`Scan`, `Hash`, `Inspect`), Git,
Docker, and Postgres providers.

**Acceptance criteria.** Reports created, modified, deleted, mode, and type
changes correctly, including a file replaced by a directory and a parent
directory replaced by a symlink. Output never contains file content
(tested).

**Limitations.** No line-by-line content diff. Every file is hashed. The
database diff sees table lists and row counts only, not updated values.

## 8. Safe restoration

**Problem.** Restoring is the one operation that can destroy data, so it
must be predictable, reversible, and impossible to aim outside the
workspace.

**Description.** `rewind restore <ref>` plans first, shows the plan, asks
for confirmation, and then applies it with a recovery snapshot and
verification. It rewrites modified and deleted files, deletes files
created since the snapshot (unless `--keep-new`), and reverts permission
changes. `--services` and `--databases` opt into service and database
restoration.

**Status.** ✅ Implemented

**Expected behavior.**

```bash
$ rewind restore before-agent --dry-run
RESTORE PLAN  before-agent (91d9dc287898, 2026-12-30 14:10:57)

  Restore  3 files (modified or deleted since the snapshot)
  Delete   1 file (created since the snapshot)
  Chmod    1 file
  ...
DRY RUN — nothing was changed.
To apply this plan, run:

  rewind restore before-agent

$ rewind restore before-agent
Apply 5 change(s) to /home/dev/shop? A recovery snapshot is saved first. [y/N] y
Saved recovery snapshot "recovery-20261230-141057" (41b4cf665c0a)
Restored 5 file changes from "before-agent".
Verified: every changed file matches the snapshot.

To undo: rewind restore recovery-20261230-141057
```

**Technical implementation.** `restore.Engine.Plan` and `Apply` in
`internal/restore/restore.go`. The sequence:

1. Take the lock.
2. Verify every needed blob (file and provider blobs).
3. Save a recovery snapshot and check that it covers every planned path
   and provider.
4. Run a per-path precondition check.
5. Delete first, then remove directories left empty (`rmdir` only).
6. Write through a temporary file, hash check, and `rename(2)`, all via
   `os.Root`, refusing symlinked parent directories.
7. Run chmods.
8. Re-inspect and verify.
9. Apply provider steps.

**Dependencies.** Diff, snapshot engine, blob store, lock, and providers.

**Acceptance criteria.** See [PRD §10](PRD.md#10-acceptance-criteria-mvp).
Also: non-interactive input without `--yes` is refused. The process exits
non-zero if any change fails or does not verify.

**Limitations.**
- Git refs, HEAD, and the index are not restored. The plan reports drift
  and currently staged files.
- Modification times are not restored, by design: restored files get the
  current time so build tools rebuild them.
- Empty directories are not recreated.
- No selective restore yet.
- A parent directory swapped for an in-workspace symlink between the check
  and the write could redirect a write *within* the workspace. `os.Root`
  still prevents escaping it.

## 9. Recovery checkpoints

**Problem.** A wrong restore must not cost anything.

**Description.** Every restore that changes something first saves a
complete snapshot of the current state, with `kind = recovery` and a name
like `recovery-YYYYMMDD-HHMMSS`. It is an ordinary snapshot: it can be
listed, inspected, diffed, and restored.

**Status.** ✅ Implemented

**Expected behavior.** The restore output ends with
`To undo: rewind restore recovery-… [--services] [--databases]`.

**Technical implementation.** `snapshot.Engine.SaveRecovery`
force-includes every path the restore will change (as escaped, anchored
patterns from `pathmatch.Literal`), even paths the current rules would
skip. `restore.uncovered` then checks that the recovery holds exactly the
planned-for state of each path. Providers about to change must also appear
in the recovery manifest without capture errors.

**Dependencies.** Snapshot engine and metadata migration `0002` (the
`kind` column).

**Acceptance criteria.**
- If the recovery does not cover a path (for example, the file changed
  after planning), the restore aborts with nothing changed.
- If the current database cannot be dumped, the database restore is
  refused.

**Limitations.** Recovery snapshots accumulate. Retention and garbage
collection are ⏳ Planned (Phase 6).

## 10. Content-addressable storage

**Problem.** Snapshot content must be stored durably, verifiably, and
without duplicating identical content.

**Description.** Every piece of content (file, staged blob, manifest,
database dump) is stored once under the lowercase hex SHA-256 of its
uncompressed bytes, in `~/.local/share/rewind/blobs/ab/abcdef…`. Blobs are
read-only (`0400`).

**Status.** ✅ Implemented

**Expected behavior.** Transparent to users. Integrity problems surface
through `inspect --verify` and as pre-restore errors.

**Technical implementation.** `internal/storage/blob/blob.go`. `Put`
streams into `temporary/` while hashing, then fsyncs, chmods `0400`,
`link(2)`s into place, and fsyncs the shard directory. `EEXIST` means the
content is already stored. `ReadAll` and `Verify` re-hash. Hashes read
from manifests are validated before being used as paths.

**Dependencies.** None beyond the standard library.

**Acceptance criteria.** A crash never leaves a partial blob under a valid
name. Tampering is detected. Invalid hashes such as `../../etc/passwd` are
rejected.

**Limitations.** One file per blob. Small files cost a full filesystem
block (see [Deduplication](#11-deduplication)). No compression yet.

## 11. Deduplication

**Problem.** Frequent checkpoints of mostly unchanged trees should cost
almost nothing.

**Description.** Identical content is stored once across all snapshots and
workspaces. On save, each file is hashed first and copied only if the
blob store lacks that hash.

**Status.** 🟡 Partial. Content-level deduplication is implemented.
Storage-efficiency work is ⏳ Planned (Phase 6).

**Expected behavior.** A second save of 20,000 unchanged files reported
`0 B new` and took 0.7 s.

**Technical implementation.** `filesystem.storeFile` (hash, `Has`, `Put`)
and `blob.Put` (`EEXIST` on `link(2)`).

**Dependencies.** Content-addressable storage.

**Acceptance criteria.** Re-saving unchanged files writes zero new blob
bytes (tested).

**Limitations.**
- Per-file blobs waste space: 7 MB of small files used 86 MB on disk.
- Manifests are stored in full for every snapshot, about 3.5 MB for 20k
  files.
- PostgreSQL custom-format dumps embed a timestamp, so they never
  deduplicate.
- Unchanged files are still read and hashed on every save.

## 12. Docker Compose integration

**Problem.** Restoring code is incomplete if the services that code runs
against are in a different state.

**Description.** When the workspace root has a Compose file, snapshots
record each service's image reference and image ID, published ports,
healthcheck presence, container state, and health. `diff` shows service
drift. `restore --services` stops services that were not running and
starts (or recreates) services that were.

**Status.** ✅ Implemented

**Expected behavior.**

```bash
$ rewind diff before-agent
Docker services:
  service cache: running → stopped
  service web: added to the compose file

$ rewind restore before-agent --services --yes
Docker services:
  stop      web: ok
  start     cache: ok
```

**Technical implementation.** `internal/provider/docker/docker.go` uses
the `docker compose` CLI (`config`, `ps --all`, and `images`, all with
`--format json`). Only an allow-list of config fields is decoded, so
environment values interpolated from `.env` never reach a manifest.
Restore runs only `docker stop <id>` and
`docker compose up --detach --pull never --wait`, then verifies against a
fresh capture.

**Dependencies.** Docker with the Compose plugin. If the daemon cannot be
reached, the Compose configuration is still recorded and runtime state is
marked unknown.

**Acceptance criteria.**
- Never runs `down`, `rm`, `--remove-orphans`, or `-v`, and never pulls
  (tested).
- Started services are verified running and, if they have a healthcheck,
  healthy.
- Stopped leftover containers are not reported as drift.

**Limitations.**
- Only Compose files at the workspace root are detected.
- Image rollbacks are reported, not performed.
- Volume data is not captured.
- No remote-daemon check in this provider (the Postgres provider has one).

## 13. Database snapshots (PostgreSQL)

**Problem.** A migration or an agent can destroy local database state in
seconds, and files alone cannot bring it back.

**Description.** Databases listed under `databases:` in
`.rewind/config.yaml` are dumped on every save. `restore --databases`
replaces databases marked `allow_restore: true` with the snapshot's dump.

**Status.** ✅ Implemented

**Expected behavior.**

```yaml
databases:
  - name: shop
    type: postgres
    compose_service: db
    database: shop_dev
    user: postgres
    allow_restore: true
```

```bash
$ rewind diff before-migration
Databases:
  database shop: table public.products dropped (had 500 rows)
  database shop: table public.products_v2 created (0 rows)

$ rewind restore before-migration --databases --yes
Databases:
  restore   shop: ok
To undo: rewind restore recovery-20261230-164238 --databases
```

**Technical implementation.** `internal/provider/postgres/postgres.go`.
- **Capture:** `SHOW server_version`, `pg_dump --version`, exact row counts
  via psql `\gexec`, and `pg_dump --format=custom` streamed into the blob
  store.
- **Restore:**
  1. Create `<db>_rewind_tmp` with the original's encoding, locale, and
     owner.
  2. Run `pg_restore --exit-on-error --single-transaction` into it.
  3. Disallow connections to the original and terminate its sessions.
  4. Rename the original to `<db>_rewind_old` and the temporary database
     into place, rolling back if the second rename fails.
  5. Drop the old database.
  6. Verify table names and row counts.
- **Compose mode** runs the tools inside the container. **Host mode** runs
  local tools against a loopback host or Unix socket.

Config validation is in `internal/config/config.go`.

**Dependencies.** Docker (Compose mode) or local `pg_dump`, `pg_restore`,
and `psql` (host mode). In Compose mode the service must be running.

**Acceptance criteria.**
- Remote hosts, remote Docker endpoints, system databases,
  non-identifier names, and password fields are rejected.
- A failed `pg_restore` never renames or drops the original (tested).
- Open connections do not block the restore (tested against a real
  server).
- A restore interrupted between its two renames is repaired automatically
  on the next save or restore, with no data lost (tested against a real
  server).

**Limitations.**
- Every save stores a full dump: no deduplication, and saves are slower
  for large databases.
- Dumps are unencrypted.
- Diff cannot see updates that leave row counts unchanged.
- Host mode is tested only with a fake runner.
- PostgreSQL only.

## 14. Workspace context switching

**Problem.** Changing tasks means stopping some services, starting others,
and remembering which configuration applied where.

**Description.** A planned `rewind switch <context>` would save the
current context, then restore another context's files, services, and
databases, and detect port conflicts.

**Status.** ⏳ Planned (Phase 7). **`rewind switch` does not exist.**

**Expected behavior today.** Switching is done with snapshots:

```bash
rewind save task-a
rewind restore task-b --services     # undo with the printed recovery name
```

**Technical implementation.** None yet. It would build on the restore
engine and providers.

**Dependencies.** Restore engine, Docker provider, retention (to keep
context snapshots manageable).

**Acceptance criteria (💡 Proposed).** Switching never loses uncommitted
work. Port conflicts are reported before anything starts.

**Limitations.** Not available.

## 15. AI coding agent checkpoints

**Problem.** AI coding agents change many files and configs at once.
Developers need to review the changes and roll back safely.

**Description.** Today this is the manual workflow made of save, diff, and
restore. Planned work adds automatic pre-agent checkpoints, agent session
metadata, selective rollback, and integration with agent lifecycle hooks.

**Status.** 🟡 Partial. The manual workflow is ✅ Implemented. Automation
is ⏳ Planned (Phase 8).

**Expected behavior.**

```bash
rewind save before-agent
# run Claude Code, Codex, ...
rewind diff before-agent
rewind restore before-agent --dry-run
rewind restore before-agent
```

**Technical implementation.** Existing commands only.

**Dependencies.** Snapshot creation, comparison, safe restoration.

**Acceptance criteria (💡 Proposed for Phase 8).** A hook creates a
checkpoint before every agent session. Selective restore can roll back
chosen paths only.

**Limitations.** Rewind is **not a sandbox**. It cannot undo network
calls, `git push`, or changes outside the workspace. Sensitive files such
as `.env` are not restored unless they were opted in with
`snapshot.include`.
