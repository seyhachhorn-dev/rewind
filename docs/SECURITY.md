# Security

Rewind reads developer workspaces, which may contain secrets, and performs
destructive operations: it overwrites and deletes files, stops containers, and
replaces databases. This document describes the threat model, the mechanisms
that protect developer data, and the known limitations.

Guiding principle: **Rewind must never silently overwrite or destroy
developer data.** Every destructive change is planned, previewable, confirmed,
backed up first, and verified afterwards.

Related: [STORAGE_DESIGN.md](STORAGE_DESIGN.md) ·
[DATABASE_DESIGN.md](DATABASE_DESIGN.md) · [LLD.md](LLD.md) ·
[HLD.md](HLD.md) · [CORE_FEATURES.md](CORE_FEATURES.md) ·
[../CONTRIBUTING.md](../CONTRIBUTING.md)

## Threat model

### Assets

| Asset | Where |
|---|---|
| Workspace files, including uncommitted work | The project directory |
| Secrets (`.env`, keys, tokens) | Project files, environment, Compose interpolation |
| Snapshot data (file contents, staged blobs, database dumps) | `$XDG_DATA_HOME/rewind` |
| Local databases and services | Docker / PostgreSQL |

### Actors and trust boundaries

| Actor | Trust | Concern |
|---|---|---|
| The developer running `rewind` | Trusted | Mistakes: wrong directory, wrong snapshot, wrong database |
| AI coding agents and other tools editing the workspace | Untrusted content producers | May create symlinks, swap files during capture or restore, add misleading files |
| Repository content and config (cloned repos, `.git/config`, compose files) | Untrusted | Can try to make Rewind execute code, follow symlinks out of the workspace, or leak secrets |
| Other local users | Untrusted | Must not be able to read snapshot data |
| Remote systems (production DBs, remote Docker daemons) | Out of bounds | Rewind must never contact them |

### What Rewind is not

Rewind is a **checkpoint and recovery tool, not a sandbox.** It does not
confine AI agents or any other process. It cannot undo actions outside the
workspace: network calls, `git push`, edits to other directories, remote
databases, or deleted Docker volumes. It cannot restore files it never
captured, such as sensitive files that were not opted in.

## Sensitive file handling

Status: ✅ Implemented ([`internal/config`](../internal/config/config.go),
[`internal/provider/filesystem`](../internal/provider/filesystem/filesystem.go)).

- **Default `snapshot.sensitive` patterns** cover `.env`, `.env.*`, `*.pem`,
  `*.key`, `*.p12`, `*.pfx`, `id_rsa*`, `id_ecdsa*`, `id_ed25519*`, `.netrc`,
  `.npmrc`, `.pypirc`, `*.tfstate` and `*.tfstate.*`. Matching files are
  **never captured**. Their *paths* are listed as skipped so the user knows,
  but their content is never read into the store.
- **Opt-in only.** A sensitive file is captured only if it also matches
  `snapshot.include`. Such files are flagged `sensitive: true` in the manifest,
  and `rewind save` prints a warning that they are stored **unencrypted**.
- **Removing the key does not disable protection.** If `sensitive:` is omitted
  from the config, the defaults still apply; disabling them requires an
  explicit `sensitive: []`.
- **Strict config parsing.** Unknown keys are errors, so a typo such as
  `exlude:` cannot silently change what is captured.
- **Diff shows paths only.** `rewind diff` and restore plans list paths and
  metadata, never file contents.

### Secrets in service providers

- **Docker Compose** ✅: `docker compose config` interpolates values from `.env`
  into its output (verified: it prints passwords in clear). The provider decodes
  an **allow-list** of fields only (image, build, ports, healthcheck) and never
  `environment`, `env_file`, `secrets` or `configs`. Tests assert that
  interpolated values never reach captured state.
- **PostgreSQL** ✅: the config schema has **no password field**, and an unknown
  `password:` key is rejected. Credentials come from `PGPASSWORD`,
  `~/.pgpass`, or container authentication. **Database dumps contain your
  data,** which may include personal data or secrets stored in tables.

## Encryption strategy

Status: ⏳ Planned. **Nothing is encrypted at rest today.** Protection
currently relies on filesystem permissions (below).

💡 Proposed design:
- **Encrypt** content that is sensitive by nature: opted-in sensitive files and
  database dumps. Optionally the whole store.
- **Algorithm:** AES-256-GCM with a random 96-bit nonce per blob. Associated
  data binds the ciphertext to its blob identity.
- **Dedup trade-off:** content addressing must be preserved without leaking
  plaintext equality. Options are hashing ciphertext, or naming encrypted blobs
  by a keyed hash (HMAC-SHA-256) of the plaintext instead of a bare SHA-256.
  This decision is open.

## Encryption key management

Status: 💡 Proposed (unresolved decision).

| Option | Pros | Cons |
|---|---|---|
| OS keyring (Secret Service / libsecret on Linux) | No passphrase prompts; integrates with the login session | Headless servers and containers often lack a keyring |
| Passphrase-derived key (Argon2id) | Works everywhere; portable backups | Prompts, or a passphrase in the environment; a forgotten passphrase means lost snapshots |

Non-negotiable rules for any option:
- **Never store the key next to the data** in plaintext.
- **Never log the key or the passphrase.**
- **Fail closed:** if the key is unavailable, encrypted content is unreadable;
  it is never silently skipped.

## Filesystem permissions

Status: ✅ Implemented.

| Path | Mode |
|---|---|
| `$XDG_DATA_HOME/rewind`, `$XDG_STATE_HOME/rewind`, `blobs/`, shards, `temporary/` | `0700` |
| Blob files | `0400` (immutable) |
| Lock files | `0600` |
| `.rewind/` and `config.yaml` in the project | `0755` / `0644` (no secrets; safe to commit) |

- **Loose permissions are refused, not fixed.** If the data or state directory
  already exists with group/other access, Rewind refuses to run
  (`InsecurePermError`) rather than silently `chmod`ing it.
- **Root is refused.** State-changing commands (`init`, `save`, `restore`,
  `delete`) refuse to run as root unless `REWIND_ALLOW_ROOT=1`, to avoid
  creating root-owned files in a user's workspace and data directory.
- **Restored files get the snapshot's permission bits** through an explicit
  `chmod`, which the umask does not affect. Ownership (uid/gid) is not recorded
  or restored.

## Path traversal prevention

Status: ✅ Implemented. Three independent layers:

1. **Manifest validation** (`manifest.ValidPath`): every path must be
   non-empty, relative, clean (`path.Clean(p) == p`), NUL-free, and must not be
   `..` or start with `../`. This is checked on encode *and* decode, so a
   tampered manifest is rejected before restore plans anything.
2. **Blob hash validation** (`blob.ValidHash`): exactly 64 lowercase hex
   characters before a hash becomes a path.
3. **`os.Root`** (Go 1.24+): all workspace reads during capture and all writes
   during restore go through an `os.Root` opened at the workspace root. It
   resolves paths with `openat`-style semantics and **refuses any path,
   including via symlinks, that escapes the root.** That is stronger than
   string checks, which race against concurrent changes.

## Symbolic link handling

Status: ✅ Implemented.

- **Symlinks are recorded, never followed.** Capture stores the target string
  (`os.Readlink`) and never reads through it. The directory walk does not
  follow symlinks.
- **Swap during capture:** if a scanned file is replaced by a symlink pointing
  outside the workspace before its content is read, `os.Root` refuses to open
  it. The file is skipped as unreadable (tested).
- **FIFO swap:** files are opened with `O_NONBLOCK` and re-checked to be regular
  files, so a file swapped for a FIFO cannot hang a save.
- **Symlinked parent directories on restore:**
  - If a parent directory was replaced by a symlink since the snapshot, and
    that symlink is itself being removed by the restore, it is deleted and a
    real directory is recreated.
  - Otherwise (e.g. `--keep-new`), the write is refused as a conflict. Rewind
    never writes *through* a symlinked parent (tested with a symlink pointing
    outside the workspace).
- **Escaping targets:** restoring a snapshot that contains a symlink pointing
  outside the workspace produces a plan warning. The link is recreated as
  recorded, because it was part of the workspace.

## Workspace isolation

Status: ✅ Implemented ([`internal/workspace`](../internal/workspace/workspace.go)).

- **Unsafe roots are refused.** `rewind init` rejects the filesystem root, the
  home directory (also via symlink), roots inside Rewind's data directory, and
  roots that contain it. Canonical (symlink-resolved) paths are compared.
- **No nested workspaces.** `init` refuses a directory inside an existing
  workspace.
- **`.rewind` is protected.** It must be a real directory: a symlinked
  `.rewind` is refused, so `init` cannot be redirected to write elsewhere. An
  invalid existing config is reported, never overwritten. The config is written
  with a no-clobber atomic create.
- **`.git/` is never captured as files.** Git state comes from the Git CLI.
- **`.rewind/` is never captured or restored.** Restore must not change the
  settings that govern restore. This was a real bug: restoring once removed an
  `allow_restore: true` added after the snapshot, which then blocked undoing
  the restore.
- **Every operation is scoped to one workspace.** Snapshot lookups never
  resolve another workspace's snapshots.

## Safe restoration

Status: ✅ Implemented ([`internal/restore`](../internal/restore/restore.go)).

Restore is split into a read-only **plan** (exactly what `--dry-run` prints)
and **apply**. Without `--yes`, apply requires interactive confirmation; when
stdin is not a terminal, it refuses rather than assuming "yes". Apply then:

1. **Takes the workspace lock** (non-blocking `flock`).
2. **Verifies integrity first.** Every file blob it will write, and every blob of
   every provider being restored, is re-hashed. Any failure aborts with
   **nothing changed**.
3. **Saves a recovery snapshot** that provably covers every path about to be
   overwritten or deleted (forced includes plus a coverage check), and holds the
   current state of every provider being restored. Otherwise it aborts with
   **nothing changed**.
4. **Re-checks each path just before changing it.** If a file changed after
   planning, it is skipped and reported, never overwritten.
5. **Writes atomically through `os.Root`:** temp file, hash check while copying,
   `rename(2)`. Symlinked or non-directory parents are refused. Directories are
   removed only if empty (`rmdir`), so ignored or untracked content inside them
   survives.
6. **Re-inspects every changed path** and reports mismatches with a non-zero
   exit.
7. **Applies opted-in provider steps last:** Docker with `--services`,
   PostgreSQL with `--databases`. Restored configuration is what services start
   with.

**Never touched:** ignored, excluded and sensitive files; paths the snapshot
recorded as skipped (e.g. unreadable at capture time); Git refs, HEAD and the
index (drift is reported); modification times.

**Honest exceptions to "never destroy":**
- **Files created since the snapshot are deleted by design** (unless
  `--keep-new`), after being captured in the recovery snapshot.
- **A restored database's previous version is dropped after the swap,** but
  only after the recovery snapshot has successfully dumped it.
- **Git commits made after the snapshot remain.** Rewind does not move refs.

### Git hardening

Every Git command runs with:
- **`-c core.fsmonitor=false`:** a repository's config could otherwise make
  `git status` execute an arbitrary fsmonitor hook. A test confirms a malicious
  hook is not executed.
- **`GIT_OPTIONAL_LOCKS=0`:** never take `index.lock` away from the developer's
  editor.
- **`GIT_TERMINAL_PROMPT=0`:** never block on a credential prompt.
- **`LC_ALL=C`:** parseable output.

Rewind runs `git rev-parse`, `ls-files`, `status` and `cat-file`, none of which
invoke repository hooks.

## Database restoration restrictions

Status: ✅ Implemented ([`internal/provider/postgres`](../internal/provider/postgres/postgres.go)).

- **Explicit opt-in:** only databases listed in `.rewind/config.yaml` are ever
  contacted. Nothing is auto-discovered.
- **Local targets only:**
  - A Compose service (tools run inside the container), or `host` set to
    `localhost`, `127.0.0.1`, `::1` or an absolute Unix socket directory. Other
    hostnames are rejected **without DNS resolution**, so `/etc/hosts` or DNS
    cannot redirect Rewind to a remote server.
  - The host is checked again in the command runner, as defense in depth.
- **A remote Docker endpoint is refused.** If `DOCKER_HOST` or the active Docker
  context is not a `unix://` socket, the Postgres provider refuses to act
  through it.
- **Identifier allow-list.** Database, user and service names must match
  `^[A-Za-z_][A-Za-z0-9_-]{0,62}$`, which rules out SQL and shell injection
  rather than relying on quoting alone. Identifiers are additionally quoted in
  SQL.
- **System databases are refused:** `postgres`, `template0`, `template1`.
- **Two switches for restore:** `allow_restore: true` on that database in the
  config, *and* `--databases` on the command line.
- **Swap, not overwrite:**
  1. Restore into `<db>_rewind_tmp` with `pg_restore --exit-on-error
     --single-transaction`.
  2. Only on success, block connections, terminate sessions and swap by renaming.
     A failed second rename is rolled back.
  3. A failed `pg_restore` leaves the original untouched (tested).
- **Recovery dump required:** the restore is refused unless the recovery snapshot
  dumped the current database successfully.
- **Version checks:** host mode refuses a `pg_dump` older than the server.
  Restore refuses a `pg_restore` older than the tool that made the dump.

## Dependency security

- **Small direct dependency set:** Cobra, `go.yaml.in/yaml/v3`, and
  `modernc.org/sqlite`, plus their transitive dependencies (see
  [TECH_STACK.md](TECH_STACK.md)). External tools (`git`, `docker`, `pg_dump`)
  are invoked as processes, not linked.
- **No shell:** external commands run with `exec.Command` argument vectors, never
  through a shell.
- ⏳ Planned: run `govulncheck` in CI and enable Dependabot. Neither is
  configured today; CI runs `go vet`, race-enabled tests, a `gofmt` check and a
  build.

## Logging and credential redaction

- **Structured logs** (`log/slog`) go to **stderr**; command results go to
  stdout. The default level is `warn` (`--log-level`, `REWIND_LOG_LEVEL`).
- **Never logged:** file contents, secrets, tokens or passwords. Contributors
  must not pass such values as log attributes (stated in
  [`internal/logging`](../internal/logging/logging.go) and
  [CONTRIBUTING.md](../CONTRIBUTING.md)).
- **No absolute paths in manifests.** Error details stored in manifests strip the
  absolute paths that Go's `os` errors embed (`errDetail`), keeping manifests
  free of machine-specific paths.
- **Docker** error messages are passed through from the CLI. They come from
  `stderr` of commands that never receive secrets as arguments.

## Known security limitations

| Limitation | Notes |
|---|---|
| No encryption at rest | Snapshot data, opted-in sensitive files and database dumps rely on `0700`/`0400` permissions only |
| Pattern-based secret detection | Secrets in arbitrary files (e.g. `config/local.json`) are captured unless excluded |
| Database dumps may contain personal data | Stored unencrypted; not deduplicated; no retention yet |
| Residual in-workspace symlink race | Between the parent-directory check and the write, another process could swap a parent for a symlink *inside* the workspace. `os.Root` still prevents escaping, but the write could land in a different directory within the workspace |
| Docker provider has no remote-endpoint check | Only the Postgres provider refuses a remote `DOCKER_HOST`/context. The Docker provider would start and stop services on whatever daemon the CLI targets |
| Repository config is otherwise trusted | `core.fsmonitor` is disabled. Other config affecting the commands used (e.g. `core.excludesFile`) is honored as Git would honor it |
| Symlink targets are restored as recorded | Including targets outside the workspace (with a warning) |
| No audit log | Restores are logged only at the configured log level |
| Case-insensitive filesystems (macOS) | Restore refuses any change to a path that differs only in letter case from another snapshot or current path, because both names refer to the same file there. Detection compares `.rewind` with `.REWIND`. Folding uses simple lowercase comparison; Unicode normalization differences (NFC vs NFD names) are not handled |
| Database left closed to connections | If a restore is interrupted after disabling connections but before the first rename, the database exists but refuses connections. Rewind cannot tell this apart from a deliberate setting, so it reports the cause and the fix (`ALTER DATABASE … ALLOW_CONNECTIONS true`) instead of changing it. An interruption *between* the renames is repaired automatically (see [LLD: failure recovery](LLD.md)) |

## Reporting a vulnerability

💡 Proposed process (not yet configured on the repository):

- **Report privately** through GitHub's private vulnerability reporting
  ("Security" tab → "Report a vulnerability") on
  `github.com/seyhachhorn-dev/rewind`. Do **not** open a public issue for
  suspected vulnerabilities.
- **Include:** affected version (`rewind version`), steps to reproduce, and
  impact.
- **Process:** maintainers acknowledge the report, fix it on a private branch,
  release a patched version, and then publish an advisory crediting the
  reporter.
