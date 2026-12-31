# Technology Stack

This document lists every technology Rewind uses, why it was chosen, what
it is responsible for, and what was considered instead. Versions are taken
from `go.mod` and the tools Rewind was tested against.

Status labels: ✅ Implemented · 🟡 Partial · ⏳ Planned · 💡 Proposed.

Related: [HLD](HLD.md) · [LLD](LLD.md) · [Security](SECURITY.md) ·
[Roadmap](ROADMAP.md)

## Summary

| Category | Technology | Version | Status |
|---|---|---|---|
| Language | Go | 1.26.8 (`go.mod`) | ✅ |
| CLI | Cobra (+ pflag) | v1.10.2 | ✅ |
| Configuration | `go.yaml.in/yaml/v3` | v3.0.6 | ✅ |
| Metadata database | SQLite via `modernc.org/sqlite` (pure Go) | v1.64.0 | ✅ |
| Content storage | SHA-256 content-addressable blob store (stdlib) | — | ✅ |
| Logging | `log/slog` (stdlib) | — | ✅ |
| Git integration | `git` CLI | tested with 2.53 | ✅ |
| Docker integration | `docker compose` CLI | tested with Compose 5.8.1 | ✅ |
| Database integration | `pg_dump`, `pg_restore`, `psql` | tested with PostgreSQL 17 | ✅ |
| Testing | `go test` with `-race` | — | ✅ |
| CI | GitHub Actions | — | ✅ |
| Distribution | `make install` / `go install` | — | 🟡 (no release binaries yet) |
| Compression | Zstandard | — | ⏳ Phase 6 |
| Encryption | AES-256-GCM | — | ⏳ Phase 6 |
| Filesystem watching | fsnotify | — | ⏳ Phase 9 |
| Local API / daemon | `net/http`, systemd user service | — | ⏳ Phase 9 |
| Dashboard | Vue 3 + TypeScript + Tailwind (from the product vision) | — | ⏳ Phase 9, not started |

Direct Go dependencies: **three** (Cobra, YAML, SQLite). Everything else is
the standard library or an external CLI that the developer already has
installed.

> **Known issue:** `go.mod` currently marks `modernc.org/sqlite` as
> `// indirect` even though it is imported directly. Running `go mod tidy`
> fixes it. It has no runtime effect, but it misleads readers and tooling.
> See [Roadmap: technical debt](ROADMAP.md).

## Planned stack vs actual stack

The original product vision proposed a stack. These are the deliberate
deviations:

| Proposed | Actual | Why |
|---|---|---|
| Docker Go SDK | `docker compose` CLI | The SDK does not implement Compose (project files, interpolation, service model) and pulls in a large dependency tree. The CLI is authoritative and already installed. |
| fsnotify | not used yet | No component needs to watch files until the background agent (Phase 9). |
| Zstandard | not used yet | Compression belongs with the pack-file redesign (Phase 6). Adding it now would change the blob format twice. |
| AES-256-GCM | not used yet | Encryption needs a key-management design first (Phase 6, see [Security](SECURITY.md)). |
| systemd, `net/http` | not used yet | No daemon or API exists; the CLI is the only interface. |
| Vue 3 dashboard | not started | Explicitly last on the roadmap. It is not a requirement for any current feature. |

## CLI and user interface

**Cobra** (`internal/cli`) ✅

- *Responsibility:* command tree, flags, help text, argument validation,
  shell completion (`rewind completion`).
- *Why:* the de facto standard for Go CLIs (used by kubectl, gh, Hugo). It
  gives consistent help output and subcommand structure for free.
- *Alternatives:* `urfave/cli` (similar, smaller community in infra
  tools); the stdlib `flag` package (no subcommands or help generation).
- *Trade-offs:* adds `pflag` and `mousetrap` transitively. The command tree
  is built by a function (`NewRootCommand`) rather than package globals, so
  tests can run commands in-process in isolation.

Output conventions: results go to stdout, diagnostics (slog) to stderr,
and errors are printed once with exit code 1. Destructive commands
(`restore`, `delete`) refuse to prompt when stdin is not a terminal and
require `--yes` instead.

## Core application engine

**Go 1.26** ✅

- *Why:* single static binary (`CGO_ENABLED=0`), fast startup, strong
  standard library for filesystems, hashing, and processes, plus easy
  cross-compilation for future macOS/Windows support.
- *Stdlib features Rewind relies on:*
  - `os.Root` (Go 1.24, with `Rename`, `Symlink`, `Chmod`, `MkdirAll`,
    `Lstat`, `Readlink` added in Go 1.25): confines restore writes and
    capture reads to the workspace at the system-call level.
  - `embed`: SQL migrations are compiled into the binary.
  - `log/slog`: structured logging.
  - `crypto/sha256`, `crypto/rand`: content hashes and IDs.
  - `syscall.Flock`: per-workspace locks.
- *Alternatives:* Rust (stronger guarantees, slower iteration for this
  team), Python/Node (runtime dependency, slower filesystem work).
- *Trade-off:* the minimum Go version is high (1.26), because `os.Root`'s
  full API is essential for safe restore.

## Database

**SQLite via `modernc.org/sqlite`** ✅ (`internal/storage/metadata`)

- *Responsibility:* the workspace registry and snapshot index (names,
  status, counts, manifest hash, blob references). It holds **no file
  content**.
- *Why SQLite:* embedded, transactional, single file, zero administration,
  works offline. It suits a per-user tool with low write volume.
- *Why the modernc driver:* pure Go, so builds stay `CGO_ENABLED=0` and
  static. `mattn/go-sqlite3` needs cgo and a C toolchain.
- *Trade-offs:* larger binary (about 10 MB total) and somewhat slower
  queries than cgo SQLite. That is irrelevant at Rewind's query volume.
- *Configuration:* WAL journal, `synchronous=FULL`, foreign keys on,
  5-second busy timeout, `BEGIN IMMEDIATE` transactions.
  Details: [Database design](DATABASE_DESIGN.md).

## Filesystem and blob storage

**Custom SHA-256 content-addressable store** ✅ (`internal/storage/blob`)

- *Responsibility:* store file contents, staged Git blobs, manifests, and
  database dumps once each, named by hash, verifiable on read.
- *Why build it:* the requirements are narrow (hash, write-if-absent,
  verify) and need about 200 lines. Crash safety comes from a temp file,
  `fsync`, and a no-clobber `link(2)`.
- *Alternatives:* embedding restic or kopia as a library. They offer
  excellent dedup and encryption, but they are large, repository-shaped
  dependencies with features Rewind would work against.
- *Trade-off:* one file per blob costs a full filesystem block per small
  file (measured: 7 MB of content used 86 MB on disk). Pack files are
  planned for Phase 6. Details: [Storage design](STORAGE_DESIGN.md).

## Configuration

**YAML via `go.yaml.in/yaml/v3`** ✅ (`internal/config`)

- *Responsibility:* `.rewind/config.yaml`: snapshot include, exclude and
  sensitive rules, the size limit, and database definitions.
- *Why YAML:* readable, comment-friendly, and familiar from Compose and CI
  files. `go.yaml.in/yaml/v3` is the maintained successor of
  `gopkg.in/yaml.v3`.
- *Safety choices:* strict decoding (`KnownFields`), so a typo such as
  `exlude:` fails loudly; omitted keys keep safe defaults; schema
  `version` checks; database targets validated as local-only.
- *Alternatives:* TOML (less familiar to the target users), JSON (no
  comments).
- *Paths:* XDG Base Directory conventions (`internal/xdg`); relative XDG
  values are ignored per the specification.

## Git integration

**`git` CLI** ✅ (`internal/provider/git`)

- *Responsibility:* repository root and prefix, HEAD, branch, upstream and
  ahead/behind, per-file staged and unstaged status
  (`status --porcelain=v2 -z`), staged blob content (`cat-file`), and
  ignore rules (`ls-files --others --ignored --exclude-standard
  --directory`).
- *Why the CLI:* Git's ignore semantics, index format, worktrees, and
  submodules are subtle; the CLI is authoritative. Machine-readable
  porcelain v2 output is stable.
- *Alternatives:* `go-git` (pure Go, but incomplete parity for ignore rules
  and index edge cases), `libgit2` (cgo).
- *Hardening:* every call passes `-c core.fsmonitor=false` (a repository's
  config could otherwise execute a hook), `GIT_OPTIONAL_LOCKS=0`,
  `GIT_TERMINAL_PROMPT=0`, and `LC_ALL=C`.

## Docker integration

**`docker compose` CLI** ✅ (`internal/provider/docker`)

- *Responsibility:* capture service config (allow-listed fields only),
  container state, health, and image IDs; on restore, `docker stop` and
  `docker compose up --detach --pull never --wait`.
- *Why the CLI:* Compose is implemented in the CLI, not in the Engine API
  or the Go SDK.
- *Compatibility:* parses both JSON-array and one-object-per-line output,
  which vary between Compose versions. Requires Compose v2 with `--wait`
  support.
- *Trade-off:* output formats can change between Compose releases. The
  parsing is covered by fixture-based tests plus a real-Docker test.

## PostgreSQL integration

**`pg_dump` / `pg_restore` / `psql`** ✅ (`internal/provider/postgres`)

- *Responsibility:* custom-format dumps, exact per-table row counts, and
  swap-based restore through a temporary database.
- *Why logical dumps:* portable, version-tolerant, and work without
  filesystem access to the server.
- *Execution modes:* inside the Compose service container (recommended;
  the tool version always matches the server) or locally against a
  loopback host or socket.
- *Alternatives:* volume or filesystem snapshots (require stopping the
  server and root access), Neon-style branching (cloud), template databases
  (require the same cluster and no active connections).

## Security

| Mechanism | Technology | Status |
|---|---|---|
| Content integrity | SHA-256 | ✅ |
| Confinement | `os.Root`, `O_NONBLOCK`, path validation | ✅ |
| Locking | `flock(2)` | ✅ |
| Encryption at rest | AES-256-GCM (proposed) | ⏳ |
| Key management | OS keyring or passphrase-derived key (proposed) | 💡 |
| Vulnerability scanning | `govulncheck` in CI (proposed) | 💡 |

See [Security](SECURITY.md).

## Testing

- `go test ./...` with the race detector (`make test`, `make check`).
  There are 153 test functions in 19 packages.
- Tests isolate `HOME`, `XDG_*`, and Git config (`GIT_CONFIG_GLOBAL`,
  `GIT_CEILING_DIRECTORIES`) so they never touch the developer's real
  environment.
- Docker and PostgreSQL providers have fixture-based unit tests that run
  anywhere, plus real-daemon tests that run only when the needed images
  (`redis:7`, `postgres:17-alpine`) are already present locally. They never
  pull, and they skip under `go test -short`.
- No external test framework or assertion library is used.

## DevOps and CI/CD

- **GitHub Actions** (`.github/workflows/ci.yml`): on pushes to `main`
  and on pull requests, it runs `make check` (vet, race-enabled tests, gofmt
  check) and builds the binary. Real-Docker tests skip in CI because the
  images are not pre-pulled.
- **Makefile:** `build`, `test`, `cover`, `fmt`, `vet`, `check`,
  `install`, `clean`. `build` stamps version, commit, and date via
  `-ldflags`.
- 💡 Proposed: `govulncheck`, a lint step (staticcheck), and real-Docker
  tests in CI with pre-pulled images.

## Distribution

- 🟡 Today: `make install`, or
  `go install github.com/seyhachhorn-dev/rewind/cmd/rewind@latest`. The
  latter reports version `v0.1.0-dev`, because only the Makefile sets the
  version ldflags; reading `debug.BuildInfo.Main.Version` would fix this.
- ⏳ Planned (Phase 10): GitHub Releases with static Linux binaries
  (likely via GoReleaser), checksums, and an install script.
- 🟡 macOS is experimental: it builds and its tests run in CI. Native
  Windows is not supported; use WSL2. The Unix-specific pieces are `flock`,
  permission-bit checks, `O_NONBLOCK`, and the `unix://` Docker endpoint
  check.

## Future frontend and dashboard

⏳ **Not started, and not a dependency of any current feature.** The
product vision proposes *Rewind Studio*, a local dashboard (Vue 3,
TypeScript, Tailwind CSS) served by a local `net/http` API from a
background agent. It is scheduled last (Phase 9), after the storage and
context-switching work. Contributors should not introduce frontend
tooling into the repository before that phase is designed.
