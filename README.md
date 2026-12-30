# Rewind

**Git saves your code. Rewind saves your workspace.**

Rewind is a local-first tool for capturing, comparing, and restoring
development workspace state. It goes beyond Git, covering untracked files,
uncommitted changes, configuration, and (in later releases) Docker
Compose services and local PostgreSQL databases.

> **Status:** early development (Phase 2 of 10). Snapshots can be saved,
> listed, inspected and deleted, but **restore is not implemented yet**
> (Phase 3). Do not rely on Rewind for backups yet.

## Install from source

Requires Go 1.26+ on Linux.

```bash
git clone https://github.com/seyachhorn-dev/rewind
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
rewind delete before-ai-agent        # asks for confirmation (or --yes)
```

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

See [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md) and
[docs/MVP_SCOPE.md](docs/MVP_SCOPE.md).

## License

[MIT](LICENSE)
