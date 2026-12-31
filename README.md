# Rewind

**Git saves your code. Rewind saves your workspace.**

Rewind is a local-first command-line tool that captures, compares, and
restores the state of a development workspace: tracked *and* untracked
files, Git state, Docker Compose services, and local PostgreSQL databases.
It is a single Go binary with no server, account, or network dependency.

> **Status: early development.** The files-and-Git core (v0.1.x) and the
> Docker Compose and PostgreSQL integrations (on `main`, to be released as
> v0.2.0) are implemented and tested, but Rewind is not yet battle-tested.
> Do not rely on it as your only backup.

**Platforms:** Linux is supported. macOS is **experimental**: it builds and
its test suite runs in CI, but it has not been used much in practice.
Windows is not supported natively; use [WSL2](https://learn.microsoft.com/windows/wsl/),
where Rewind runs as on Linux.

## The problem

Git versions committed source code. Everything else a developer depends on
is unprotected:

- uncommitted and untracked work, local configuration, and scratch files;
- the database a migration just broke;
- which containers were running, on which images and ports;
- the state before an AI coding agent edited thirty files, added
  dependencies, and changed configuration.

Recovering from these usually means reconstructing the environment by hand.
Rewind lets you **checkpoint before something risky, inspect what changed,
and roll back with one command**, safely.

## Goals

- **Safe by default:** never silently overwrite or destroy developer data.
  Every restore is previewable and undoable.
- **Local-first:** works offline; all data stays on your machine.
- **Explicit control:** nothing sensitive or external (secrets, databases,
  services) is touched unless you opt in.
- **Lightweight:** one static binary, a handful of dependencies, fast on
  ordinary projects.

## Core features

| Feature | Status |
|---|---|
| Workspace initialization and discovery | ✅ Implemented |
| Snapshots of tracked and untracked files, modes, and symlinks | ✅ Implemented |
| Git state: branch, HEAD, upstream, staged vs unstaged changes | ✅ Implemented |
| Content-addressable, deduplicated, integrity-checked storage | ✅ Implemented |
| `diff`: compare the workspace with a snapshot | ✅ Implemented |
| Safe restore: dry run, recovery snapshot, verification | ✅ Implemented |
| Docker Compose service capture and restore (`--services`) | ✅ Implemented |
| PostgreSQL snapshots and swap-based restore (`--databases`) | ✅ Implemented |
| AI coding agent checkpoints | 🟡 Manual workflow today; hooks planned |
| Garbage collection, retention, compression, encryption | ⏳ Planned (Phase 6) |
| `rewind switch` context switching | ⏳ Planned (Phase 7) |
| Background agent and local dashboard (Rewind Studio) | ⏳ Planned (Phase 9) |

Details for each feature: [docs/CORE_FEATURES.md](docs/CORE_FEATURES.md).

## Technology stack

Go 1.26 · [Cobra](https://github.com/spf13/cobra) (CLI) ·
[go.yaml.in/yaml/v3](https://github.com/yaml/go-yaml) (configuration) ·
[modernc.org/sqlite](https://modernc.org/sqlite) (pure-Go SQLite for
metadata) · SHA-256 content-addressable blob store · the `git`,
`docker compose`, and PostgreSQL client CLIs for integrations.
Rationale and alternatives: [docs/TECH_STACK.md](docs/TECH_STACK.md).

## Installation

Requires Linux (or experimental macOS, or WSL2 on Windows) and Go 1.26 or
newer. Integrations additionally need `git`,
Docker with Compose v2+, and (for host-mode databases) PostgreSQL client
tools.

```bash
git clone https://github.com/seyhachhorn-dev/rewind
cd rewind
make install        # installs rewind into $(go env GOPATH)/bin
rewind version
```

Make sure `$(go env GOPATH)/bin` (usually `~/go/bin`) is on your `PATH`.
Prebuilt release binaries are planned ([roadmap](docs/ROADMAP.md)).

## Usage

```bash
cd my-project
rewind init                          # creates .rewind/config.yaml (safe to commit)
rewind save before-agent             # snapshot the workspace
rewind list                          # snapshots in this workspace
rewind status                        # workspace, Git, services, latest snapshot
rewind inspect before-agent --files  # details; --verify re-hashes all content
rewind diff before-agent             # what changed since the snapshot
rewind restore before-agent -n       # dry run: print the restore plan
rewind restore before-agent          # asks y/N, saves a recovery snapshot, restores
rewind delete before-agent           # asks y/N (or --yes)
```

Snapshots are referenced by name or by an ID prefix of at least four
characters. A mistyped name suggests the closest match.

### Checkpointing an AI coding agent

```bash
rewind save before-agent
# ... run Claude Code, Codex, or another agent ...
rewind diff before-agent
rewind restore before-agent --dry-run
rewind restore before-agent          # prints: To undo: rewind restore recovery-…
```

Rewind is a checkpoint and recovery tool, **not a sandbox**. It cannot undo
what happens outside the workspace (network calls, other directories,
`git push`), and it cannot restore sensitive files such as `.env` unless
you opted them in.

### Services and databases

```bash
rewind restore before-agent --services       # also start/stop Compose services
rewind restore before-migration --databases  # also replace configured databases
```

Databases are only touched if you list them in `.rewind/config.yaml` and
set `allow_restore: true`. Only local targets (a Compose service, or
`localhost` / `127.0.0.1` / `::1` / a Unix socket) are accepted:

```yaml
databases:
  - name: app
    type: postgres
    compose_service: db      # tools run inside the container
    database: app_dev
    user: postgres
    allow_restore: true
```

### What restore changes and never changes

Restore rewrites modified and deleted files, deletes files created since
the snapshot (`--keep-new` keeps them), and reverts permission changes.
Before changing anything it verifies the snapshot's content and saves a
**recovery snapshot** of the current state.

It never touches ignored, excluded, or sensitive files (for example
`node_modules/`, `.env`); Git branches, HEAD, or the staging area (drift is
reported instead); or Rewind's own `.rewind/` settings.

## Architecture overview

```mermaid
flowchart LR
    dev["Developer or AI agent"] --> cli["rewind CLI"]
    cli --> core["Snapshot, diff and restore engines"]
    core --> fs["Workspace files"]
    core --> git["git CLI"]
    core --> prov["Service providers"]
    prov --> docker["docker compose"]
    prov --> pg["PostgreSQL tools"]
    core --> store["Blob store and SQLite metadata in XDG data dir"]
```

Files and Git are the core of every snapshot. Service providers (Docker
Compose, PostgreSQL) add optional sections. Content lives in a SHA-256
content-addressable blob store, and each snapshot is a validated JSON
manifest indexed in SQLite. See [docs/HLD.md](docs/HLD.md) and
[docs/LLD.md](docs/LLD.md).

| What | Location |
|---|---|
| Workspace config (safe to commit) | `<project>/.rewind/config.yaml` |
| Snapshot content and metadata | `$XDG_DATA_HOME/rewind` (default `~/.local/share/rewind`, mode 0700) |
| Workspace locks | `$XDG_STATE_HOME/rewind` (default `~/.local/state/rewind`) |

| Environment variable | Purpose |
|---|---|
| `REWIND_LOG_LEVEL` | `debug`, `info`, `warn` (default), `error`; logs go to stderr |
| `REWIND_ALLOW_ROOT` | set to `1` to allow running as root (not recommended) |
| `XDG_DATA_HOME`, `XDG_STATE_HOME`, … | standard overrides; relative values are ignored |

## Development status

| Release | Contents |
|---|---|
| v0.1.0 | Files and Git: init, save, list, inspect, diff, restore, delete |
| v0.1.1 | Snapshot name suggestions, clearer dry-run output |
| `main` (planned v0.2.0) | Docker Compose and PostgreSQL providers |
| Next | Phase 6: storage optimization, garbage collection, encryption |

## Documentation

| Document | Contents |
|---|---|
| [PRD](docs/PRD.md) | Product requirements, users, scope, acceptance criteria |
| [Core features](docs/CORE_FEATURES.md) | Every feature, its status, behavior, and limits |
| [Tech stack](docs/TECH_STACK.md) | Technologies, reasons, alternatives, trade-offs |
| [High-level design](docs/HLD.md) | Architecture, components, flows, decisions |
| [Low-level design](docs/LLD.md) | Packages, types, algorithms, sequence diagrams |
| [Database design](docs/DATABASE_DESIGN.md) | SQLite schema, migrations, integrity |
| [Storage design](docs/STORAGE_DESIGN.md) | Blob store, manifests, crash safety |
| [Security](docs/SECURITY.md) | Threat model, safeguards, known limitations |
| [Roadmap](docs/ROADMAP.md) | Phases, status, risks |
| [Contributing](CONTRIBUTING.md) | Setup, conventions, PR process |

## License

[MIT](LICENSE)
