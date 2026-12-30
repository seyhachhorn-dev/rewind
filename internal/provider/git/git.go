// Package git captures Git repository state by running the git CLI.
//
// The CLI is the authoritative implementation of Git's semantics (ignore
// rules, index format, worktrees, submodules); reimplementing them would be
// a large and subtle source of bugs.
package git

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"

	"github.com/seyhachhorn-dev/rewind/internal/manifest"
	"github.com/seyhachhorn-dev/rewind/internal/storage/blob"
)

// ErrNotRepo means the workspace is not inside a Git repository.
var ErrNotRepo = errors.New("not a git repository")

// Repo is a workspace inside a Git repository.
type Repo struct {
	dir    string // workspace root; commands run here
	top    string // repository top level
	prefix string // workspace path within the repo, "" or "sub/dir/"
}

// Open locates the repository containing workspaceRoot. It returns
// ErrNotRepo if there is none, and an error if git is not installed.
func Open(ctx context.Context, workspaceRoot string) (*Repo, error) {
	if _, err := exec.LookPath("git"); err != nil {
		return nil, fmt.Errorf("git executable not found: %w", err)
	}
	out, err := run(ctx, workspaceRoot, nil, "rev-parse", "--show-toplevel", "--show-prefix")
	if err != nil {
		if strings.Contains(err.Error(), "not a git repository") {
			return nil, ErrNotRepo
		}
		return nil, err
	}
	lines := strings.Split(strings.TrimSuffix(string(out), "\n"), "\n")
	r := &Repo{dir: workspaceRoot, top: lines[0]}
	if len(lines) > 1 {
		r.prefix = lines[1]
	}
	return r, nil
}

// TopLevel returns the repository's top-level directory.
func (r *Repo) TopLevel() string { return r.top }

// Ignored returns a predicate reporting whether a workspace-relative path
// is ignored by Git (.gitignore, .git/info/exclude, core.excludesFile).
// Tracked files are never reported as ignored.
func (r *Repo) Ignored(ctx context.Context) (func(rel string, isDir bool) bool, error) {
	// --directory collapses fully-ignored directories into one entry
	// ("node_modules/"), keeping the output small.
	out, err := run(ctx, r.dir, nil, "ls-files", "-z", "--others", "--ignored", "--exclude-standard", "--directory", "--", ".")
	if err != nil {
		return nil, err
	}
	files := map[string]bool{}
	dirs := map[string]bool{}
	for _, p := range splitNUL(out) {
		if d, ok := strings.CutSuffix(p, "/"); ok {
			dirs[d] = true
		} else {
			files[p] = true
		}
	}
	return func(rel string, isDir bool) bool {
		if isDir {
			return dirs[rel]
		}
		return files[rel]
	}, nil
}

// Status returns the repository state without reading any file content.
func (r *Repo) Status(ctx context.Context) (*manifest.Git, error) {
	g, _, err := r.status(ctx)
	return g, err
}

// Capture returns the repository state and stores the staged (index)
// version of every staged file in the blob store, so a snapshot can tell
// staged changes apart from unstaged ones.
func (r *Repo) Capture(ctx context.Context, store *blob.Store) (g *manifest.Git, warnings []string, err error) {
	g, oids, err := r.status(ctx)
	if err != nil {
		return nil, nil, err
	}
	for i := range g.Changes {
		c := &g.Changes[i]
		oid, ok := oids[c.Path]
		if !ok {
			continue
		}
		ref, err := r.storeObject(ctx, oid, store)
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("could not capture staged content of %s: %v", c.Path, err))
			continue
		}
		c.IndexHash = ref.Hash
	}
	return g, warnings, nil
}

// status parses `git status --porcelain=v2`. It also returns the index
// object IDs of staged, non-deleted, non-submodule paths.
func (r *Repo) status(ctx context.Context) (*manifest.Git, map[string]string, error) {
	// Untracked files are left to the filesystem scan, which keeps this
	// output proportional to the number of changes.
	out, err := run(ctx, r.dir, nil, "status", "--porcelain=v2", "-z", "--branch", "--untracked-files=no", "--", ".")
	if err != nil {
		return nil, nil, err
	}
	g := &manifest.Git{RepoRoot: r.top, Prefix: strings.TrimSuffix(r.prefix, "/")}
	oids := map[string]string{}

	recs := splitNUL(out)
	for i := 0; i < len(recs); i++ {
		rec := recs[i]
		switch {
		case strings.HasPrefix(rec, "# "):
			parseHeader(g, rec[2:])
		case strings.HasPrefix(rec, "1 "), strings.HasPrefix(rec, "2 "):
			ordinary := rec[0] == '1'
			n := 9
			if !ordinary {
				n = 10 // extra rename-score field
			}
			f := strings.SplitN(rec, " ", n)
			if len(f) != n {
				return nil, nil, fmt.Errorf("unexpected git status record %q", rec)
			}
			c := manifest.GitChange{
				Path:      r.workspacePath(f[n-1]),
				Staged:    f[1][:1],
				Unstaged:  f[1][1:],
				Submodule: f[2][0] == 'S',
			}
			if mode, err := strconv.ParseUint(f[4], 8, 32); err == nil {
				c.IndexMode = uint32(mode)
			}
			if !ordinary {
				i++ // the rename source follows as its own NUL-terminated record
				if i < len(recs) {
					c.OrigRepoPath = recs[i]
				}
			}
			if c.Staged != "." && c.Staged != "D" && !c.Submodule {
				oids[c.Path] = f[7]
			}
			g.Changes = append(g.Changes, c)
		case strings.HasPrefix(rec, "u "):
			f := strings.SplitN(rec, " ", 11)
			if len(f) != 11 {
				return nil, nil, fmt.Errorf("unexpected git status record %q", rec)
			}
			g.Changes = append(g.Changes, manifest.GitChange{
				Path: r.workspacePath(f[10]), Staged: f[1][:1], Unstaged: f[1][1:], Conflict: true,
			})
		}
	}
	return g, oids, nil
}

func parseHeader(g *manifest.Git, h string) {
	key, val, _ := strings.Cut(h, " ")
	switch key {
	case "branch.oid":
		if val != "(initial)" {
			g.Head = val
		}
	case "branch.head":
		if val != "(detached)" {
			g.Branch = val
		}
	case "branch.upstream":
		g.Upstream = val
	case "branch.ab":
		fmt.Sscanf(val, "+%d -%d", &g.Ahead, &g.Behind)
	}
}

// workspacePath converts a repo-relative porcelain path to a
// workspace-relative one. Porcelain v2 paths are always repo-relative.
func (r *Repo) workspacePath(repoPath string) string {
	return strings.TrimPrefix(repoPath, r.prefix)
}

func (r *Repo) storeObject(ctx context.Context, oid string, store *blob.Store) (blob.Ref, error) {
	cmd := command(ctx, r.dir, "cat-file", "blob", oid)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return blob.Ref{}, err
	}
	if err := cmd.Start(); err != nil {
		return blob.Ref{}, err
	}
	ref, putErr := store.Put(bufio.NewReader(stdout))
	if putErr != nil {
		io.Copy(io.Discard, stdout) // let git exit
	}
	waitErr := cmd.Wait()
	if putErr != nil {
		return blob.Ref{}, putErr
	}
	if waitErr != nil {
		return blob.Ref{}, fmt.Errorf("git cat-file: %w: %s", waitErr, strings.TrimSpace(stderr.String()))
	}
	return ref, nil
}

func command(ctx context.Context, dir string, args ...string) *exec.Cmd {
	// -c core.fsmonitor=false: a repository's config can name an fsmonitor
	// hook that `git status` would execute; never run it on our behalf.
	full := append([]string{"-C", dir, "-c", "core.fsmonitor=false", "-c", "core.quotepath=false"}, args...)
	cmd := exec.CommandContext(ctx, "git", full...)
	cmd.Env = append(os.Environ(),
		"GIT_OPTIONAL_LOCKS=0",  // do not take index.lock for opportunistic refreshes
		"GIT_TERMINAL_PROMPT=0", // never block waiting for credentials
		"LC_ALL=C",              // stable, parseable messages
	)
	return cmd
}

func run(ctx context.Context, dir string, stdin io.Reader, args ...string) ([]byte, error) {
	cmd := command(ctx, dir, args...)
	cmd.Stdin = stdin
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("git %s: %w: %s", args[0], err, strings.TrimSpace(stderr.String()))
	}
	return stdout.Bytes(), nil
}

func splitNUL(b []byte) []string {
	s := strings.TrimSuffix(string(b), "\x00")
	if s == "" {
		return nil
	}
	return strings.Split(s, "\x00")
}
