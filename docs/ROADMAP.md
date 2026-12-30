# Roadmap

Rewind is built in phases. Other docs refer to these phase numbers.

| Phase | Scope | Status |
|---|---|---|
| 1 | Foundation: CLI, config, XDG storage, `init`, `version` | ✅ v0.1.0 |
| 2 | File and Git snapshots: blob store, metadata DB, `save`, `list`, `inspect`, `delete`, `status` | ✅ v0.1.0 |
| 3 | Comparison and restore: `diff`, `restore` (dry run, recovery snapshots, verification) | ✅ v0.1.0 |
| 4 | Docker Compose: capture Compose config and service state; provider interface | ✅ |
| 5 | PostgreSQL: logical backups of explicitly configured local databases | ✅ |
| 6 | Storage: pack files, compression, garbage collection, retention, encryption of opted-in secrets | next |
| 7 | Context switching: `rewind switch`, managed services, port-conflict detection | |
| 8 | AI coding agent workflows: automatic pre-agent checkpoints, selective rollback, hooks | |
| 9 | Background agent and local dashboard (Rewind Studio) | |
| 10 | Distribution: release binaries, install script, benchmarks, security review | |

Out of scope: cloud sync, accounts, Kubernetes, process/terminal restoration,
full OS snapshots.

Known limitations of the current release and the phase that addresses
each are listed in [STORAGE_DESIGN.md](STORAGE_DESIGN.md#known-limitations-addressed-in-phase-6)
and [ARCHITECTURE.md](ARCHITECTURE.md).
