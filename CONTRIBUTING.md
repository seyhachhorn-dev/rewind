# Contributing to Rewind

Thanks for your interest in Rewind! Rewind modifies files, containers, and
databases on developers' machines, so **correctness and safety come before
features**. A change that could silently overwrite or destroy user data will
not be merged, however useful it is.

Before you start:

- [docs/CORE_FEATURES.md](docs/CORE_FEATURES.md): what exists and what
  doesn't ([docs/IMPLEMENTED_FEATURES.md](docs/IMPLEMENTED_FEATURES.md) has
  a one-page overview).
- [docs/HLD.md](docs/HLD.md) and [docs/LLD.md](docs/LLD.md): how it works.
- [docs/SECURITY.md](docs/SECURITY.md): the safety rules your change must
  keep.
- [docs/ROADMAP.md](docs/ROADMAP.md): where the project is going.

## Development environment

### Required

| Tool | Version | Why |
|---|---|---|
| Linux (or macOS) | any recent version | Linux is supported; macOS is experimental and tested in CI |
| Go | version in `go.mod` (1.26.8) | build and test |
| Git | 2.28 or newer | the Git provider and its tests (they use `git init -b`) |
| make | any | build targets |

### Optional (for integration tests)

| Tool | Why |
|---|---|
| Docker with Compose v2+ | Docker and PostgreSQL provider tests |
| `docker pull redis:7` | enables the real-Docker provider test |
| `docker pull postgres:17-alpine` | enables the real-PostgreSQL provider test |

Tests that need Docker images **skip automatically** if the image is not
present locally. They never pull images, and they clean up the throwaway
Compose projects they create.

### Setup

```bash
git clone https://github.com/seyhachhorn-dev/rewind
cd rewind
make check      # vet + race-enabled tests + gofmt check (what CI runs)
make build      # ./bin/rewind
./bin/rewind version
```

## Build and test commands

| Command | What it does |
|---|---|
| `make build` | Static binary in `./bin/rewind`, with version, commit, and date stamped in |
| `make install` | Install `rewind` into `$(go env GOPATH)/bin` |
| `make test` | `go test -race ./...` |
| `make check` | `go vet`, race-enabled tests, and a gofmt check; must pass before a PR |
| `make cover` | Coverage summary (`coverage.out`) |
| `make fmt` | `gofmt -w .` |
| `go test -short ./...` | Skip the real-Docker/PostgreSQL tests |
| `go test ./internal/restore/ -run TestRoundTrip -v` | Run one test |

To try the CLI without touching your real data, point it at a throwaway
home directory:

```bash
export HOME=$(mktemp -d) XDG_DATA_HOME= XDG_STATE_HOME=
mkdir -p "$HOME/proj" && cd "$HOME/proj" && git init -q
~/path/to/rewind/bin/rewind init && ~/path/to/rewind/bin/rewind save first
```

## Coding conventions

**General**

- Idiomatic Go; `gofmt` is enforced by CI.
- Match the surrounding code's naming, comment density, and structure.
  Comments explain *why*, especially for safety decisions.
- No new dependencies without discussion in an issue first. Prefer the
  standard library or an existing external CLI.
- No premature abstraction: add an interface when the second (or third)
  real implementation exists. The service provider interface is an example
  of this.

**Errors**

- Wrap with context: `fmt.Errorf("open lock file: %w", err)`.
- Use sentinel errors that callers can match with `errors.Is`
  (`metadata.ErrNotFound`, `lock.ErrLocked`, `restore.ErrIntegrity`, …).
- The CLI prints an error once (`rewind: …`) and exits 1. Commands return
  errors; they don't print and exit.

**Safety rules (non-negotiable)**

- Never overwrite user data without a recovery path. Destructive paths
  must back up first, re-check state immediately before acting, and verify
  afterwards. Follow `internal/restore` as the reference.
- Write inside the workspace only through `os.Root`. Never follow
  symlinks out of the workspace.
- Validate anything read from disk (manifests, hashes, config) before
  using it as a path, SQL identifier, or command argument.
- Never log, print, or store secrets, tokens, passwords, or file contents.
  Provider state must be built from allow-listed fields.
- Destructive commands require confirmation, and refuse to prompt when
  stdin is not a terminal (use `--yes`).
- External tools must be invoked without a shell (`exec.Command` with an
  argument list) and with an explicit, minimal set of subcommands.

**Tests**

- Every new behavior and every bug fix needs a test. For bug fixes, write a
  failing test first.
- Tests must never touch the real home directory or global Git config. Use
  `t.TempDir()`, `t.Setenv("HOME", …)`, `XDG_*`, `GIT_CONFIG_GLOBAL`, and
  `GIT_CEILING_DIRECTORIES`.
- Changes to `restore`, `storage`, `manifest`, or providers need
  failure-case tests (corruption, crashes, concurrent edits, symlink
  tricks), not only the happy path.
- Integration tests that need Docker must skip when the image is absent
  and must clean up after themselves.

## Branch naming

Create branches from `main` using `<type>/<short-description>`, with the
same types as commit messages:

```
feat/rewind-gc
fix/restore-empty-dir
docs/security-threat-model
test/postgres-host-mode
```

## Commit conventions

We use [Conventional Commits](https://www.conventionalcommits.org):

```
<type>(<optional scope>): <summary in imperative mood, lowercase, no period>

<body: what changed and why, wrapped at ~72 columns>
```

| Type | Use for |
|---|---|
| `feat` | a new user-visible capability |
| `fix` | a bug fix |
| `docs` | documentation only |
| `test` | adding or fixing tests only |
| `refactor` | code change that neither fixes a bug nor adds a feature |
| `perf` | performance improvement |
| `build` / `ci` | Makefile, dependencies, GitHub Actions |
| `chore` | anything else that does not affect users |

Common scopes: `cli`, `snapshot`, `restore`, `diff`, `storage`, `git`,
`filesystem`, `config`, `docker`, `postgres`.

```
feat(restore): add --keep-new to preserve files created since the snapshot
fix(docker): keep container state when orphan containers are present
docs: document the restore safety model
```

Mark breaking changes (manifest format, config schema, database schema, CLI
behavior) with `!` after the type, e.g. `feat(storage)!: …`, and explain
the migration in the body.

## Pull request process

1. Open or comment on an issue first for anything beyond a small fix, so
   the approach can be agreed before you invest time.
2. Keep each PR focused on one change. Split refactors from behavior
   changes.
3. Run `make check` locally. CI runs the same checks on every PR.
4. Update the documentation in `docs/` when you change behavior, on-disk
   formats, the database schema, or safety properties.
5. In the PR description, explain what changed, why, how you tested it,
   and any safety implications.
6. A maintainer reviews it. Changes to restore, storage, or providers get
   extra scrutiny and may need a reproduction script or real-daemon test
   output.

## Reporting issues

Open a GitHub issue with:

- `rewind version` output, OS and distribution, and Go, Git, Docker, and
  PostgreSQL versions where relevant;
- the exact commands you ran and their full output (rerun with
  `--log-level debug` if possible);
- what you expected and what happened.

**Do not paste secrets or private file contents.** Rewind's output contains
only paths and metadata, but review it before posting.

## Reporting security vulnerabilities

**Do not open a public issue for a security problem.** Report it privately
through GitHub's
[private vulnerability reporting](https://github.com/seyhachhorn-dev/rewind/security/advisories/new)
on this repository. Include reproduction steps and the impact. Examples of
security issues: writing outside the workspace, following a symlink out of
the workspace, capturing or logging a secret, or touching a non-local
database. See [docs/SECURITY.md](docs/SECURITY.md) for the threat model.

## Contribution opportunities

Good first tasks:

- **Fix `go.mod`:** run `go mod tidy` so `modernc.org/sqlite` is listed as
  a direct dependency.
- **Version for `go install`:** make `internal/buildinfo` fall back to
  `debug.BuildInfo.Main.Version`, so `go install …@v0.2.0` reports the
  right version.
- **Remote Docker check for services:** apply the Postgres provider's
  remote-Docker-endpoint check to the Docker provider too.
- **CI hardening:** add `govulncheck` and `staticcheck` to the workflow.
- **Host-mode PostgreSQL test:** an integration test with local client
  tools against a port-mapped container. Today host mode is tested only
  with fakes.

Larger work (discuss in an issue first):

- **`rewind gc`**: garbage collection of unreferenced blobs, with a
  store-wide lock and a grace period ([Storage design](docs/STORAGE_DESIGN.md)).
- **Pack files and zstd compression**: removes the per-file block
  overhead.
- **Stat cache**: skip re-hashing unchanged files on save.
- **Retention policies**, for example pruning old recovery snapshots.
- **Encryption** of opted-in sensitive files and database dumps, including
  key management ([Security](docs/SECURITY.md)).
- **Selective restore** of chosen paths, and opt-in restore of the Git
  index from the captured staged blobs.
