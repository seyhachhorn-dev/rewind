# Rewind Architecture

This document describes the architecture as it exists today. It also
records the decisions and risks that will shape the next phases. Update it
whenever a decision changes.

## Current layout (Phase 5)

```text
cmd/rewind/              main(): calls cli.Execute and exits with its code
internal/
  cli/                   Cobra commands: parse flags, call packages, format output
  restore/               Plan (dry run) and Apply, with recovery snapshot and verification
  diff/                  Compare a manifest with the workspace; categories; Git drift
  snapshot/              Engine: Save / SaveRecovery / Load / Verify; shared capture rules
  provider/filesystem/   Scan (decide what to capture) + Store (hash and store content)
  provider/git/          git CLI: HEAD, branch, porcelain v2 status, staged blobs, ignore rules
  provider/              service provider interface (Provider + optional Restorer)
  provider/docker/       Docker Compose: service config, state, health; start/stop on restore
  provider/postgres/     PostgreSQL: pg_dump on save; swap-based pg_restore on restore
  manifest/              snapshot manifest format and validation
  pathmatch/             gitignore-like patterns for config rules
  storage/blob/          content-addressable blob store (SHA-256)
  storage/metadata/      SQLite registry and snapshot index, embedded migrations
  lock/                  flock(2) per-workspace locks
  workspace/             workspace init, root discovery, project detection
  config/                .rewind/config.yaml schema, defaults, strict parsing
  xdg/                   XDG base directories; private dir creation
  fsutil/                crash-safe no-clobber file create
  logging/               slog setup; logs to stderr, results to stdout
  buildinfo/             version, commit, build date
```

Dependency direction: `cli` → `snapshot` → providers → `manifest`,
`storage/*`. Lower packages never import higher ones. See
[STORAGE_DESIGN.md](STORAGE_DESIGN.md) for the on-disk format.

### Service providers

Files and Git are the core of every snapshot; the snapshot and restore
engines are built around them and they are not providers. State *outside*
the files (Docker Compose services now; PostgreSQL, Redis, … later) comes
from **service providers** (`internal/provider`):

```go
type Provider interface {          // every provider
    Name() string                  // manifest key, e.g. "docker"
    Detect(ctx, env) (bool, error) // cheap, no network
    Capture(ctx, env) (json.RawMessage, []string, error) // never secrets
    Describe(state) ([]string, error)
    Diff(ctx, env, state) ([]Change, error)
}
type Restorer interface {          // optional, detected by type assertion
    PlanRestore(ctx, env, state) (Plan, error)
    Apply(ctx, env, []Step) []Result // verifies its own outcome
}
```

Each provider's state is stored as an opaque JSON section,
`manifest.providers[name]`. Readers ignore providers they don't know, so new
providers don't change the manifest format. A provider failure is a
warning; it never fails a save or marks it partial, because files and Git
were still captured fully. Restore plans provider steps every time (so dry
runs show them) but applies them only with `--services`, and only *after*
files, so restored configuration is what services start with.

The interface was extracted only when the third kind of state arrived.
With just files and Git (which differ structurally: Git supplies ignore
rules that the file scan consumes), an interface would have been a guess.

### Docker Compose provider

- Uses the `docker compose` CLI (`config`, `ps --all`, `images`, all with
  `--format json`). The Docker Go SDK does not implement Compose.
- **Secrets:** `docker compose config` interpolates `.env` values into its
  output. The provider decodes an allow-list of fields only (image, build,
  ports, healthcheck), never `environment`, `secrets` or `configs`. Tests
  assert that interpolated values never reach captured state.
- Records per service: image ref, image ID, ports, healthcheck presence,
  container state and health. If the daemon is unreachable, the compose
  configuration is still recorded and runtime state is marked unknown.
- Restore runs only `docker stop <id>` and
  `docker compose up --detach --pull never --wait <services>`: stops first
  (to free ports), then starts, then verifies running/healthy with a fresh
  capture. It never runs `down`, `rm`, `--remove-orphans` or `-v`, never
  removes volumes or images, and never pulls. Image drift (same tag, different
  build) is reported, not rolled back.
- Stopped containers left behind by restore are not reported as
  differences. Running ones are.
- Volume *data* is not captured; databases are handled by the Postgres
  provider.

### PostgreSQL provider

- **Opt-in and local only.** Only databases listed under `databases:` in
  `.rewind/config.yaml` are contacted. Config validation accepts a Compose
  service or a loopback host / Unix socket. Other hostnames are rejected
  without DNS resolution, and a remote Docker endpoint (`DOCKER_HOST` or
  docker context) is refused. Database, user and service names are
  restricted to a plain identifier character set, which rules out SQL and
  shell injection rather than relying on quoting alone. The `postgres` and
  template databases are refused. There are no password fields; use
  `PGPASSWORD`, `~/.pgpass` or container authentication.
- **Capture** (every save): server version, `pg_dump --version`, exact row
  counts per table (psql `\gexec`), and a `pg_dump --format=custom` dump
  streamed straight into the blob store. A failing dump closes the pipe with
  an error, so no partial dump is stored. In host mode, a `pg_dump` older
  than the server is refused. Compose mode runs the tools inside the
  container, so versions always match.
- **Restore** requires both `allow_restore: true` and `--databases`.
  1. Verify the dump blob's hash (restore engine).
  2. Save a recovery snapshot, which dumps the current database. Abort if
     that capture failed.
  3. `CREATE DATABASE <db>_rewind_tmp` with the original's encoding, locale
     and owner. Then `pg_restore --exit-on-error --single-transaction` into
     it. On failure, drop the temporary database; the original is untouched.
  4. Set `ALLOW_CONNECTIONS false` on the original, terminate its sessions,
     rename it to `<db>_rewind_old` and the temporary database into place.
     If the second rename fails, roll the first one back.
  5. Drop the old database (its content is in the recovery snapshot).
  6. Verify table names and exact row counts against the snapshot.
- **Diff** compares table lists and exact row counts. Updates that do not
  change row counts are not visible in diff, but restore always replaces
  the whole database.
- Dumps contain your data (possibly personal data) and are stored
  unencrypted in the private data directory. Custom-format dumps embed a
  timestamp, so every save stores a new dump (no deduplication). Retention
  and encryption are Phase 6.

### Deviations from the original proposal

The proposed tree had `app/`, `discovery/`, `provider/*`, `storage/*`,
`security/`, `migrations/`, and `tests/integration/`. They are **deliberately
not created yet**. An empty package invites the wrong abstraction before
there are two real callers. Each one gets added in the phase that first
needs it:

| Package | Arrives in | Notes |
|---|---|---|
| `discovery` | merged into `workspace` | Detection is ~100 lines; split later only if providers need it independently |
| `storage/blob`, `storage/metadata` | Phase 2 ✅ | Migrations are embedded with `//go:embed` inside `storage/metadata`, not a top-level `migrations/` dir, so the binary stays self-contained |
| `provider/filesystem`, `provider/git` | Phase 2 ✅ | Core capture, not service providers (see above) |
| `provider`, `provider/docker` | Phase 4 ✅ | Service provider interface and Docker Compose |
| `snapshot` | Phase 2 ✅ | |
| `diff`, `restore` | Phase 3 ✅ | |
| `app` | when a second front-end (daemon/API) exists | Until then `cli` calls domain packages directly |
| `tests/integration` | Phase 2 | Builds the binary and runs it against fixture repos |

## `rewind init` execution flow

```text
main
 └─ cli.Execute
     └─ cobra parses args/flags
         ├─ PersistentPreRunE: build slog logger (--log-level / REWIND_LOG_LEVEL)
         └─ init RunE
             ├─ refuseRoot()                 euid 0 → error unless REWIND_ALLOW_ROOT=1
             ├─ xdg.Resolve()                $XDG_DATA_HOME/rewind or ~/.local/share/rewind
             ├─ xdg.EnsurePrivateDir(data)   mkdir 0700; error if group/other-accessible
             ├─ workspace.Init(dir)
             │   ├─ canonicalDir             Abs + EvalSymlinks + must be a dir
             │   ├─ checkSafeRoot            not /, not $HOME, no overlap with data dir
             │   ├─ checkExistingConfigDir   Lstat: .rewind must not be a symlink/file;
             │   │                           valid config → idempotent success, invalid → error
             │   ├─ findAncestorWorkspace    nested workspaces are refused
             │   ├─ mkdir .rewind (0755)
             │   ├─ fsutil.CreateFileAtomic  temp + fsync + link(2) (never overwrites) + dir fsync
             │   └─ Detect                   .git (walk up), compose files, ecosystem markers
             └─ print summary to stdout
```

### Key decisions

- **Workspace registry (Phase 2).** `init` registers the canonical root in
  SQLite under a random ID. Commands also register on first use, which
  covers Phase 1 workspaces and reset data directories. Moving a project
  currently creates a new registration; a `relink` command is future work.
- **`config.yaml` is shareable.** It holds only exclusion and inclusion rules,
  so teams can commit it. Machine-local identity (workspace ID, snapshot
  index) will live in the data directory. This avoids ID collisions when a
  repo is cloned.
- **Strict config parsing.** Unknown keys are errors. A typo like `exlude:`
  would otherwise silently capture files the user meant to exclude.
- **No-clobber atomic create via `link(2)`.** `rename(2)` replaces existing
  files. `link(2)` fails with `EEXIST`, so the existence check and the
  creation happen as one atomic step.
- **Canonical paths everywhere.** All boundary checks compare
  symlink-resolved absolute paths.
- **Git via the CLI, hardened.** Every call passes `-c core.fsmonitor=false`,
  because a repository's config could otherwise make `git status` execute a
  hook. It also sets `GIT_OPTIONAL_LOCKS=0`, so Rewind never takes
  `index.lock` away from your editor, plus `GIT_TERMINAL_PROMPT=0` and `LC_ALL=C`.
- **`.rewind/` is never captured or restored.** Rewind's settings are
  deliberate choices, not workspace state. Restoring them once silently
  removed an `allow_restore` added after the snapshot, which then blocked
  undoing the restore.
- **What gets captured.** Tracked plus untracked files, minus `.gitignore`,
  `snapshot.exclude`, and `snapshot.sensitive`. `snapshot.include` overrides
  all of them and the size limit. `.git/` is never captured as files. Symlinks
  are recorded (target string), never followed. Sockets, FIFOs and devices
  are skipped and reported.

## Restore safety model (Phase 3)

`restore.Plan` is read-only and is exactly what `--dry-run` prints.
`restore.Apply` then:

1. takes the workspace lock;
2. re-hashes every blob it will write. Any failure aborts with nothing changed;
3. saves a **recovery snapshot** (`kind = recovery`). Paths it is about to
   change are force-included even if current rules would skip them. If the
   recovery does not hold the planned-for state of every such path, Apply
   aborts with nothing changed;
4. immediately before each change, re-inspects the path. If it changed after
   planning, it is skipped and reported, never overwritten;
5. writes via temp file + hash check + `rename(2)` through `os.Root`, and
   refuses parent directories that are symlinks or files (unless the plan
   deletes them first);
6. re-inspects every changed path and reports mismatches (non-zero exit).

Restore deletes files created since the snapshot (unless `--keep-new`). It
never touches ignored, excluded or sensitive files, or paths the snapshot
recorded as skipped. It removes only directories left *empty*
(`rmdir(2)`), so untracked or ignored content inside them survives.
Directories are not recorded in manifests, so empty directories that existed
at snapshot time are not recreated.

Not restored, by design: Git refs, HEAD, the index (drift and staged files
are reported in the plan), and mtimes (restored files get the current time
so build tools rebuild them).

Residual risk: between the parent-directory check and the write, another
process could swap a parent for a symlink *inside* the workspace. `os.Root`
still prevents escaping the workspace; the write could land in a different
directory within it.

## Technical risks for later phases

1. **Cross-provider consistency.** Files, a Postgres dump, and container
   state are captured at different instants. There is no global atomicity.
   Each manifest entry must record its own capture time and status
   (`complete` / `partial` / `failed`). The UI must say "captured
   sequentially", never "atomic".
2. **Restore safety: implemented**, as described above. Future work: restoring
   the Git index from the captured staged blobs (opt-in), and selective
   restore of chosen paths.
3. **Git semantics.** Restoring files does not equal restoring Git state.
   Silently running `git checkout` or `git reset` on restore can destroy
   work. MVP: capture HEAD, branch, index and work-tree content. On restore,
   write files and *report* HEAD/branch drift instead of changing refs.
   Capturing the index separately from the work tree (staged vs unstaged)
   needs `git ls-files -s` plus blob reads. Worth designing carefully.
4. **Performance on large trees.** Re-hashing every file on every save is
   O(total bytes). Mitigation (later): a stat cache keyed on
   (path, size, mtime, inode, ctime), like Git's index.
5. **SQLite driver: decided, `modernc.org/sqlite`** (pure Go, static
   `CGO_ENABLED=0` builds). The cost is a larger binary and somewhat slower
   queries than cgo SQLite, which is irrelevant at our query volume.
6. **Docker integration: implemented with the `docker compose` CLI**, not
   the SDK (see above). Compose JSON output differs between versions (arrays
   vs one object per line); the parser accepts both.
7. **PostgreSQL: implemented** (see above). Large databases make every
   save slower and larger; consider listing only the databases you need.
8. **Secrets detection is pattern-based.** Secrets in non-obvious files
   (`config/local.json`) will be captured. The docs must be explicit about
   this. Encryption key management (OS keyring vs passphrase-derived key)
   is a Phase 6 design decision.
9. **Workspace identity.** Random ID in the registry, keyed by root path.
   Moving a project orphans its snapshots until a `relink` command exists.
10. **Concurrency: done.** `flock(2)` per workspace in `$XDG_STATE_HOME/rewind`.
    The kernel releases the lock on crash, so there are no stale lock files.
11. **Name collision.** Claude Code has a built-in `/rewind` checkpoint
    command, and other "rewind" projects exist. That's acceptable for a CLI
    binary, but check package-manager and GitHub namespace availability
    before release.

## How Rewind relates to existing tools

| Tool | What it does well | Gap Rewind targets |
|---|---|---|
| Git (`stash`, `worktree`) | Versioning of tracked source | Ignores ignored/untracked config, DB state, services; `stash` mutates the work tree |
| Jujutsu (`jj op log` / `undo`) | Every working-copy state is a commit; excellent undo | Source only; requires adopting a new VCS |
| Editor/agent checkpoints (Claude Code, Cursor) | Undo an agent's file edits | Scoped to edits made through that tool; no shell side effects, DBs, or services |
| btrfs/ZFS/LVM snapshots, Timeshift | Truly atomic, instant, cheap | Need specific filesystems/root; whole-volume, not per-project; no diff/plan UX |
| restic / borg / kopia | Dedup, encrypted, reliable backups | Backup-shaped (repositories, schedules), not "checkpoint before risky step and diff" |
| Dev Containers / Nix / devbox | Reproducible *toolchains* | Describe how to build an env, not the current state of your work in it |
| `docker commit`, volume backups | Container/volume state | Per-container, manual, no link to code state |

**Differentiation.** Rewind ties together a per-project snapshot of files
(including untracked and ignored-but-relevant ones), Git metadata, Compose
config, and local DB dumps in a single manifest. It adds a safety-first
diff → plan → restore workflow, and it works as a normal user on any
filesystem. The goal is not to beat restic at backup or ZFS at atomicity.
It is to make "checkpoint before something risky, then inspect and undo" a
one-command habit.

**Build vs integrate.** The content-addressable blob store is small
(hash, write-if-absent, verify) and specific to our needs, so we build it.
Embedding kopia/restic as a library would add a large dependency and
features we would fight against. For Git, Compose, and Postgres we
**integrate** their CLIs (`git`, `docker compose`, `pg_dump`) instead of
reimplementing them.
