# Rewind High-Level Design

This document describes Rewind's architecture at the system level: its
context, components, data flows, and the decisions behind them. For
package-level detail see [LLD.md](LLD.md). For the on-disk formats see
[STORAGE_DESIGN.md](STORAGE_DESIGN.md) and
[DATABASE_DESIGN.md](DATABASE_DESIGN.md). Safety properties are covered in
[SECURITY.md](SECURITY.md).

Status labels: ✅ Implemented · 🟡 Partial · ⏳ Planned · 💡 Proposed.

## 1. Scope

Rewind is a single, local, command-line program for Linux. It captures a
**workspace** (a project directory with a `.rewind/config.yaml` marker) as a
**snapshot**, compares the workspace against a snapshot, and restores it.

| Area | Status |
|---|---|
| Core capture: files and Git state | ✅ Implemented |
| Diff and safe restore with recovery snapshots | ✅ Implemented |
| Docker Compose service provider | ✅ Implemented |
| PostgreSQL service provider | ✅ Implemented |
| Garbage collection, compression, retention, encryption | ⏳ Planned (Phase 6) |
| `rewind switch`, agent hooks, background daemon, local API, dashboard | ⏳ Planned (Phases 7–9) |

There is no server component, no network service, and no background process.
Every operation runs in the foreground, inside a single `rewind` invocation.

## 2. System context

```mermaid
flowchart LR
    dev["Developer or AI coding agent"] -->|"runs commands"| cli["rewind CLI"]
    cli -->|"reads and writes files via os.Root"| ws["Workspace directory"]
    cli -->|"git status, ls-files, cat-file"| git["git CLI"]
    git --> repo["Git repository"]
    cli -->|"docker compose config, ps, up, stop"| docker["docker CLI"]
    docker --> daemon["Local Docker daemon"]
    cli -->|"pg_dump, pg_restore, psql"| pg["PostgreSQL: compose service or localhost"]
    cli -->|"blobs and metadata.db"| data["XDG data dir: ~/.local/share/rewind"]
    cli -->|"per-workspace lock files"| state["XDG state dir: ~/.local/state/rewind"]
```

External tools are always invoked as child processes. Rewind does not embed
Git, Docker, or PostgreSQL client libraries.

## 3. High-level architecture

```mermaid
flowchart TB
    subgraph Interface
        cli["internal/cli: Cobra commands, output formatting"]
    end
    subgraph Engines
        snap["internal/snapshot: Save, SaveRecovery, Load, Verify"]
        diffE["internal/diff: Compare, Classify, GitDrift"]
        rest["internal/restore: Plan, Apply"]
    end
    subgraph Core["Core capture"]
        fsP["internal/provider/filesystem: Scan, Store, Hash, Inspect"]
        gitP["internal/provider/git: status, ignore rules, staged blobs"]
    end
    subgraph Services["Service providers"]
        pi["internal/provider: Provider, Restorer"]
        dockerP["internal/provider/docker"]
        pgP["internal/provider/postgres"]
    end
    subgraph Storage
        man["internal/manifest: format and validation"]
        blobS["internal/storage/blob: content-addressed store"]
        meta["internal/storage/metadata: SQLite index"]
    end
    subgraph Support
        ws["internal/workspace"]
        cfg["internal/config"]
        pm["internal/pathmatch"]
        lock["internal/lock"]
        misc["xdg, fsutil, logging, buildinfo"]
    end
    cli --> snap & diffE & rest & ws
    rest --> diffE & snap
    snap --> fsP & gitP & pi
    diffE --> fsP
    dockerP & pgP -.->|implement| pi
    snap --> man & blobS & meta & lock
    fsP --> pm & blobS
    cli --> cfg
```

Dependencies point downward only. Lower packages never import `cli`, and
providers never import the engines.

## 4. Component responsibilities

| Component | Responsibility | Status |
|---|---|---|
| `cli` | Parse arguments, open the workspace and storage, call engines, format results, ask for confirmation | ✅ |
| `workspace` | Initialize workspaces, find the enclosing workspace, detect Git, Compose, and ecosystems | ✅ |
| `config` | Strict parsing and validation of `.rewind/config.yaml` | ✅ |
| `snapshot` | Orchestrate a save: lock, capture rules, Git, files, service providers, manifest, index | ✅ |
| `provider/filesystem` | Decide what to capture (`Scan`), store content (`Store`), hash without storing (`Hash`), inspect a single path (`Inspect`) | ✅ |
| `provider/git` | Read HEAD, branch, upstream, per-path staged/unstaged state, staged content, ignore rules | ✅ |
| `diff` | Compare a manifest with the workspace; categorize changes; report Git drift | ✅ |
| `restore` | Build a restore plan; apply it with integrity checks, a recovery snapshot, preconditions, and verification | ✅ |
| `provider` | Interface for service providers (`Provider`, optional `Restorer`) | ✅ |
| `provider/docker` | Capture and restore Docker Compose service state | ✅ |
| `provider/postgres` | Dump and restore explicitly configured local PostgreSQL databases | ✅ |
| `manifest` | Snapshot manifest format; validation on encode and decode | ✅ |
| `storage/blob` | SHA-256 content-addressed blob store with atomic, no-clobber writes | ✅ |
| `storage/metadata` | SQLite workspace registry and snapshot index; embedded migrations | ✅ |
| `lock` | Exclusive, non-blocking per-workspace lock (`flock(2)`) | ✅ |
| `pathmatch` | Gitignore-like patterns for exclude, sensitive, and include rules | ✅ |
| `xdg`, `fsutil`, `logging`, `buildinfo` | Directory resolution, crash-safe file creation, `slog` setup, version info | ✅ |

## 5. Component communication

All communication happens through in-process Go calls. There is no IPC
between Rewind components.

- **CLI → engines.** Each command builds an `env` (workspace, config,
  metadata database, blob store, `snapshot.Engine` with its providers) and
  calls an engine method.
- **Engines → core capture.** `snapshot.Rules` combines the config rules with
  Git's ignore rules. `filesystem.Scan` uses them to choose paths.
  `filesystem.Store` writes content to the blob store.
- **Engines → service providers.** Through the `provider.Provider` and
  `provider.Restorer` interfaces only. Provider state is opaque JSON to the
  engines.
- **Providers → external systems.** Child processes (`git`, `docker`,
  `pg_dump`, `pg_restore`, `psql`), with stdout parsed as JSON or plain text.
- **Engines → storage.** Content goes to `blob.Store`. Index rows go to
  `metadata.DB` in a single transaction per snapshot.

## 6. Storage architecture

```mermaid
flowchart LR
    subgraph data["$XDG_DATA_HOME/rewind  (0700)"]
        db["metadata.db: SQLite, WAL"]
        blobs["blobs/ab/abcd...  (0400, immutable)"]
        tmp["temporary/: in-progress writes"]
    end
    subgraph stateDir["$XDG_STATE_HOME/rewind  (0700)"]
        locks["workspace-id.lock"]
    end
    subgraph project["workspace"]
        cfgf[".rewind/config.yaml: shareable settings"]
    end
    db -->|"manifest_hash"| blobs
```

- **Manifests are the source of truth.** Each snapshot is a JSON manifest
  stored as a blob. The SQLite database is an index over manifests.
- **File content, staged Git content, and database dumps** are blobs named by
  their SHA-256.
- **No snapshot data is written inside the workspace.** `.rewind/` holds only
  settings, and it is never captured or restored.

Details: [STORAGE_DESIGN.md](STORAGE_DESIGN.md) and
[DATABASE_DESIGN.md](DATABASE_DESIGN.md).

## 7. Provider architecture

Rewind separates **core capture** from **service providers**:

- **Core capture (files and Git)** is built into the snapshot and restore
  engines. It is always on. Git supplies ignore rules that the file scan
  consumes, so the two are coupled by design.
- **Service providers** capture state outside the workspace's files. Each
  implements `provider.Provider` (`Name`, `Detect`, `Capture`, `Describe`,
  `Diff`). A provider that can restore also implements `provider.Restorer`
  (`PlanRestore`, `Apply`), which callers detect with a type assertion.

```mermaid
classDiagram
    class Provider {
        <<interface>>
        Name() string
        Detect(ctx, env) bool
        Capture(ctx, env) Captured
        Describe(state) lines
        Diff(ctx, env, state) changes
    }
    class Restorer {
        <<interface>>
        PlanRestore(ctx, env, state) Plan
        Apply(ctx, env, steps) results
    }
    class DockerProvider
    class PostgresProvider
    Provider <|.. DockerProvider
    Restorer <|.. DockerProvider
    Provider <|.. PostgresProvider
    Restorer <|.. PostgresProvider
```

Rules that apply to every provider:

| Rule | Reason |
|---|---|
| Provider state is stored under `manifest.providers[name]`; blobs it references are listed in `manifest.provider_blobs[name]` | Readers ignore unknown providers, so new providers don't change the manifest format. Listed blobs are verified before restore. |
| Capture failures become warnings and never fail a save or mark it partial | Files and Git are still captured completely |
| Provider restore steps are always planned (so dry runs show them) but applied only on explicit opt-in | `--services` for `docker`, `--databases` for `postgres` |
| Provider steps run after files are restored, in registration order: `docker`, then `postgres` | Restored compose files are what services start with, and the database container is running before the database restore |
| State must never contain secret values | Docker decodes an allow-list of Compose fields; Postgres has no password fields |

## 8. Snapshot creation flow

```mermaid
flowchart TD
    A["rewind save NAME"] --> B["Find workspace, load config, open storage"]
    B --> C["Validate name; take workspace lock"]
    C --> D{"Name already used?"}
    D -- yes --> X["Error: ErrNameTaken"]
    D -- no --> E["Build capture rules: config + .gitignore"]
    E --> F["Git: status and staged content to blobs"]
    F --> G["Scan workspace: choose files"]
    G --> H["Store: hash, copy new content to blobs"]
    H --> I["Service providers: detect and capture"]
    I --> J["Encode and validate manifest; store manifest blob"]
    J --> K["Insert snapshot row and blob references in one transaction"]
    K --> L["Release lock; print summary"]
```

Capture is sequential, not atomic. A file that changes while being read is
detected and recorded, and the snapshot is marked `partial`.

## 9. Restoration flow

Restore is split into a read-only **plan** (what `--dry-run` prints) and an
**apply** step.

```mermaid
flowchart TD
    P1["Load and verify manifest"] --> P2["diff.Compare: workspace vs manifest"]
    P2 --> P3["Map changes to actions: delete, write, chmod"]
    P3 --> P4["Reject writes through symlinked or file parents"]
    P4 --> P5["Service providers: PlanRestore"]
    P5 --> P6{"--dry-run?"}
    P6 -- yes --> STOP["Print plan; change nothing"]
    P6 -- no --> CONF["Confirm, unless --yes"]
    CONF --> A1["1. Take workspace lock"]
    A1 --> A2["2. Verify every blob to be written, plus provider blobs"]
    A2 --> A3["3. Save recovery snapshot; abort unless it covers every changed path and provider"]
    A3 --> A4["4. Re-check each path just before changing it"]
    A4 --> A5["5. Delete, clean empty dirs, write via temp and rename, chmod, all through os.Root"]
    A5 --> A6["6. Re-inspect every changed path"]
    A6 --> A7["7. Apply opted-in provider steps; each verifies itself"]
    A7 --> DONE["Print report and the undo command"]
```

Failures in steps 2 and 3 abort the restore with nothing changed. A path
that changed after planning is skipped and reported, never overwritten.

Restore never modifies Git refs, HEAD, or the index, and never restores
modification times.

## 10. Deployment architecture

```mermaid
flowchart LR
    bin["rewind: static Go binary, CGO_ENABLED=0"] --> user["Runs as the developer's own user, root refused unless REWIND_ALLOW_ROOT=1"]
    user --> dirs["Per-user XDG directories"]
    user --> tools["Optional: git, docker, pg tools on PATH or in containers"]
```

- **One binary**, built with `make build` or `go install`. It needs no
  runtime and no shared libraries.
- **Local only.** There is no network listener and no remote storage. The
  only network activity comes from external tools Rewind invokes, and
  Compose restore passes `--pull never`.
- **Linux** is supported; **macOS** is experimental (builds, tested in CI,
  and restore guards against case-insensitive filesystems). Native Windows
  is not supported (`flock(2)`, permission bits, `unix://` Docker endpoints);
  WSL2 works.
- **Optional dependencies.** Git, Docker, and PostgreSQL tools are needed
  only for their respective features. Their absence degrades to warnings.

## 11. Architectural decisions

| Decision | Rationale | Trade-off | Status |
|---|---|---|---|
| Go | Single static binary, strong standard library (`os.Root`, `slog`, `embed`), easy contribution | Larger binary than C; no generics-heavy abstractions | ✅ |
| Invoke `git`, `docker compose`, `pg_dump` CLIs instead of SDKs | The CLIs define the authoritative semantics; the Docker SDK does not implement Compose; far fewer dependencies | Output parsing; behavior varies by tool version (handled for Compose JSON formats) | ✅ |
| Pure-Go SQLite (`modernc.org/sqlite`) | Keeps `CGO_ENABLED=0` static builds | Larger binary, slower than cgo SQLite (irrelevant at this query volume) | ✅ |
| Manifest blob is the source of truth; SQLite is an index | Manifests are immutable, self-describing, and hash-verified | Listing snapshot contents requires loading a manifest | ✅ |
| One blob per file, named by SHA-256 | Simple, deduplicated, verifiable | Small-file overhead: a 4 KiB block per file on ext4 | ✅ (pack files ⏳ Phase 6) |
| No-clobber creation via temp file + `link(2)` | The existence check and the create are a single atomic step | Needs a filesystem with hard links | ✅ |
| All restore writes through `os.Root`, refusing symlinked parents | Kernel-enforced confinement to the workspace | Requires Go 1.24+ | ✅ |
| Per-workspace `flock(2)` lock | Released by the kernel on crash, so no stale locks | Linux/Unix only | ✅ |
| Provider interface extracted only when a third kind of state arrived | Avoids guessing an abstraction from two dissimilar cases | Files and Git stay special-cased in the engines | ✅ |
| `.rewind/` is never captured or restored | Restore must not change the settings that govern restore | Config history is left to Git | ✅ |
| Restore never touches Git refs, HEAD, or the index | Silent `checkout`/`reset` could destroy work | Staged state is reported, not restored | ✅ |
| Modification times are not restored | Old mtimes would stop build tools from rebuilding | Restored files look newly modified | ✅ |
| Database restore swaps a temporary database in by renaming | A failed `pg_restore` never damages the current database | Needs temporary disk space and `CREATE DATABASE` privilege; closes connections | ✅ |
| Service restore is opt-in per provider | Starting, stopping, or replacing databases has side effects beyond the workspace | One extra flag to remember | ✅ |

## 12. Open questions and unresolved decisions

| Question | Notes |
|---|---|
| Garbage collection locking | GC needs a store-wide lock so it can't delete blobs of an in-flight save. 💡 Proposed: a store lock in the state directory, taken shared by saves and exclusively by GC. |
| Pack files and compression | The blob format must stay backward compatible. Blob names stay hashes of uncompressed content. |
| Encryption key management | OS keyring vs a passphrase-derived key for opted-in sensitive files and database dumps (Phase 6). |
| Workspace identity after a move | Workspaces are keyed by canonical path, so moving a project orphans its snapshots. 💡 Proposed: `rewind relink`. |
| Git index restore | Staged blobs are already captured. An opt-in index restore is possible but not yet designed. |
| Selective restore | Restoring a subset of paths is planned for agent workflows (Phase 8). |
| Large databases | Every save dumps every configured database with no deduplication. Retention and per-database capture policies are open. |
| Cross-platform support | macOS and Windows need replacements for `flock`, socket paths, and permission semantics. |
