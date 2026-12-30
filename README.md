# Rewind

**Git saves your code. Rewind saves your workspace.**

Rewind is a local-first tool for capturing, comparing, and restoring
development workspace state. It goes beyond Git, covering untracked files,
uncommitted changes, configuration, and (in later releases) Docker
Compose services and local PostgreSQL databases.

> **Status:** early development (Phase 1, project foundation). Only
> `rewind version` and `rewind init` work today. Do not rely on Rewind for
> backups yet.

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
rewind init         # creates .rewind/config.yaml
rewind version
```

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
