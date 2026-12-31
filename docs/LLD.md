# Rewind Low-Level Design

This document describes Rewind's implementation at the package level:
structures, algorithms, error handling, concurrency, and failure behavior.
Read [HLD.md](HLD.md) first for the overall picture. Formats are specified
in [STORAGE_DESIGN.md](STORAGE_DESIGN.md) and
[DATABASE_DESIGN.md](DATABASE_DESIGN.md).

Status labels: ✅ Implemented · 🟡 Partial · ⏳ Planned · 💡 Proposed.
Everything in this document is ✅ Implemented unless labeled otherwise.

## 1. Package structure

```text
cmd/rewind/              main(): os.Exit(cli.Execute())
internal/
  cli/                   Cobra commands, env setup, output, confirmation, name suggestions
  snapshot/              Engine: Save, SaveRecovery, Load, Verify; Rules()
  restore/               Engine: Plan, Apply; Plan, Action, Result
  diff/                  Compare, Classify, GitDrift
  provider/              Provider and Restorer interfaces, Env, Captured, Step, Result
  provider/filesystem/   Scan, Store, Hash, Inspect, CompileRules
  provider/git/          Repo: Open, Ignored, Status, Capture
  provider/docker/       Docker Compose provider
  provider/postgres/     PostgreSQL provider
  manifest/              Manifest types, Encode/Decode, Validate, ValidPath
  storage/blob/          Store: Put, Has, Open, ReadAll, Verify, Size
  storage/metadata/      DB: workspaces and snapshots; migrations/*.sql (embedded)
  workspace/             Init, FindRoot, Detect
  config/                Project, Snapshot, Database; Parse, Load, Validate
  pathmatch/             Set: Compile, Match, CouldMatchBelow, Literal
  lock/                  Acquire, Release (flock)
  xdg/                   Resolve, EnsurePrivateDir
  fsutil/                CreateFileAtomic (no-clobber)
  logging/               ParseLevel, New
  buildinfo/             Version, Commit, Date, Get
```

```mermaid
flowchart TD
    cli --> restore --> diff
    cli --> snapshot
    cli --> workspace
    restore --> snapshot
    diff --> filesystem
    snapshot --> filesystem
    snapshot --> gitp["provider/git"]
    snapshot --> provider
    docker["provider/docker"] --> provider
    postgres["provider/postgres"] --> provider
    snapshot --> manifest
    snapshot --> metadata["storage/metadata"]
    snapshot --> blob["storage/blob"]
    snapshot --> lock
    filesystem --> pathmatch
    filesystem --> blob
    manifest --> blob
    workspace --> config
    workspace --> fsutil
    config --> pathmatch
    provider --> blob
```

No package imports `cli`. Providers never import the engines.

## 2. Key types and interfaces

### Snapshot engine

```go
// internal/snapshot
type Engine struct {
    DB        *metadata.DB
    Blobs     *blob.Store
    LockDir   string            // $XDG_STATE_HOME/rewind
    Version   string            // recorded in manifests
    Logger    *slog.Logger
    Now       func() time.Time  // injectable for tests
    Providers []provider.Provider
}

func (e *Engine) Save(ctx, ws metadata.Workspace, cfg config.Project, name string) (SaveResult, error)
func (e *Engine) SaveRecovery(ctx, ws, cfg, mustInclude []string) (SaveResult, error) // caller holds lock
func (e *Engine) Load(snap metadata.Snapshot) (*manifest.Manifest, error)
func (e *Engine) Verify(ctx, m *manifest.Manifest) ([]Problem, error)
func Rules(ctx, root string, cfg config.Project) (filesystem.Rules, *git.Repo, []string, error)
```

### Manifest

```go
// internal/manifest
type Manifest struct {
    Format        int                        // 1
    ID, Name      string
    Workspace     string                     // canonical root at capture time
    CreatedAt     time.Time
    Tool          string                     // rewind version
    Status        string                     // "complete" | "partial"
    Files         []File                     // sorted by Path
    Skipped       []Skipped                  // paths only, never content
    Git           *Git
    Providers     map[string]json.RawMessage // service provider state
    ProviderBlobs map[string][]string        // blobs each provider references
    Warnings      []string
}

type File struct {
    Path      string      // clean, relative, slash-separated
    Type      FileType    // "file" | "symlink"
    Mode      fs.FileMode // permission bits only
    Size      int64
    Hash      string      // regular files: SHA-256
    Target    string      // symlinks: target string, never followed
    ModTime   time.Time
    Sensitive bool        // captured only because snapshot.include opted it in
}
```

### Core capture

```go
// internal/provider/filesystem
type Rules struct {
    Exclude, Sensitive, Include *pathmatch.Set
    MaxFileSize int64                          // bytes; 0 = unlimited
    Ignored     func(rel string, isDir bool) bool // from Git; may be nil
}
func Scan(ctx, root string, rules Rules) (ScanResult, error)        // decide, read nothing
func Store(ctx, root string, cands []Candidate, store *blob.Store) (StoreResult, error)
func Hash(ctx, root string, cands []Candidate) ([]manifest.File, []manifest.Skipped, error)
func Inspect(r *os.Root, rel string) (*manifest.File, error)       // lstat + hash/readlink

// internal/provider/git
func Open(ctx, workspaceRoot string) (*Repo, error) // ErrNotRepo outside Git
func (r *Repo) Ignored(ctx) (func(rel string, isDir bool) bool, error)
func (r *Repo) Status(ctx) (*manifest.Git, error)
func (r *Repo) Capture(ctx, store *blob.Store) (*manifest.Git, []string, error)
```

### Service providers

```go
// internal/provider
type Env struct {
    Root   string
    Logger *slog.Logger
    Blobs  *blob.Store
}
type Captured struct {
    State    json.RawMessage // never secrets
    Blobs    []string        // blobs referenced by State
    Warnings []string
}
type Provider interface {
    Name() string
    Detect(ctx, env Env) (bool, error)
    Capture(ctx, env Env) (Captured, error)
    Describe(state json.RawMessage) ([]string, error)
    Diff(ctx, env Env, snapshot json.RawMessage) ([]Change, error)
}
type Restorer interface { // optional
    PlanRestore(ctx, env Env, snapshot json.RawMessage) (Plan, error)
    Apply(ctx, env Env, steps []Step) []Result
}
type Step struct {
    Provider, Action, Subject, Target, Detail string
    Data json.RawMessage // payload carried from PlanRestore to Apply
}
```

### Diff and restore

```go
// internal/diff
type Kind string // "created" | "deleted" | "modified" | "mode" | "type"
type Change struct {
    Path              string
    Kind              Kind
    Snapshot, Current *manifest.File
}
func Compare(ctx, root string, rules filesystem.Rules, m *manifest.Manifest) (Result, error)

// internal/restore
type Op string // "delete" | "write" | "chmod"
type Action struct {
    Op   Op
    Path string
    Kind diff.Kind
    Want *manifest.File // snapshot state
    Have *manifest.File // state at planning time; nil if absent
}
type Plan struct {
    Snapshot       metadata.Snapshot
    Manifest       *manifest.Manifest
    Actions        []Action   // deletes, then writes, then chmods
    Conflicts      []Conflict // never applied
    NotComparable  []string   // skipped by the snapshot; left untouched
    GitDrift       []string
    StagedNow      []string
    Services       []provider.Step
    ApplyProviders map[string]bool
    // ...
}
type Options struct {
    KeepNew   bool
    Providers []string // "docker" (--services), "postgres" (--databases)
}
```

## 3. CLI command lifecycle

```mermaid
sequenceDiagram
    participant Main as cmd/rewind main
    participant Exec as cli.Execute
    participant Cobra
    participant Pre as PersistentPreRunE
    participant Run as RunE
    participant Env as openWorkspace
    Main->>Exec: os.Exit(cli.Execute())
    Exec->>Cobra: NewRootCommand().Execute()
    Cobra->>Pre: parse flags
    Pre->>Pre: logging.ParseLevel(--log-level or REWIND_LOG_LEVEL)
    Pre-->>Cobra: logger writes to stderr
    Cobra->>Run: command handler
    Run->>Run: refuseRoot() for state-changing commands
    Run->>Env: os.Getwd, workspace.FindRoot, config.Load
    Env->>Env: xdg.Resolve, EnsurePrivateDir data and state
    Env->>Env: metadata.Open (migrations), EnsureWorkspace, blob.Open
    Env-->>Run: env with snapshot.Engine and providers
    Run->>Run: engine call, format output to stdout
    Run-->>Exec: error or nil
    Exec-->>Main: print "rewind: error" once to stderr, return 1 or 0
```

Conventions:

- `NewRootCommand()` builds a fresh command tree on each call. There are no
  package-level command variables, so tests stay independent.
- `SilenceErrors` and `SilenceUsage` are set. `Execute` prints each error
  exactly once.
- Results go to stdout, diagnostics to stderr.
- Snapshot references go through `env.findSnapshot`: an exact name first,
  then an ID prefix of at least 4 hex characters. On a miss, the error
  suggests similar names (Levenshtein distance or substring) and still wraps
  `metadata.ErrNotFound`.
- Destructive commands (`delete`, `restore`) call `confirm`. It refuses when
  stdin is not a terminal, unless `--yes` is given.

## 4. Workspace discovery and initialization

```mermaid
flowchart TD
    I["workspace.Init(dir, Options)"] --> C["canonicalDir: Abs, EvalSymlinks, must be a directory"]
    C --> S{"checkSafeRoot"}
    S -- "root is / or HOME, or overlaps data dir" --> U["ErrUnsafeRoot"]
    S -- ok --> E{"checkExistingConfigDir: Lstat .rewind"}
    E -- "symlink or not a dir" --> F["error, nothing written"]
    E -- "valid config present" --> OK["idempotent success, Created=false"]
    E -- "invalid config" --> F
    E -- absent --> N{"findAncestorWorkspace"}
    N -- found --> NE["ErrNested"]
    N -- none --> W["mkdir .rewind 0755; fsutil.CreateFileAtomic config 0644"]
    W --> D["Detect: .git walk-up, compose files, ecosystem markers"]
```

- `checkSafeRoot` compares canonical paths. The data directory is resolved
  with `canonicalBestEffort` (symlinks in its longest existing prefix), so a
  data directory that doesn't exist yet still compares correctly.
- `FindRoot(dir)` walks up from the canonical `dir`. It returns the first
  directory containing a regular `.rewind/config.yaml`, or `ErrNotWorkspace`.
  Unreadable ancestors are treated as "not a workspace".
- `init` also registers the root in the metadata database
  (`EnsureWorkspace`). Other commands register on first use, which covers
  reset data directories.

## 5. Snapshot creation algorithm

`snapshot.Engine.Save` → `save(ctx, ws, cfg, name, kind, mustInclude)`:

1. `ValidateName`: `^[A-Za-z0-9][A-Za-z0-9._-]{0,99}$`.
2. `lock.Acquire(<LockDir>/<workspace-id>.lock)`, non-blocking.
   `ErrLocked` if held.
3. `DB.NameExists`. Fail fast with `ErrNameTaken`, before any expensive work.
4. Create the manifest: random 128-bit ID, status `complete`.
5. For a recovery save, append `pathmatch.Literal(path)` include patterns
   for every path that must be captured.
6. `Rules(ctx, root, cfg)`: compile config patterns. If the workspace is in a
   Git repository, add `Repo.Ignored`, which comes from
   `git ls-files --others --ignored --exclude-standard --directory`.
7. Git capture: `git status --porcelain=v2 -z --branch --untracked-files=no -- .`.
   For each staged, non-deleted, non-submodule path, the staged object is
   streamed with `git cat-file blob <oid>` into the blob store
   (`GitChange.IndexHash`). Every git call uses `-c core.fsmonitor=false`,
   `GIT_OPTIONAL_LOCKS=0`, `GIT_TERMINAL_PROMPT=0`, and `LC_ALL=C`.
8. `filesystem.Scan` walks the tree with `filepath.WalkDir`, which never
   follows symlinks. Rule precedence:

   ```text
   directories:
     .git, .rewind                          -> skip
     matches include                        -> descend
     matches sensitive                      -> skip, record "sensitive"
     excluded | inside excluded | ignored   -> descend only if an anchored
                                               include could match below,
                                               else skip
   files:
     .git (file), .rewind-tmp-*             -> skip
     not included and (excluded or inside excluded dir) -> skip silently
     not included and sensitive             -> skip, record "sensitive"
     not included and ignored by Git        -> skip silently
     regular: size > max and not included   -> skip, record "too_large"
     symlink                                -> record target (os.Readlink)
     socket, FIFO, device                   -> skip, record "special"
     unreadable                             -> skip, record "unreadable", partial
   ```

9. `filesystem.Store`: for each regular file, through an `os.Root`:
   - Open with `O_NONBLOCK` and confirm it is still a regular file.
   - Hash it. If the hash already exists in the store, record it (no write).
   - Otherwise reopen it and `blob.Put`. If the Put hash differs from the
     first hash, or the size differs from the scan, warn and mark the
     snapshot partial.
10. Service providers: `Detect`, then `Capture`. Warnings are prefixed with
    the provider name. State goes into `Providers[name]` and blobs into
    `ProviderBlobs[name]`. Errors are warnings and do not mark the snapshot
    partial.
11. `m.Sort()`, then `manifest.Encode`, which validates the manifest.
    `blob.Put` the manifest.
12. `DB.CreateSnapshot(snap, m.Blobs() + manifestHash)` runs in one
    transaction: the snapshot row plus `snapshot_blobs` rows.
13. Release the lock.

## 6. Content hashing and blob storage

```mermaid
sequenceDiagram
    participant C as Caller
    participant S as blob.Store
    participant FS as Filesystem
    C->>S: Put(reader)
    S->>FS: CreateTemp(data/temporary)
    S->>FS: copy reader to temp and SHA-256 at once
    S->>FS: chmod 0400, fsync, close
    S->>FS: mkdir blobs/ab (0700)
    S->>FS: link(temp, blobs/ab/abcd...)
    alt link succeeded
        S->>FS: fsync shard directory
        S-->>C: Ref{Hash, Size, New: true}
    else EEXIST
        S-->>C: Ref{Hash, Size, New: false}: deduplicated
    end
    S->>FS: remove temp (always)
```

- `ValidHash` (64 lowercase hex) is checked before any hash becomes a path.
- `ReadAll` verifies the hash, and is used for manifests. `Verify` re-hashes
  on demand (`inspect --verify`, restore integrity checks). Failures wrap
  `blob.ErrCorrupt` or `blob.ErrNotFound`.

## 7. Manifest structure (abbreviated)

```json
{
  "format": 1,
  "id": "b3ba2286175635a4671e63d5ce6a4324",
  "name": "before-agent",
  "workspace": "/home/dev/proj",
  "created_at": "2026-12-30T06:55:16.1Z",
  "tool": "v0.1.1",
  "status": "complete",
  "files": [
    {"path": "go.mod", "type": "file", "mode": 420, "size": 312,
     "hash": "9f2c...", "mtime": "2026-12-30T06:50:01Z"},
    {"path": "link", "type": "symlink", "mode": 511, "size": 6,
     "target": "go.mod", "mtime": "2026-12-30T06:50:01Z"}
  ],
  "skipped": [{"path": ".env", "reason": "sensitive"}],
  "git": {
    "repo_root": "/home/dev/proj", "head": "05288c0...", "branch": "main",
    "changes": [{"path": "README.md", "staged": "M", "unstaged": ".",
                 "index_mode": 33188, "index_hash": "41aa..."}]
  },
  "providers": {"postgres": {"databases": [{"name": "shop", "dump_hash": "c0de..."}]}},
  "provider_blobs": {"postgres": ["c0de..."]}
}
```

Validation (`Manifest.Validate`, run on both encode and decode):

- The format is supported; the status is valid.
- File paths pass `ValidPath`: non-empty, relative, clean, no `..`, no NUL.
  They are strictly sorted and unique.
- Modes contain permission bits only.
- Files have valid hashes. Symlinks have a target and no hash.
- Git change paths and index hashes are valid.
- Provider names match `^[a-z][a-z0-9_-]{0,31}$`, provider states are valid
  JSON, and provider blob hashes are valid.

## 8. Restoration

### Planning (`restore.Engine.Plan`, read-only)

1. `Snap.Load`: verifies the manifest hash, decodes and validates it, and
   checks the ID.
2. `snapshot.Rules`, then `diff.Compare`:
   - Scan and hash the current workspace (`Scan` + `Hash`).
   - For each snapshot path missing from the scan: if a parent is now a
     symlink or a file (`parentReplaced`), it is **deleted**. Otherwise
     `Inspect` the path directly, so files excluded *now* but captured
     *then* are still compared.
   - Current paths absent from the snapshot are **created**, unless the
     snapshot skipped them (then they are `NotComparable`).
   - `.rewind/` entries in older manifests are ignored.
3. Map changes to actions:

   | diff.Kind | Action |
   |---|---|
   | created | `delete` (omitted with `--keep-new`) |
   | deleted, modified | `write` |
   | mode | `chmod` |
   | type | `write`; a conflict if the current entry is a socket, FIFO, or device |

4. Sort: deletes, then writes, then chmods.
5. `checkParents` for writes: every existing parent must be a real
   directory, unless that component is itself being deleted. Otherwise the
   write becomes a `Conflict`.
6. Add warnings for escaping symlink targets, Git drift (`diff.GitDrift`),
   staged files now (`StagedNow`), and the snapshot's partial status.
7. For each provider with state in the manifest that implements `Restorer`,
   call `PlanRestore`, collecting steps and notes. `ApplyProviders` comes
   from `Options.Providers`.

### Execution (`restore.Engine.Apply`)

1. Return early if `!HasChanges()`.
2. `Snap.Lock(ws)`.
3. **Integrity:** `Blobs.Verify` every `Want.Hash` of file writes and every
   `ProviderBlobs[p]` of applied providers. Any failure returns
   `ErrIntegrity` with nothing changed.
4. **Recovery snapshot:** `SaveRecovery(ctx, ws, cfg, mustInclude)`, where
   `mustInclude` is every action path with a current state.
   - `uncovered()` must be empty: each such path is in the recovery manifest
     with the same content as `Have`.
   - Each applied provider must have state in the recovery manifest, and
     non-Docker providers must have no "not captured" warning.
   - Otherwise return `ErrRecoveryIncomplete`. The recovery snapshot is kept
     and the workspace is untouched.
5. Open `os.Root(ws.Root)`.
6. **Deletes:** check the precondition (`Inspect` equals `Have`), then
   `Remove`.
7. **Empty-directory cleanup:** working up from the deleted files' parent
   directories, deepest first, `Remove` each directory unless a snapshot
   path needs it. `rmdir` fails on non-empty directories, which protects
   untracked and ignored content.
8. **Writes:** check the precondition and `checkParents`. Remove an empty
   directory that is in the way. Then `write`:
   - `MkdirAll` the parents.
   - Create `.rewind-tmp-<random>` with `O_EXCL`.
   - Copy from the blob while hashing, and compare the hash with `Want.Hash`.
   - `Chmod(Want.Mode)`, `Sync`, then `Rename` over the target and fsync the
     directory.
   - Symlinks are created at a temp name and renamed into place.
9. **Chmods:** check the precondition, then `Chmod`.
10. **Verify:** `Inspect` each applied path. It must match `Want` (content
    and mode), or be gone after a delete (a directory the snapshot needs is
    allowed).
11. **Providers:** `Apply` the opted-in steps, grouped by provider in
    registration order. Each provider verifies its own outcome.

A failed precondition becomes a `Conflict`. A failed operation becomes a
`Failed` entry, and the CLI then exits non-zero (`errRestoreIncomplete`).

### Provider restore specifics

- **Docker:** `docker stop <container-ids>`, then
  `docker compose up --detach --pull never --wait --wait-timeout 120 <services>`.
  A fresh capture then confirms each service is running (and healthy, if it
  has a healthcheck) or stopped.
- **Postgres:**
  1. Drop leftover temporary and old databases.
  2. `CREATE DATABASE <db>_rewind_tmp` with the original's encoding,
     collation, ctype, and owner.
  3. `pg_restore --exit-on-error --single-transaction`. On failure, drop the
     temporary database.
  4. `ALLOW_CONNECTIONS false`, then `pg_terminate_backend`.
  5. Rename the original to `<db>_rewind_old` and the temporary database into
     place; roll back if the second rename fails.
  6. Drop the old database.
  7. Verify table names and row counts against `Step.Data`.

## 9. Error handling

Errors are wrapped with `%w` and context. Callers and tests use `errors.Is`.

| Sentinel | Package | Meaning |
|---|---|---|
| `ErrNotWorkspace`, `ErrNested`, `ErrUnsafeRoot` | `workspace` | Discovery and init refusals |
| `ErrNotFound`, `ErrAmbiguous`, `ErrNameTaken` | `metadata` | Snapshot lookup and naming |
| `ErrLocked` | `lock` | Another operation holds the workspace lock |
| `ErrNotFound`, `ErrCorrupt` | `blob` | Missing or tampered blob |
| `ErrIntegrity`, `ErrRecoveryIncomplete` | `restore` | Restore aborted with nothing changed |
| `ErrNotRepo` | `provider/git` | Workspace is not in a Git repository |
| `errNotConfirmed`, `errVerifyFailed`, `errRestoreIncomplete` | `cli` | Exit-code signals; details already printed |

Principles:

- Per-file problems during capture (unreadable or changing files) are
  recorded in the manifest and do not abort the save.
- Service provider failures are warnings.
- Restore errors before any change leave the workspace untouched. Per-path
  errors during apply are collected, and the report lists them along with
  the undo command.
- Errors never contain file contents or secret values. `errDetail` strips
  absolute paths from OS errors stored in manifests.

## 10. Concurrency and locking

| Mechanism | Protects | Notes |
|---|---|---|
| `flock(LOCK_EX\|LOCK_NB)` on `$XDG_STATE_HOME/rewind/<workspace-id>.lock` | One `save`, `restore`, or `delete` per workspace at a time | Fails fast; released by the kernel on exit or crash; the file is never deleted, to avoid races |
| SQLite WAL, `busy_timeout(5000)`, `_txlock=immediate` | Concurrent rewind processes on the metadata DB | Readers don't block the writer; write transactions take the lock up front |
| `link(2)` returning `EEXIST` | Two processes writing the same blob | Both succeed; the content is identical |
| `fsutil.CreateFileAtomic` (`link(2)`) | Concurrent `rewind init` | The loser validates the winner's config |
| Per-path preconditions during restore | Concurrent edits by the user or an agent | Changed paths are skipped, not overwritten |

There is no store-wide lock today, because nothing deletes blobs yet.
⏳ Garbage collection (Phase 6) will need one; see
[HLD.md](HLD.md#12-open-questions-and-unresolved-decisions).

Inside one process, all work is sequential. 💡 Proposed: a bounded worker
pool for hashing in `Store` and `Hash`.

## 11. Failure recovery

| Crash or failure point | Resulting state | Recovery |
|---|---|---|
| During blob writes in a save | Stray files in `temporary/`; unreferenced blobs | None needed; the snapshot doesn't exist. ⏳ GC reclaims space. |
| After the manifest blob, before the index transaction | Unreferenced manifest blob | Same as above |
| Index transaction fails | Rolled back; no snapshot row | Re-run `save` |
| Restore: integrity check fails | Nothing changed, no recovery snapshot | Investigate with `inspect --verify` |
| Restore: recovery snapshot incomplete | Nothing changed; recovery snapshot kept | Fix the cause (e.g. start the database) and retry |
| Restore: crash during file apply | Some paths restored; temp files `.rewind-tmp-*` possibly left (ignored by scans) | `rewind restore <recovery>` returns to the pre-restore state |
| Restore: `pg_restore` fails | Temporary database dropped; original intact | Fix and retry |
| Restore: crash between the two database renames | `<db>_rewind_old` exists, `<db>` missing | ✅ Repaired automatically. `postgres.recoverInterrupted` runs before every capture (every `save` and every recovery snapshot) and at the start of every database restore, before leftover cleanup. It renames `<db>_rewind_old` back to `<db>` and re-enables connections. This state can only arise from that crash, so the repair restores exactly the pre-restore state. The save prints a warning saying so. |
| Restore: crash after disabling connections, before the first rename | `<db>` exists but refuses connections | Capture fails with an error naming the likely cause and the fix (`ALTER DATABASE "<db>" ALLOW_CONNECTIONS true`). Rewind does not change it automatically, because it cannot distinguish this from a deliberate setting. |
| Restore: crash after the second rename, before dropping the old database | Both `<db>` (the restored snapshot) and `<db>_rewind_old` exist | `<db>` is left alone. The next restore drops `<db>_rewind_old`, whose content is in the interrupted restore's recovery snapshot. |
| Process killed while holding the lock | Lock released by the kernel | None |

## 12. Sequence diagrams

### `rewind save`

```mermaid
sequenceDiagram
    participant CLI as cli save
    participant E as snapshot.Engine
    participant L as lock
    participant G as git CLI
    participant FS as filesystem
    participant P as service providers
    participant B as blob.Store
    participant DB as metadata.DB
    CLI->>E: Save(ws, cfg, name)
    E->>L: Acquire(workspace lock)
    E->>DB: NameExists
    E->>G: ls-files ignored, status porcelain v2
    G-->>E: changes, staged object IDs
    E->>G: cat-file blob for staged paths
    E->>B: Put staged content
    E->>FS: Scan(root, rules)
    E->>FS: Store(candidates)
    FS->>B: Has / Put per file
    E->>P: Detect, Capture
    P->>B: Put dumps (postgres)
    E->>B: Put manifest JSON
    E->>DB: CreateSnapshot in one transaction
    E->>L: Release
    E-->>CLI: SaveResult
```

### `rewind restore --databases`

```mermaid
sequenceDiagram
    participant CLI as cli restore
    participant R as restore.Engine
    participant D as diff
    participant E as snapshot.Engine
    participant B as blob.Store
    participant PG as postgres provider
    participant SQL as PostgreSQL
    CLI->>R: Plan(ws, cfg, snap, Providers=[postgres])
    R->>E: Load(snap)
    R->>D: Compare(root, rules, manifest)
    R->>PG: PlanRestore(state)
    PG->>SQL: pg_restore --version
    R-->>CLI: Plan
    CLI->>CLI: print plan, confirm
    CLI->>R: Apply(plan)
    R->>E: Lock
    R->>B: Verify dump blob
    R->>E: SaveRecovery (dumps current DB)
    R->>R: check recovery covers files and postgres
    R->>R: apply file actions, verify
    R->>PG: Apply(steps)
    PG->>SQL: CREATE DATABASE tmp
    PG->>SQL: pg_restore into tmp
    PG->>SQL: block connections, terminate, rename, rename
    PG->>SQL: DROP old, count rows per table
    PG-->>R: results
    R-->>CLI: Result with recovery snapshot name
```

### `rewind diff`

```mermaid
sequenceDiagram
    participant CLI as cli diff
    participant E as snapshot.Engine
    participant D as diff.Compare
    participant FS as filesystem
    participant P as service providers
    CLI->>E: Load(snap)
    CLI->>E: Rules(root, cfg)
    CLI->>D: Compare(root, rules, manifest)
    D->>FS: Scan and Hash current files
    D->>FS: Inspect snapshot paths missing from scan
    D-->>CLI: changes, not comparable, unreadable
    CLI->>P: Diff(state) for each provider in manifest
    CLI->>CLI: Git drift via repo.Status
    CLI->>CLI: print summary by category, then changes
```
