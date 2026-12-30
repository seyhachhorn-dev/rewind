# Rewind

**Git saves your code. Rewind saves your workspace.**

Rewind is a local-first tool for capturing, comparing, and restoring
development workspace state. It goes beyond Git, covering untracked files,
uncommitted changes, configuration, and (in later releases) Docker
Compose services and local PostgreSQL databases.

> **Status:** early development (v0.1.0). The file and Git snapshot MVP
> works: save, diff, and restore. See the [roadmap](docs/ROADMAP.md). It is not yet battle-tested; do not
> rely on Rewind as your only backup.

## Install from source

Requires Go 1.26+ on Linux.

```bash
git clone https://github.com/seyhachhorn-dev/rewind
cd rewind
make build          # produces ./bin/rewind
make install        # or install into $(go env GOPATH)/bin
```

## Usage

```bash
cd my-project
rewind init                          # creates .rewind/config.yaml
rewind save before-ai-agent          # snapshot files + Git state
rewind list                          # all snapshots in this workspace
rewind inspect before-ai-agent       # details; --files, --verify
rewind status                        # workspace, Git, latest snapshot
rewind diff before-ai-agent          # what changed since the snapshot
rewind restore before-ai-agent -n    # dry run: show the restore plan
rewind restore before-ai-agent       # restore (asks; saves a recovery snapshot first)
rewind delete before-ai-agent        # asks for confirmation (or --yes)
```

### Checkpointing an AI coding agent

```bash
rewind save before-agent
# ... run Claude Code, Codex, etc. ...
rewind diff before-agent
rewind restore before-agent --dry-run
rewind restore before-agent          # prints: To undo: rewind restore recovery-…
```

Restore rewrites modified and deleted files, deletes files created since
the snapshot (`--keep-new` keeps them), and reverts permission changes.
With `--services` it also starts and stops Compose services to match the
snapshot. It only runs `docker compose up` and `docker stop`, never removes
containers, volumes or images, and never pulls images.
It never touches ignored, excluded, or sensitive files, or Git branches,
HEAD, and the staging area; it reports Git drift instead. Before changing
anything it verifies the snapshot and saves a recovery snapshot, so every
restore can be undone.

Rewind is a checkpoint tool, not a sandbox. It cannot undo what an agent
does outside the workspace (network calls, other directories, databases,
`git push`), and it cannot restore `.env` or other sensitive files unless
you opted them in with `snapshot.include`.

Snapshots are referenced by name or by an ID prefix of at least 4
characters. Names may contain letters, digits, `.`, `_` and `-`.

### What a snapshot contains

- Tracked and untracked files, except those matched by `.gitignore`,
  `snapshot.exclude` (e.g. `node_modules/`), or `snapshot.sensitive`
  (e.g. `.env`). Files larger than `snapshot.max_file_size_mb` (100) are
  skipped. `snapshot.include` overrides all of these.
- File modes and symlinks (recorded, never followed).
- Git branch, HEAD, upstream, and per-file staged/unstaged status, plus the
  staged version of each staged file.
- Docker Compose services (if the workspace root has a compose file): each
  service's image, ports, and whether it was running and healthy.
  Environment values from the compose file or `.env` are never recorded.
- PostgreSQL databases you list in `.rewind/config.yaml` (a `pg_dump` per
  save). See [Databases](#databases).

Files are captured one after another, not as an atomic point-in-time
copy. If a file changes mid-capture, the snapshot is marked **partial** and
the save output says which file.

`rewind init` is safe to run more than once. It refuses to initialize your
home directory, the filesystem root, a directory inside another workspace,
or anything that overlaps Rewind's own storage.

### Where data lives

| What | Location |
|---|---|
| Workspace config (safe to commit) | `<project>/.rewind/config.yaml` |
| Snapshot data and metadata | `$XDG_DATA_HOME/rewind` (default `~/.local/share/rewind`, mode 0700) |
| Global config (planned) | `$XDG_CONFIG_HOME/rewind/config.yaml` |
| Cache (planned) | `$XDG_CACHE_HOME/rewind` |

Snapshot data is never written inside your project.

### Databases

List local development databases in `.rewind/config.yaml`:

```yaml
databases:
  - name: app                # rewind's name for it
    type: postgres
    compose_service: db      # recommended: tools run inside the container
    database: app_dev
    user: postgres
    allow_restore: true      # required before rewind will replace it
  - name: legacy
    type: postgres
    host: localhost          # only localhost, 127.0.0.1, ::1 or a socket dir
    port: 5432
    database: legacy_dev
    user: dev                # password from PGPASSWORD or ~/.pgpass
```

```bash
rewind save before-migration
# ... run the migration ...
rewind diff before-migration                  # tables created/dropped, row counts
rewind restore before-migration --databases   # needs allow_restore: true
```

Restore loads the dump into a temporary database and swaps it in only if
that succeeds, so a failed restore never damages the current database. The
current contents are dumped into the recovery snapshot first, and open
connections to the database are closed. Remote hosts are rejected, so a
production database cannot be targeted by mistake.

### Secrets

Files matching `snapshot.sensitive` in the config (`.env`, `.env.*`, private
keys, `.npmrc`, Terraform state, …) are never captured unless you list them
in `snapshot.include`.

Rewind gives you checkpoints and recovery. It is **not** a security sandbox
for AI coding agents or anything else.

### Environment variables

| Variable | Purpose |
|---|---|
| `REWIND_LOG_LEVEL` | `debug`, `info`, `warn` (default), `error`; logs go to stderr |
| `REWIND_ALLOW_ROOT` | set to `1` to allow running as root (not recommended) |
| `XDG_DATA_HOME`, `XDG_CONFIG_HOME`, `XDG_CACHE_HOME`, `XDG_STATE_HOME` | standard overrides; relative values are ignored |

## Development

```bash
make check   # vet + race-enabled tests + gofmt check (what CI runs)
make build
```

See [CONTRIBUTING.md](CONTRIBUTING.md), [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md),
and [docs/ROADMAP.md](docs/ROADMAP.md).

## License

[MIT](LICENSE)
