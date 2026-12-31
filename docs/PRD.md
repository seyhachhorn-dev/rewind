# Rewind: Product Requirements Document

> **Git saves your code. Rewind saves your workspace.**

| | |
|---|---|
| Status | Living document |
| Current release | `v0.1.1` (files and Git). Docker Compose and PostgreSQL support are on `main`, untagged (`v0.2.0` proposed) |
| Platform | Linux |
| Related | [CORE_FEATURES.md](CORE_FEATURES.md), [ROADMAP.md](ROADMAP.md), [HLD.md](HLD.md), [SECURITY.md](SECURITY.md) |

Status labels used throughout: ✅ Implemented · 🟡 Partial · ⏳ Planned · 💡 Proposed.

## 1. Product vision

Rewind is a local-first command-line tool that lets developers **checkpoint,
compare, and restore the full state of a development workspace**. That
covers the files Git tracks, and also untracked files, local configuration,
Docker Compose services, and local databases.

Developers should be able to try something risky (a dependency upgrade, a
migration, a run of an AI coding agent) knowing that one command shows
what changed and one command puts it back.

## 2. Problem statement

Git manages committed source code well. It does not manage the rest of a
working environment:

- Untracked and uncommitted work, local config files, and generated
  artifacts are easy to lose.
- `git stash` and `git checkout` change the working tree as a side effect
  and do not cover ignored files.
- A failed migration can destroy local database state that took hours to
  build.
- AI coding agents change many files, dependencies, and configuration at
  once, which makes the changes hard to review and harder to undo.
- Switching tasks means reconstructing which services were running and
  which configuration applied.

Existing tools each cover part of this: filesystem snapshots (btrfs, ZFS),
backup tools (restic, borg), editor and agent checkpoints, Dev Containers.
None of them gives a per-project, safe *diff → plan → restore* workflow
that runs as a normal user on any filesystem. See
[HLD.md](HLD.md#architectural-decisions-and-trade-offs).

## 3. Target users

| Persona | Context | Primary need |
|---|---|---|
| **Agent user** | Runs Claude Code, Codex, or similar tools on real projects | Checkpoint before a run, review the changes afterwards, roll back |
| **Backend developer** | Works on services with Docker Compose and a local PostgreSQL | Undo a bad migration or a broken environment quickly |
| **Experimenter** | Tries dependency upgrades and refactors | Cheap checkpoints and a reliable way back |
| **Contributor / maintainer** | Builds Rewind itself | Clear architecture, strong safety guarantees, good tests |

## 4. Product objectives

1. **Safety first.** Never silently overwrite or destroy developer data.
   Every restore can be undone.
2. **Fast, frequent checkpoints.** Saving unchanged content costs reads,
   not writes.
3. **Explicit control.** Destructive or external actions (services,
   databases) are opt-in.
4. **Local and offline.** No accounts, no network services, no cloud.
5. **Honest reporting.** Partial captures and failures are always visible.
   Nothing is claimed to be atomic when it is not.

## 5. User stories

| ID | As a… | I want to… | So that… | Status |
|---|---|---|---|---|
| US-01 | developer | initialize Rewind in a project | it knows which directory it manages | ✅ Implemented |
| US-02 | developer | save a named checkpoint | I can come back to this exact state | ✅ Implemented |
| US-03 | developer | list and inspect checkpoints | I know what each one contains | ✅ Implemented |
| US-04 | agent user | see what changed since a checkpoint | I can review an agent's work | ✅ Implemented |
| US-05 | agent user | preview a restore without changing anything | I know exactly what will happen | ✅ Implemented |
| US-06 | developer | restore a checkpoint | I get my working state back | ✅ Implemented |
| US-07 | developer | undo a restore | a wrong restore costs nothing | ✅ Implemented |
| US-08 | developer | keep secrets out of snapshots by default | `.env` files and keys are not copied around | ✅ Implemented |
| US-09 | backend developer | restore which Compose services were running | my environment matches the checkpoint | ✅ Implemented |
| US-10 | backend developer | snapshot and restore my local database | a failed migration is reversible | ✅ Implemented |
| US-11 | developer | reclaim disk space from deleted snapshots | storage does not grow forever | ⏳ Planned (Phase 6) |
| US-12 | developer | opt sensitive files in, encrypted | I can checkpoint local secrets safely | ⏳ Planned (Phase 6) |
| US-13 | developer | switch between named contexts | I can change tasks in one command | ⏳ Planned (Phase 7) |
| US-14 | agent user | get automatic checkpoints before an agent runs | I never forget to save | ⏳ Planned (Phase 8) |
| US-15 | agent user | roll back only some paths | I keep the good parts of an agent's work | ⏳ Planned (Phase 8) |
| US-16 | developer | browse a timeline in a local UI | history is easy to explore | ⏳ Planned (Phase 9) |

## 6. Functional requirements

### Workspace

| ID | Requirement | Status |
|---|---|---|
| FR-01 | `rewind init [path]` creates `.rewind/config.yaml`; re-running on a valid workspace changes nothing | ✅ Implemented |
| FR-02 | Refuse unsafe roots: `/`, `$HOME`, directories overlapping Rewind's data directory, nested workspaces, a symlinked `.rewind` | ✅ Implemented |
| FR-03 | Commands find the workspace by walking up from the current directory | ✅ Implemented |
| FR-04 | Workspaces are registered in the metadata database with a random ID | ✅ Implemented |
| FR-05 | Re-link a workspace after it is moved | ⏳ Planned |

### Capture

| ID | Requirement | Status |
|---|---|---|
| FR-10 | `rewind save <name>` captures tracked and untracked files, file modes, and symlinks (recorded, never followed) | ✅ Implemented |
| FR-11 | Honor `.gitignore`, `snapshot.exclude`, `snapshot.sensitive`, and `snapshot.max_file_size_mb` (default 100); `snapshot.include` overrides all of them | ✅ Implemented |
| FR-12 | Record Git branch, HEAD, upstream, per-file staged/unstaged status, and the staged content of each staged file | ✅ Implemented |
| FR-13 | Never capture `.git/` or `.rewind/` as files | ✅ Implemented |
| FR-14 | Detect files that change during capture and mark the snapshot `partial` | ✅ Implemented |
| FR-15 | Snapshot names are 1–100 characters from `[A-Za-z0-9._-]`, start with a letter or digit, and are unique per workspace | ✅ Implemented |
| FR-16 | Capture Docker Compose service configuration and runtime state without environment values | ✅ Implemented |
| FR-17 | Dump configured local PostgreSQL databases on every save | ✅ Implemented |

### Inspection and comparison

| ID | Requirement | Status |
|---|---|---|
| FR-20 | `rewind list` shows snapshots, newest first, including their kind (`user` / `recovery`) | ✅ Implemented |
| FR-21 | `rewind inspect <ref>` shows details; `--files` lists entries; `--verify` re-hashes all content | ✅ Implemented |
| FR-22 | Snapshot references accept a name or an ID prefix of at least 4 hex characters; typos get "did you mean" suggestions | ✅ Implemented |
| FR-23 | `rewind diff <ref>` reports created, modified, deleted, mode, and type changes grouped by category, plus Git drift, service drift, and table and row-count changes | ✅ Implemented |
| FR-24 | Diff output never contains file contents or environment values | ✅ Implemented |
| FR-25 | `rewind status` summarizes the workspace, Git, services, databases, and the latest snapshot | ✅ Implemented |

### Restore

| ID | Requirement | Status |
|---|---|---|
| FR-30 | `rewind restore <ref> --dry-run` prints the exact plan and changes nothing | ✅ Implemented |
| FR-31 | Restore asks for confirmation unless `--yes`. Non-interactive input without `--yes` is refused | ✅ Implemented |
| FR-32 | Before changing anything, verify the integrity of every blob the restore needs | ✅ Implemented |
| FR-33 | Save a recovery snapshot first, and abort unless it covers every path and provider about to change | ✅ Implemented |
| FR-34 | Re-check each path just before changing it; skip and report anything changed since planning | ✅ Implemented |
| FR-35 | Delete files created since the snapshot unless `--keep-new` | ✅ Implemented |
| FR-36 | Never touch ignored, excluded, or sensitive files, or paths the snapshot skipped | ✅ Implemented |
| FR-37 | Never modify Git refs, HEAD, or the index; report drift instead | ✅ Implemented |
| FR-38 | `--services` starts and stops Compose services to match the snapshot | ✅ Implemented |
| FR-39 | `--databases` replaces databases marked `allow_restore: true` using a temporary-database swap | ✅ Implemented |
| FR-40 | Restore selected paths only | ⏳ Planned (Phase 8) |
| FR-41 | Optionally restore the Git index from captured staged content | 💡 Proposed |

### Lifecycle

| ID | Requirement | Status |
|---|---|---|
| FR-50 | `rewind delete <ref>` removes a snapshot from the index after confirmation | ✅ Implemented |
| FR-51 | Garbage collection of unreferenced blobs | ⏳ Planned (Phase 6) |
| FR-52 | Retention policies (e.g. prune old recovery snapshots) | ⏳ Planned (Phase 6) |
| FR-53 | `rewind switch <context>` | ⏳ Planned (Phase 7) |

## 7. Non-functional requirements

| ID | Category | Requirement | Status |
|---|---|---|---|
| NFR-01 | Safety | No restore without a verified recovery snapshot. A failed database restore leaves the original untouched | ✅ Implemented |
| NFR-02 | Integrity | Content is addressed by SHA-256. Manifests are validated on write and read. Crashes leave no partial blobs and no half-indexed snapshots | ✅ Implemented |
| NFR-03 | Confinement | Restore writes only inside the workspace (`os.Root`) and never through symlinked parent directories | ✅ Implemented |
| NFR-04 | Privacy | Secrets are excluded by default. The data directory is `0700`, blobs are `0400`. Logs and diffs never print content | ✅ Implemented |
| NFR-05 | Concurrency | One state-changing operation per workspace at a time (`flock`) | ✅ Implemented |
| NFR-06 | Performance | Measured on 20,000 small files: first save **1.4 s**, unchanged re-save **0.7 s** (0 new bytes) | ✅ Implemented (measured) |
| NFR-07 | Storage efficiency | 7 MB of small-file content used **86 MB** on disk, because each blob is a separate file (4 KiB minimum). Pack files are planned | 🟡 Partial |
| NFR-08 | Offline | No network access at runtime. Docker restore uses `--pull never` | ✅ Implemented |
| NFR-09 | Portability | Linux supported; macOS experimental (builds, CI-tested, case-insensitive filesystem guard in restore); native Windows not supported (needs `LockFileEx`, ACL checks, `npipe://`), WSL2 works | 🟡 Partial |
| NFR-10 | Distribution | Single static binary (`CGO_ENABLED=0`, pure-Go SQLite) | ✅ Implemented (build), ⏳ release artifacts planned |
| NFR-11 | Least privilege | State-changing commands refuse to run as root unless `REWIND_ALLOW_ROOT=1` | ✅ Implemented |

## 8. MVP scope

The MVP is `v0.1.0`, made of Phases 1–3: a single Linux workspace with
file and Git snapshots, `init`, `status`, `save`, `list`, `inspect`,
`diff`, `restore` (with dry run, recovery snapshot, and verification),
`delete`, and `version`.

Phases 4 (Docker Compose) and 5 (PostgreSQL) extend the MVP and are
implemented on `main`.

## 9. Out of scope

- Cloud synchronization, accounts, and authentication
- Kubernetes
- Restoring live processes or memory, and exact terminal sessions
- Full operating-system snapshots
- Distributed or multi-machine operation
- Acting as a security sandbox. Rewind is a checkpoint and recovery tool.
  It cannot undo network calls, `git push`, or changes outside the
  workspace.

## 10. Acceptance criteria (MVP)

1. Save → modify → restore produces byte-identical content and identical
   permission bits for every captured file. `rewind diff` then reports
   *No differences*.
2. Restoring the recovery snapshot returns the workspace to its
   pre-restore state.
3. A corrupt or missing blob aborts the restore before any file changes.
4. A file edited between planning and applying is never overwritten.
5. Restore never writes outside the workspace and never follows a
   symlinked parent directory.
6. Files matching `snapshot.sensitive` are never stored unless included
   explicitly. A test scans the data directory to enforce this.
7. An interrupted save never corrupts existing snapshots.

All seven are covered by automated tests (see `internal/restore`,
`internal/snapshot`, `internal/provider/filesystem`).

## 11. Success metrics (💡 Proposed)

These are not yet measured.

| Metric | Target |
|---|---|
| Data-loss bugs reported against restore | 0 |
| Unchanged re-save of a 20k-file workspace | < 1 s |
| Restore round-trip mismatches in CI | 0 |
| Time from install to first successful restore | < 5 minutes |
| On-disk overhead for small files after pack files ship | < 1.5× content size |
| External contributors with merged PRs | ≥ 3 within six months of the first public release |
