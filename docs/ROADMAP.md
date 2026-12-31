# Rewind: Roadmap

Rewind is built in phases. The core snapshot and restore engine comes
first, then integrations, then the user interface. Other documents refer to
these phase numbers.

Status labels: ✅ Implemented · 🟡 Partial · ⏳ Planned · 💡 Proposed.

| Phase | Scope | Status | Release |
|---|---|---|---|
| 1 | Project foundation | ✅ Implemented | v0.1.0 |
| 2 | File and Git snapshots | ✅ Implemented | v0.1.0 |
| 3 | Comparison and safe restore | ✅ Implemented | v0.1.0 (fixes in v0.1.1) |
| 4 | Docker Compose integration | ✅ Implemented | `main`, untagged (v0.2.0 💡 Proposed) |
| 5 | PostgreSQL integration | ✅ Implemented | `main`, untagged (v0.2.0 💡 Proposed) |
| 6 | Storage optimization and encryption | ⏳ Planned (next) | |
| 7 | Workspace context switching | ⏳ Planned | |
| 8 | AI coding agent integration | 🟡 Partial (manual workflow only) | |
| 9 | Background agent and dashboard (Rewind Studio) | ⏳ Planned, not started | |
| 10 | Distribution and open-source release | 🟡 Partial (CI exists) | |

```mermaid
flowchart LR
    P1[1 Foundation] --> P2[2 File & Git snapshots]
    P2 --> P3[3 Diff & safe restore]
    P3 --> P4[4 Docker Compose]
    P3 --> P5[5 PostgreSQL]
    P4 --> P5
    P3 --> P6[6 Storage & encryption]
    P4 --> P7[7 Context switching]
    P6 --> P7
    P3 --> P8[8 AI agent integration]
    P6 --> P9[9 Background agent & Studio]
    P8 --> P9
    P6 --> P10[10 Distribution]

    classDef done fill:#d4edda,stroke:#28a745,color:#000;
    classDef next fill:#fff3cd,stroke:#ffc107,color:#000;
    class P1,P2,P3,P4,P5 done;
    class P6 next;
```

---

## Phase 1: Project foundation (✅ Implemented)

- **Objective.** A correct, testable skeleton.
- **Features.**
  - Go module and Cobra CLI
  - `rewind init` and `rewind version`
  - XDG directory resolution
  - Strict YAML config
  - Atomic, never-overwrite file creation
  - Workspace safety checks
  - `slog` logging
  - CI (`make check`)
- **Dependencies.** None.
- **Acceptance criteria.** Met. `init` is idempotent and refuses unsafe
  roots. Tests never touch the real home directory.
- **Technical risks.** Settled: the config is shareable and holds no
  machine identity.

## Phase 2: File and Git snapshots (✅ Implemented)

- **Objective.** Capture a workspace reliably.
- **Features.**
  - Content-addressable blob store
  - SQLite metadata with embedded migrations
  - gitignore-style rules
  - Filesystem and Git capture, including staged content
  - Validated manifests
  - Per-workspace `flock`
  - `save`, `list`, `inspect`, `delete`, `status`
- **Dependencies.** Phase 1.
- **Acceptance criteria.** Met. Crash-safe saves. Secrets are never stored
  by default, which a test enforces by scanning the data directory.
  Unchanged re-saves write nothing new.
- **Technical risks.** Small-file storage overhead and full re-hashing on
  every save. Both are deferred to Phase 6.

## Phase 3: Comparison and safe restore (✅ Implemented)

- **Objective.** Undo changes without risking data.
- **Features.**
  - `diff`
  - `restore` with dry run, integrity check, verified recovery snapshot,
    per-path preconditions, writes confined by `os.Root`, refusal of
    symlinked parent directories, and post-restore verification
  - `--keep-new`
- **Dependencies.** Phase 2.
- **Acceptance criteria.** Met. See [PRD §10](PRD.md#10-acceptance-criteria-mvp).
- **Technical risks.** Git index and HEAD restore deliberately excluded.
  Residual risk of a race within the workspace (documented in
  [SECURITY.md](SECURITY.md)).

## Phase 4: Docker Compose integration (✅ Implemented)

- **Objective.** Bring services back to their snapshot state.
- **Features.**
  - Service provider interface (`Provider` and an optional `Restorer`)
  - Compose capture and diff
  - `restore --services`
- **Dependencies.** Phase 3.
- **Acceptance criteria.** Met. No environment values are stored. Only
  `docker stop` and `docker compose up --pull never --wait` are run.
  Results are verified.
- **Technical risks.** Compose JSON output varies between versions (the
  parser accepts arrays and one object per line). Image rollback and volume
  data are out of scope.

## Phase 5: PostgreSQL integration (✅ Implemented)

- **Objective.** Make database changes reversible.
- **Features.**
  - Local-only database config
  - `pg_dump` on save
  - `restore --databases` with a temporary-database swap and verification
- **Dependencies.** Phases 3 and 4 (Compose mode needs the database
  service running).
- **Acceptance criteria.** Met. Remote targets are rejected. A failed
  restore leaves the original untouched. The current database is dumped
  first.
- **Technical risks.** Large databases make saves slow and big. Dumps
  never deduplicate. Host mode is tested only with fakes.

## Phase 6: Storage optimization and encryption (⏳ Planned, next)

- **Objective.** Keep storage bounded and protect opted-in secrets.
- **Features.**
  - Garbage collection (`rewind gc`) under a store-wide lock
  - Retention policies, for example for old recovery snapshots
  - Pack files for small blobs
  - zstd compression of blobs and manifests
  - Stat cache (path, size, mtime, ctime, inode) to skip re-hashing
  - Binary hashes in `snapshot_blobs`
  - AES-256-GCM encryption for content opted in through `snapshot.include`
    that also matches `snapshot.sensitive`
- **Dependencies.** Phases 2–5.
- **Acceptance criteria (💡 Proposed).**
  - GC never deletes a blob referenced by any snapshot or by an in-flight
    save.
  - Small-file overhead below 1.5× content size.
  - Encrypted content is unreadable without the key, and the key is never
    stored in plaintext beside the data.
- **Technical risks.**
  - GC racing with concurrent saves.
  - Changing the blob format without breaking existing snapshots (hashes
    stay over uncompressed content).
  - Key management: OS keyring or a passphrase-derived key, still
    unresolved.

## Phase 7: Workspace context switching (⏳ Planned)

- **Objective.** Change tasks in one command.
- **Features.**
  - `rewind switch <context>`: save the current context, then restore
    another
  - Managed service start and stop
  - Port-conflict detection
  - Managing multiple workspaces
- **Dependencies.** Phases 4 and 6.
- **Acceptance criteria (💡 Proposed).** Never loses uncommitted work.
  Conflicts are reported before anything starts.
- **Technical risks.** Defining what a "context" is (a named snapshot
  chain?). Services shared between projects.

## Phase 8: AI coding agent integration (🟡 Partial)

- **Objective.** Make checkpointing around agents automatic.
- **Features.**
  - ✅ Manual `save` / `diff` / `restore` workflow
  - ⏳ Automatic pre-agent checkpoints
  - ⏳ Agent session metadata
  - ⏳ Change summaries
  - ⏳ Selective (per-path) restore
  - ⏳ Optional lifecycle hooks (for example, Claude Code hooks)
  - 💡 Opt-in restore of the Git index from captured staged blobs
- **Dependencies.** Phase 3. Phase 6 retention for frequent automatic
  checkpoints.
- **Acceptance criteria (💡 Proposed).** A hook-created checkpoint exists
  before every agent session. Selective restore touches only the chosen
  paths.
- **Technical risks.** Checkpoint frequency against storage growth.
  Integrating with hook systems that differ between agents.

## Phase 9: Background agent and dashboard (⏳ Planned, not started)

- **Objective.** Optional automation and a visual timeline.
- **Features.**
  - Background daemon (systemd user service)
  - Optional automatic checkpoints (fsnotify)
  - Local HTTP API (`net/http`)
  - **Rewind Studio** web dashboard (Vue 3 + TypeScript + Tailwind CSS
    are the proposed choices; none of this exists)
- **Dependencies.** Phases 6 and 8.
- **Acceptance criteria (💡 Proposed).** The API listens only on loopback
  or a Unix socket and requires authentication. The CLI remains fully
  usable without the daemon.
- **Technical risks.** Introducing an `app` layer shared by the CLI and the
  API. inotify watch limits. The security of a local API.

## Phase 10: Distribution and open-source release (🟡 Partial)

- **Objective.** Easy, trustworthy installation.
- **Features.**
  - ✅ GitHub Actions CI (`make check`, build)
  - ⏳ Release binaries (GitHub Releases)
  - ⏳ Checksums and signatures
  - ⏳ Install script
  - ⏳ Benchmarks
  - ⏳ Integration test suite (`tests/integration`)
  - ⏳ Example projects
  - ⏳ External security review
  - ⏳ macOS and Windows support (design only so far)
- **Dependencies.** Phase 6 at least.
- **Acceptance criteria (💡 Proposed).** Reproducible static Linux builds.
  A documented security policy.
- **Technical risks.** Linux-specific code paths (`flock`, `O_NONBLOCK`,
  `ENOTDIR`). The Docker and Postgres tests need local images.

---

## Known technical debt

| Item | Impact | Planned fix |
|---|---|---|
| `modernc.org/sqlite` is marked `// indirect` in `go.mod` although it is imported directly | Cosmetic and misleading | Run `go mod tidy` (a separate `build:` commit) |
| One file per blob | 7 MB of small files used 86 MB on disk | Pack files (Phase 6) |
| No garbage collection | `rewind delete` does not free disk space | `rewind gc` (Phase 6) |
| Full re-hash of every file on every save and diff | Cost grows with total bytes | Stat cache (Phase 6) |
| PostgreSQL dumps never deduplicate | Every save stores a full dump | Retention (Phase 6); 💡 investigate deterministic dumps |
| Host-mode PostgreSQL tested only with a fake runner | Real-world gaps possible | Integration test with local client tools |
| The remote Docker endpoint check exists only in the Postgres provider | The Docker provider could act on a remote daemon | Share the check across providers |
| Moving a workspace orphans its snapshots | Snapshots no longer listed after a move | A `relink` command |
| No JSON output | Hard to script | `--json` on `list`, `inspect`, `diff` |
| A crash between the two database renames during restore leaves `<db>_rewind_old` and no `<db>` | The next restore aborts (the missing database cannot be backed up) but does not explain or repair the state | Detect the state and rename the database back before any cleanup |
| The generic restore engine special-cases the provider name `"docker"` when deciding which capture failures block a restore | Provider policy leaks into the engine | Let providers declare whether a failed capture must block their restore |

See [CONTRIBUTING.md](../CONTRIBUTING.md) for how to pick one up.
