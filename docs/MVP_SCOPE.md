# MVP Scope (v0.1.0)

> **Historical document.** This records the scope of the v0.1.0 release
> (files and Git only). Docker Compose and PostgreSQL support has since been
> added on `main`. For current requirements see [PRD.md](PRD.md); for
> feature status see [CORE_FEATURES.md](CORE_FEATURES.md).

The first functional release covers **filesystem and Git snapshots only**
for a single workspace on Linux.

## Commands

| Command | Phase | Status |
|---|---|---|
| `rewind version` | 1 | done |
| `rewind init [path]` | 1 | done |
| `rewind status` | 2 | done |
| `rewind save <name>` | 2 | done |
| `rewind list` | 2 | done |
| `rewind inspect <snapshot>` | 2 | done |
| `rewind delete <snapshot>` | 2 | done |
| `rewind diff <snapshot>` | 3 | done |
| `rewind restore <snapshot> --dry-run` | 3 | done |
| `rewind restore <snapshot>` | 3 | done |

## In scope

- Capture workspace files, honoring exclude, sensitive and include rules.
  This includes untracked files that are not excluded.
- Record Git HEAD, branch, dirty state, and staged vs unstaged changes.
- Content-addressable, deduplicated, integrity-verified blob storage.
- SQLite metadata. Workspace registry.
- File-level diff against a snapshot (created / modified / deleted, mode changes).
- Restore with dry-run, confirmation, a recovery snapshot first, and writes
  confined to the workspace root.
- Workspace locking.

## Explicitly out of scope for v0.1.0

Docker and PostgreSQL providers (Phases 4–5), compression and encryption
(Phase 6), `rewind switch` (Phase 7), agent hooks (Phase 8), daemon and
dashboard (Phase 9). Also: cloud sync, auth, Kubernetes, process or terminal
restoration, and OS-level snapshots.

## Definition of done for v0.1.0

- Save → modify → restore round-trips byte-identical content and file
  modes for every captured file.
- A failed or interrupted save never corrupts existing snapshots.
- A restore never writes outside the workspace root, never follows
  symlinks out of it, and always leaves a recovery snapshot.
- Sensitive files are never captured without explicit opt-in (test-enforced).
