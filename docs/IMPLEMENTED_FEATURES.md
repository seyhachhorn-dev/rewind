# Implemented Features

This document gives contributors a reviewable breakdown of the features that
are implemented in the current Rewind codebase. It separates the original
v0.1.0 MVP from the Docker Compose work added in Phase 4 and the PostgreSQL
work added in Phase 5. The roadmap marks both complete, even though the
original MVP scope is limited to files and Git.

## Core MVP: files and Git (Phases 1–3)

### Workspace setup and configuration

- `rewind init [path]` initializes a workspace and writes
  `.rewind/config.yaml`; running it again on a valid workspace is safe.
- Workspace discovery resolves canonical paths and rejects unsafe roots or
  nested workspace initialization.
- Strict YAML configuration supports file include, exclude, sensitive, and
  maximum-size rules.
- XDG data and state directories keep snapshot data outside the project and
  restrict private data directory permissions.

### Snapshot capture and storage

- `rewind save <name>` captures tracked and eligible untracked files, file
  modes, symlink targets, Git state, and staged file content.
- `.gitignore`, configured exclusions, sensitive patterns, and the file size
  limit are honored. Explicit include rules can opt files back in.
- Rewind's own `.rewind/` directory is never captured or restored, so a
  restore cannot change the settings that govern restore.
- Files are stored as SHA-256 content-addressed blobs, so identical content is
  deduplicated and verified when read.
- SQLite stores workspace registrations and snapshot metadata. Snapshot
  manifests record captured files, Git details, skipped paths, warnings, and
  status.
- A workspace lock serializes operations for that workspace. A file changing
  during capture is reported and can make the snapshot partial.

### Snapshot management and inspection

- `rewind list` shows saved snapshots.
- `rewind inspect <snapshot>` shows snapshot metadata and supports file listing
  and integrity verification.
- `rewind delete <snapshot>` removes a selected snapshot with confirmation
  unless explicitly bypassed.
- `rewind status` summarizes the workspace, Git state, and latest snapshot.
- Snapshot references support names and unambiguous ID prefixes.

### Diff and restore

- `rewind diff <snapshot>` compares the saved file manifest with the current
  workspace and reports created, modified, deleted, and mode-changed files,
  plus Git drift.
- `rewind restore <snapshot> --dry-run` displays the plan without changing
  files.
- Restore verifies blobs, takes a recovery snapshot, checks paths again before
  changing them, and verifies the result afterward.
- Restore can rewrite or delete workspace files and has a `--keep-new` option
  for files created since the snapshot. Writes are confined to the workspace
  root; symlinks are not followed out of it.
- Restore does not change Git refs, HEAD, or the staging index. It reports Git
  drift instead. Empty directories and modification times are not restored.

## Implemented extension: Docker Compose (Phase 4)

- Workspaces with a Compose file can capture service configuration and
  available runtime state, including image references, ports, healthcheck
  presence, container state, health, and image IDs.
- Captured Compose fields use an allow-list so interpolated environment values,
  secrets, and config contents are not stored.
- `rewind diff` includes service state changes. Restore plans service actions;
  applying them requires the `--services` opt-in.
- Service restore uses `docker stop` and `docker compose up` with pulling
  disabled, then checks the result. It does not remove containers, volumes, or
  images. Volume data is not captured.
- If Docker is unavailable, Compose configuration can still be captured while
  runtime state is marked unknown.

## Implemented extension: PostgreSQL (Phase 5)

- Databases listed under `databases:` in `.rewind/config.yaml` are dumped
  with `pg_dump --format=custom` on every save, along with exact per-table
  row counts. No other database is ever contacted.
- Targets must be a Compose service (tools run inside the container) or a
  loopback host / Unix socket. Remote hosts, remote Docker endpoints, system
  databases, and password fields are rejected.
- `rewind diff` reports tables created or dropped and row count changes.
- Restore requires `allow_restore: true` and the `--databases` opt-in. It
  restores into a temporary database and swaps it in only if `pg_restore`
  succeeds; the current database is dumped into the recovery snapshot first.
  Table names and row counts are verified afterward.
- Dumps are stored unencrypted in the private data directory and are not
  deduplicated between saves.

## CLI and developer-facing behavior

- `rewind version` reports build information. Commands use Cobra and return
  errors with non-zero exit status.
- Diagnostic logs go to stderr; command results go to stdout. A log level can
  be selected with `--log-level` or `REWIND_LOG_LEVEL`.
- Build and maintenance targets are provided by the Makefile, including
  `make build`, `make test`, `make vet`, and `make check`.

## Not implemented yet

- Pack files, compression, garbage collection, retention, and encryption
  (Phase 6; next on the roadmap).
- Context switching, agent hooks, a background agent, and dashboard (Phases
  7–9).
- Cloud sync, accounts, Kubernetes, process or terminal restoration, and
  full operating-system snapshots (out of scope).

For design details and safety constraints, see
[Architecture](ARCHITECTURE.md), [MVP Scope](MVP_SCOPE.md), and
[Roadmap](ROADMAP.md).
