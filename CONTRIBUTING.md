# Contributing to Rewind

Thanks for your interest! Rewind changes files on people's machines, so
correctness and safety come before features. Please read
[docs/IMPLEMENTED_FEATURES.md](docs/IMPLEMENTED_FEATURES.md) for the current
feature breakdown, and [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md) before
changing the snapshot or restore code.

## Development setup

Requirements: Linux, Go (version in `go.mod`), Git.

```bash
git clone https://github.com/seyhachhorn-dev/rewind
cd rewind
make check   # go vet + race-enabled tests + gofmt check (what CI runs)
make build   # ./bin/rewind
```

Tests never touch your real home directory: they use `t.TempDir()` and set
`HOME` / `XDG_*` explicitly. Keep it that way.

## Commit messages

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
`filesystem`, `config`.

Examples:

```
feat(restore): add --keep-new to preserve files created since the snapshot
fix(cli): suggest snapshot names on typos
docs: document the restore safety model
```

Mark breaking changes (snapshot format, config schema, CLI behavior) with `!`
after the type, e.g. `feat(storage)!: ...`, and explain the migration in the body.

## Pull requests

- Keep each PR focused on one change; split refactors from behavior changes.
- Add tests for new behavior and for every bug fix (a failing test first).
- Changes to `restore`, `storage`, or the manifest format need tests for
  failure cases (crashes, corruption, concurrent edits), not just the happy path.
- Never log or print file contents, secrets, or tokens.
- Update the docs in `docs/` when you change behavior or on-disk formats.
