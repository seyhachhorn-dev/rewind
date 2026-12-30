package git

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/seyhachhorn-dev/rewind/internal/manifest"
	"github.com/seyhachhorn-dev/rewind/internal/storage/blob"
)

// gitEnv isolates tests from the developer's global and system git config.
func gitEnv(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_AUTHOR_NAME", "Test")
	t.Setenv("GIT_AUTHOR_EMAIL", "test@example.com")
	t.Setenv("GIT_COMMITTER_NAME", "Test")
	t.Setenv("GIT_COMMITTER_EMAIL", "test@example.com")
}

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func write(t *testing.T, root, rel, content string) {
	t.Helper()
	p := filepath.Join(root, rel)
	os.MkdirAll(filepath.Dir(p), 0o755)
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func newRepo(t *testing.T) string {
	t.Helper()
	gitEnv(t)
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	git(t, dir, "init", "-q", "-b", "main")
	return dir
}

func changeFor(g *manifest.Git, path string) *manifest.GitChange {
	for i := range g.Changes {
		if g.Changes[i].Path == path {
			return &g.Changes[i]
		}
	}
	return nil
}

func TestOpenNotRepo(t *testing.T) {
	gitEnv(t)
	t.Setenv("GIT_CEILING_DIRECTORIES", os.TempDir())
	if _, err := Open(context.Background(), t.TempDir()); !errors.Is(err, ErrNotRepo) {
		t.Errorf("err = %v, want ErrNotRepo", err)
	}
}

func TestStatusInitialRepo(t *testing.T) {
	dir := newRepo(t)
	r, err := Open(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	g, err := r.Status(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if g.Head != "" || g.Branch != "main" || g.RepoRoot != dir {
		t.Errorf("g = %+v", g)
	}
}

func TestCaptureStagedAndUnstaged(t *testing.T) {
	ctx := context.Background()
	dir := newRepo(t)
	write(t, dir, "a.txt", "v1")
	write(t, dir, "old.txt", "rename me")
	write(t, dir, "gone.txt", "delete me")
	git(t, dir, "add", ".")
	git(t, dir, "commit", "-q", "-m", "init")
	head := git(t, dir, "rev-parse", "HEAD")

	write(t, dir, "a.txt", "v2-staged")
	git(t, dir, "add", "a.txt")
	write(t, dir, "a.txt", "v3-unstaged")
	git(t, dir, "mv", "old.txt", "new name.txt")
	git(t, dir, "rm", "-q", "gone.txt")
	write(t, dir, "untracked.txt", "x")

	r, err := Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	store, _ := blob.Open(t.TempDir())
	g, warnings, err := r.Capture(ctx, store)
	if err != nil || len(warnings) > 0 {
		t.Fatalf("Capture: %v %v", err, warnings)
	}
	if g.Head != head || g.Branch != "main" {
		t.Errorf("head/branch = %s/%s", g.Head, g.Branch)
	}

	a := changeFor(g, "a.txt")
	if a == nil || a.Staged != "M" || a.Unstaged != "M" {
		t.Fatalf("a.txt = %+v", a)
	}
	staged, err := store.ReadAll(a.IndexHash)
	if err != nil || string(staged) != "v2-staged" {
		t.Errorf("staged content = %q, %v", staged, err)
	}
	if a.IndexMode != 0o100644 {
		t.Errorf("IndexMode = %o", a.IndexMode)
	}

	ren := changeFor(g, "new name.txt")
	if ren == nil || ren.Staged != "R" || ren.OrigRepoPath != "old.txt" {
		t.Errorf("rename = %+v", ren)
	}
	gone := changeFor(g, "gone.txt")
	if gone == nil || gone.Staged != "D" || gone.IndexHash != "" {
		t.Errorf("delete = %+v", gone)
	}
	if changeFor(g, "untracked.txt") != nil {
		t.Error("untracked file reported by git status")
	}
}

func TestDetachedHead(t *testing.T) {
	ctx := context.Background()
	dir := newRepo(t)
	write(t, dir, "a", "x")
	git(t, dir, "add", ".")
	git(t, dir, "commit", "-q", "-m", "init")
	git(t, dir, "checkout", "-q", "--detach")

	r, _ := Open(ctx, dir)
	g, err := r.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if g.Branch != "" || g.Head == "" {
		t.Errorf("g = %+v", g)
	}
}

func TestWorkspaceInSubdirectory(t *testing.T) {
	ctx := context.Background()
	dir := newRepo(t)
	write(t, dir, "outside.txt", "x")
	write(t, dir, "svc/api/main.go", "v1")
	git(t, dir, "add", ".")
	git(t, dir, "commit", "-q", "-m", "init")
	write(t, dir, "outside.txt", "changed")
	write(t, dir, "svc/api/main.go", "v2")
	write(t, dir, ".gitignore", "*.log\n")
	write(t, dir, "svc/api/debug.log", "x")

	ws := filepath.Join(dir, "svc", "api")
	r, err := Open(ctx, ws)
	if err != nil {
		t.Fatal(err)
	}
	g, err := r.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if g.Prefix != "svc/api" || len(g.Changes) != 1 || g.Changes[0].Path != "main.go" {
		t.Errorf("g = %+v", g)
	}

	ignored, err := r.Ignored(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !ignored("debug.log", false) || ignored("main.go", false) {
		t.Error("ignore predicate wrong for workspace-relative paths")
	}
}

func TestIgnoredCollapsesDirectories(t *testing.T) {
	ctx := context.Background()
	dir := newRepo(t)
	write(t, dir, ".gitignore", "node_modules/\n*.tmp\n")
	write(t, dir, "node_modules/a/b.js", "x")
	write(t, dir, "x.tmp", "x")
	write(t, dir, "keep.go", "x")
	git(t, dir, "add", "-f", ".gitignore")

	r, _ := Open(ctx, dir)
	ignored, err := r.Ignored(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !ignored("node_modules", true) || !ignored("x.tmp", false) || ignored("keep.go", false) {
		t.Error("unexpected ignore results")
	}
}

func TestFsmonitorHookIsNotExecuted(t *testing.T) {
	ctx := context.Background()
	dir := newRepo(t)
	marker := filepath.Join(t.TempDir(), "pwned")
	hook := filepath.Join(t.TempDir(), "hook.sh")
	os.WriteFile(hook, []byte("#!/bin/sh\ntouch "+marker+"\n"), 0o755)
	git(t, dir, "config", "core.fsmonitor", hook)
	write(t, dir, "a", "x")
	git(t, dir, "-c", "core.fsmonitor=false", "add", ".")

	r, _ := Open(ctx, dir)
	if _, err := r.Status(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Error("repository fsmonitor hook was executed")
	}
}
