package snapshot

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/seyhachhorn-dev/rewind/internal/config"
	"github.com/seyhachhorn-dev/rewind/internal/lock"
	"github.com/seyhachhorn-dev/rewind/internal/manifest"
	"github.com/seyhachhorn-dev/rewind/internal/storage/blob"
	"github.com/seyhachhorn-dev/rewind/internal/storage/metadata"
)

type fixture struct {
	engine *Engine
	ws     metadata.Workspace
	root   string
	data   string
}

func setup(t *testing.T) fixture {
	t.Helper()
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CEILING_DIRECTORIES", os.TempDir())
	ctx := context.Background()
	data := t.TempDir()
	root, _ := filepath.EvalSymlinks(t.TempDir())
	db, err := metadata.Open(ctx, filepath.Join(data, "metadata.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	store, err := blob.Open(data)
	if err != nil {
		t.Fatal(err)
	}
	ws, _, err := db.EnsureWorkspace(ctx, root)
	if err != nil {
		t.Fatal(err)
	}
	return fixture{
		engine: &Engine{DB: db, Blobs: store, LockDir: data, Version: "test", Logger: slog.New(slog.DiscardHandler)},
		ws:     ws, root: root, data: data,
	}
}

func (f fixture) write(t *testing.T, rel, content string) {
	t.Helper()
	p := filepath.Join(f.root, rel)
	os.MkdirAll(filepath.Dir(p), 0o755)
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestSaveLoadVerify(t *testing.T) {
	ctx := context.Background()
	f := setup(t)
	f.write(t, "main.go", "package main")
	f.write(t, ".env", "TOKEN=hunter2")

	res, err := f.engine.Save(ctx, f.ws, config.Default(), "first")
	if err != nil {
		t.Fatal(err)
	}
	if res.Snapshot.Status != manifest.StatusComplete || res.Snapshot.FileCount != 1 {
		t.Errorf("snapshot = %+v", res.Snapshot)
	}
	if res.Manifest.Git != nil {
		t.Error("Git state recorded for non-repo")
	}

	m, err := f.engine.Load(res.Snapshot)
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Files) != 1 || m.Files[0].Path != "main.go" {
		t.Errorf("files = %+v", m.Files)
	}
	if len(m.Skipped) != 1 || m.Skipped[0].Path != ".env" || m.Skipped[0].Reason != manifest.SkipSensitive {
		t.Errorf("skipped = %+v", m.Skipped)
	}
	problems, err := f.engine.Verify(ctx, m)
	if err != nil || len(problems) != 0 {
		t.Errorf("Verify = %v, %v", problems, err)
	}
}

func TestSecretContentNeverStored(t *testing.T) {
	ctx := context.Background()
	f := setup(t)
	f.write(t, "a.txt", "ok")
	f.write(t, ".env", "TOKEN=hunter2-unique-secret")
	f.write(t, "keys/server.pem", "-----BEGIN PRIVATE KEY-----unique")
	if _, err := f.engine.Save(ctx, f.ws, config.Default(), "s"); err != nil {
		t.Fatal(err)
	}
	err := filepath.WalkDir(f.data, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || strings.HasSuffix(p, ".db") || strings.Contains(p, ".db-") {
			return err
		}
		b, _ := os.ReadFile(p)
		if strings.Contains(string(b), "hunter2-unique-secret") || strings.Contains(string(b), "PRIVATE KEY-----unique") {
			t.Errorf("secret content found in %s", p)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestSaveRejectsDuplicateAndInvalidNames(t *testing.T) {
	ctx := context.Background()
	f := setup(t)
	f.write(t, "a", "x")
	if _, err := f.engine.Save(ctx, f.ws, config.Default(), "dup"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.engine.Save(ctx, f.ws, config.Default(), "dup"); !errors.Is(err, metadata.ErrNameTaken) {
		t.Errorf("err = %v, want ErrNameTaken", err)
	}
	for _, bad := range []string{"", "-rf", "has space", "a/b", strings.Repeat("x", 101), ".hidden"} {
		if _, err := f.engine.Save(ctx, f.ws, config.Default(), bad); err == nil {
			t.Errorf("Save(%q) succeeded", bad)
		}
	}
}

func TestSaveFailsWhileLocked(t *testing.T) {
	f := setup(t)
	l, err := f.engine.Lock(f.ws)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Release()
	if _, err := f.engine.Save(context.Background(), f.ws, config.Default(), "x"); !errors.Is(err, lock.ErrLocked) {
		t.Errorf("err = %v, want ErrLocked", err)
	}
}

func TestSaveDeduplicatesAcrossSnapshots(t *testing.T) {
	ctx := context.Background()
	f := setup(t)
	f.write(t, "big.txt", strings.Repeat("x", 10000))
	r1, err := f.engine.Save(ctx, f.ws, config.Default(), "one")
	if err != nil {
		t.Fatal(err)
	}
	r2, err := f.engine.Save(ctx, f.ws, config.Default(), "two")
	if err != nil {
		t.Fatal(err)
	}
	if r1.NewBytes != 10000 || r2.NewBytes != 0 {
		t.Errorf("NewBytes = %d, %d; want 10000, 0", r1.NewBytes, r2.NewBytes)
	}
}

func TestLoadDetectsCorruptManifest(t *testing.T) {
	ctx := context.Background()
	f := setup(t)
	f.write(t, "a", "x")
	res, err := f.engine.Save(ctx, f.ws, config.Default(), "s")
	if err != nil {
		t.Fatal(err)
	}
	h := res.Snapshot.ManifestHash
	p := filepath.Join(f.data, "blobs", h[:2], h)
	os.Chmod(p, 0o600)
	os.WriteFile(p, []byte(`{"format":1}`), 0o600)

	if _, err := f.engine.Load(res.Snapshot); !errors.Is(err, blob.ErrCorrupt) {
		t.Errorf("err = %v, want ErrCorrupt", err)
	}
}

func TestVerifyReportsMissingBlob(t *testing.T) {
	ctx := context.Background()
	f := setup(t)
	f.write(t, "a", "content")
	res, _ := f.engine.Save(ctx, f.ws, config.Default(), "s")
	h := res.Manifest.Files[0].Hash
	os.Remove(filepath.Join(f.data, "blobs", h[:2], h))

	problems, err := f.engine.Verify(ctx, res.Manifest)
	if err != nil {
		t.Fatal(err)
	}
	if len(problems) != 1 || !errors.Is(problems[0].Err, blob.ErrNotFound) {
		t.Errorf("problems = %v", problems)
	}
}

func TestSaveInGitRepo(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	ctx := context.Background()
	f := setup(t)
	run := func(args ...string) {
		cmd := exec.Command("git", append([]string{"-C", f.root}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@e", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@e")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	run("init", "-q", "-b", "main")
	f.write(t, ".gitignore", "*.log\n")
	f.write(t, "app.go", "v1")
	run("add", ".")
	run("commit", "-q", "-m", "init")
	f.write(t, "app.go", "v2")
	run("add", "app.go")
	f.write(t, "debug.log", "noise")
	f.write(t, "notes.txt", "untracked but not ignored")

	res, err := f.engine.Save(ctx, f.ws, config.Default(), "git")
	if err != nil {
		t.Fatal(err)
	}
	m := res.Manifest
	if m.Git == nil || m.Git.Branch != "main" || len(m.Git.Changes) != 1 || m.Git.Changes[0].IndexHash == "" {
		t.Fatalf("git = %+v", m.Git)
	}
	var got []string
	for _, file := range m.Files {
		got = append(got, file.Path)
	}
	if strings.Join(got, ",") != ".gitignore,app.go,notes.txt" {
		t.Errorf("files = %v (debug.log must be excluded via .gitignore)", got)
	}
	if res.Snapshot.GitBranch != "main" || res.Snapshot.GitHead == "" {
		t.Errorf("index row = %+v", res.Snapshot)
	}
}
