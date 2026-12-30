# Rewind Architecture

This document describes the architecture as it exists today. It also
records the decisions and risks that will shape the next phases. Update it
whenever a decision changes.

## Current layout (Phase 1)

```text
cmd/rewind/          main(): calls cli.Execute and exits with its code
internal/
  cli/               Cobra commands: parse flags, call packages, format output
  buildinfo/         version, commit, build date (ldflags + embedded VCS info)
  xdg/               XDG base directory resolution; private dir creation
  config/            .rewind/config.yaml schema, defaults, strict parsing
  workspace/         workspace init, root discovery, project detection
  fsutil/            crash-safe file primitives (atomic no-clobber create)
  logging/           slog setup; logs to stderr, results to stdout
```

Dependency direction: `cli` → `workspace` → `config`, `fsutil`. Lower
packages never import `cli`, and nothing imports `cmd`.

### Deviations from the original proposal

The proposed tree had `app/`, `discovery/`, `provider/*`, `storage/*`,
`security/`, `migrations/`, and `tests/integration/`. They are **deliberately
not created yet**. An empty package invites the wrong abstraction before
there are two real callers. Each one gets added in the phase that first
needs it:

| Package | Arrives in | Notes |
|---|---|---|
| `discovery` | merged into `workspace` | Detection is ~100 lines; split later only if providers need it independently |
| `storage/blob`, `storage/metadata` | Phase 2 | SQLite schema migrations will be embedded with `//go:embed` inside `storage/metadata`, not a top-level `migrations/` dir, so the binary stays self-contained |
| `provider` (+ `filesystem`, `git`) | Phase 2 | Interface designed against two real providers, not guessed up front |
| `snapshot`, `diff`, `restore` | Phases 2–3 | |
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

- **Workspace registration is deferred to Phase 2.** A registry needs
  durable storage. Building a throwaway JSON registry now would mean
  writing a migration to SQLite a few weeks later. In Phase 1 a workspace is
  identified purely by its `.rewind/config.yaml` marker.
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
- **No Git CLI in Phase 1.** Detection only checks whether `.git` exists. The
  Git provider (Phase 2) will shell out to `git` for authoritative state.

## Technical risks for later phases

1. **Cross-provider consistency.** Files, a Postgres dump, and container
   state are captured at different instants. There is no global atomicity.
   Each manifest entry must record its own capture time and status
   (`complete` / `partial` / `failed`). The UI must say "captured
   sequentially", never "atomic".
2. **Restore safety.** This is the highest-risk code in the project. Plan:
   strict plan/apply separation, an automatic recovery snapshot before
   apply, and all writes through Go's `os.Root` (Go 1.24+), which blocks
   path traversal and symlink escape at the syscall level (`openat` +
   `O_NOFOLLOW`-style resolution). That is stronger than string-based path
   checks, which race against concurrent changes.
3. **Git semantics.** Restoring files does not equal restoring Git state.
   Silently running `git checkout` or `git reset` on restore can destroy
   work. MVP: capture HEAD, branch, index and work-tree content. On restore,
   write files and *report* HEAD/branch drift instead of changing refs.
   Capturing the index separately from the work tree (staged vs unstaged)
   needs `git ls-files -s` plus blob reads. Worth designing carefully.
4. **Performance on large trees.** Re-hashing every file on every save is
   O(total bytes). Mitigation (later): a stat cache keyed on
   (path, size, mtime, inode, ctime), like Git's index.
5. **SQLite driver.** `mattn/go-sqlite3` needs cgo and breaks
   `CGO_ENABLED=0` static builds. `modernc.org/sqlite` is pure Go. Decide in
   Phase 2. The current lean is modernc, for simple distribution.
6. **Docker integration.** The Docker Go SDK does *not* implement Compose,
   and its dependency tree is large. For Compose projects, shelling out to
   `docker compose config --format json` / `ps --format json` is more
   faithful and much lighter. Revisit the "Docker Go SDK" choice in Phase 4.
7. **PostgreSQL.** The `pg_dump` client version must be at least the server
   version. For Compose-managed databases, run `pg_dump` inside the
   container (`docker compose exec`) to avoid the mismatch. Only operate on
   targets explicitly listed in config with a local host.
8. **Secrets detection is pattern-based.** Secrets in non-obvious files
   (`config/local.json`) will be captured. The docs must be explicit about
   this. Encryption key management (OS keyring vs passphrase-derived key)
   is a Phase 6 design decision.
9. **Workspace identity.** Path-based identity breaks when a project is
   moved. Phase 2 must decide whether a random ID lives in the registry
   (keyed by path, re-linkable) or somewhere else.
10. **Concurrency.** Two `rewind save` / `restore` runs on one workspace must
    not interleave. Use `flock(2)` on a lock file in `$XDG_STATE_HOME/rewind`
    (Phase 2).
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
