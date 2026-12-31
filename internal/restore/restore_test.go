package restore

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
	"github.com/seyhachhorn-dev/rewind/internal/diff"
	"github.com/seyhachhorn-dev/rewind/internal/lock"
	"github.com/seyhachhorn-dev/rewind/internal/manifest"
	"github.com/seyhachhorn-dev/rewind/internal/snapshot"
	"github.com/seyhachhorn-dev/rewind/internal/storage/blob"
	"github.com/seyhachhorn-dev/rewind/internal/storage/metadata"
)

type fx struct {
	t      *testing.T
	root   string
	data   string
	cfg    config.Project
	ws     metadata.Workspace
	snap   *snapshot.Engine
	engine *Engine
}

func setup(t *testing.T) *fx {
	t.Helper()
	t.Setenv("GIT_CEILING_DIRECTORIES", os.TempDir())
	ctx := context.Background()
	data := t.TempDir()
	root, _ := filepath.EvalSymlinks(t.TempDir())
	db, err := metadata.Open(ctx, filepath.Join(data, "m.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	store, _ := blob.Open(data)
	ws, _, _ := db.EnsureWorkspace(ctx, root)
	log := slog.New(slog.DiscardHandler)
	se := &snapshot.Engine{DB: db, Blobs: store, LockDir: data, Logger: log}
	return &fx{t: t, root: root, data: data, cfg: config.Default(), ws: ws, snap: se, engine: &Engine{Snap: se, Logger: log}}
}

func (f *fx) write(rel, content string) {
	f.t.Helper()
	p := filepath.Join(f.root, rel)
	os.MkdirAll(filepath.Dir(p), 0o755)
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fx) read(rel string) string {
	f.t.Helper()
	b, err := os.ReadFile(filepath.Join(f.root, rel))
	if err != nil {
		return "<" + err.Error() + ">"
	}
	return string(b)
}

func (f *fx) exists(rel string) bool {
	_, err := os.Lstat(filepath.Join(f.root, rel))
	return err == nil
}

func (f *fx) save(name string) metadata.Snapshot {
	f.t.Helper()
	res, err := f.snap.Save(context.Background(), f.ws, f.cfg, name)
	if err != nil {
		f.t.Fatal(err)
	}
	return res.Snapshot
}

func (f *fx) plan(s metadata.Snapshot, opts Options) *Plan {
	f.t.Helper()
	p, err := f.engine.Plan(context.Background(), f.ws, f.cfg, s, opts)
	if err != nil {
		f.t.Fatal(err)
	}
	return p
}

func (f *fx) restore(s metadata.Snapshot, opts Options) *Result {
	f.t.Helper()
	res, err := f.engine.Apply(context.Background(), f.ws, f.cfg, f.plan(s, opts))
	if err != nil {
		f.t.Fatal(err)
	}
	if len(res.Failed) > 0 || len(res.VerifyFailures) > 0 {
		f.t.Fatalf("failed=%v verify=%v", res.Failed, res.VerifyFailures)
	}
	return res
}

func (f *fx) assertNoDiff(s metadata.Snapshot) {
	f.t.Helper()
	m, err := f.snap.Load(s)
	if err != nil {
		f.t.Fatal(err)
	}
	rules, _, _, _ := snapshot.Rules(context.Background(), f.root, f.cfg)
	d, err := diff.Compare(context.Background(), f.root, rules, m)
	if err != nil {
		f.t.Fatal(err)
	}
	if len(d.Changes) != 0 {
		var lines []string
		for _, c := range d.Changes {
			lines = append(lines, string(c.Kind)+" "+c.Path)
		}
		f.t.Errorf("workspace differs from %s:\n%s", s.Name, strings.Join(lines, "\n"))
	}
}

// mutate applies every kind of change restore must undo.
func (f *fx) mutate() {
	f.write("edit.go", "agent rewrote this")
	os.Remove(filepath.Join(f.root, "gone.go"))
	f.write("new/deep/file.go", "agent added this")
	os.Chmod(filepath.Join(f.root, "run.sh"), 0o755)
	os.Remove(filepath.Join(f.root, "link"))
	os.Symlink("edit.go", filepath.Join(f.root, "link"))
	os.Remove(filepath.Join(f.root, "swap"))
	os.Symlink("edit.go", filepath.Join(f.root, "swap"))
}

func (f *fx) baseline() {
	f.write("edit.go", "original")
	f.write("gone.go", "will be deleted")
	f.write("run.sh", "#!/bin/sh")
	f.write("swap", "regular file")
	f.write("dir/keep.go", "x")
	os.Symlink("gone.go", filepath.Join(f.root, "link"))
}

func TestRoundTrip(t *testing.T) {
	f := setup(t)
	f.baseline()
	before := f.save("before-agent")
	f.mutate()

	p := f.plan(before, Options{})
	if p.Count(OpDelete) != 1 || p.Count(OpWrite) != 4 || p.Count(OpChmod) != 1 || len(p.Conflicts) != 0 {
		t.Fatalf("plan: delete=%d write=%d chmod=%d conflicts=%v", p.Count(OpDelete), p.Count(OpWrite), p.Count(OpChmod), p.Conflicts)
	}

	res := f.restore(before, Options{})
	if res.Recovery == nil || res.Recovery.Kind != metadata.KindRecovery || len(res.Applied) != 6 {
		t.Fatalf("result = %+v", res)
	}
	f.assertNoDiff(before)
	if f.exists("new") {
		t.Error("directory left empty by restore was not removed")
	}
	if fi, _ := os.Stat(filepath.Join(f.root, "run.sh")); fi.Mode().Perm() != 0o644 {
		t.Errorf("run.sh mode = %v", fi.Mode().Perm())
	}

	// Undo the restore with the recovery snapshot: back to the mutated state.
	f.restore(*res.Recovery, Options{})
	f.assertNoDiff(*res.Recovery)
	if f.read("new/deep/file.go") != "agent added this" || f.read("edit.go") != "agent rewrote this" {
		t.Error("recovery snapshot did not restore the pre-restore state")
	}
}

func TestDryRunChangesNothing(t *testing.T) {
	f := setup(t)
	f.baseline()
	before := f.save("s")
	f.mutate()
	f.plan(before, Options{})
	if f.read("edit.go") != "agent rewrote this" || !f.exists("new/deep/file.go") {
		t.Error("Plan modified the workspace")
	}
	if list, _ := f.snap.DB.ListSnapshots(context.Background(), f.ws.ID); len(list) != 1 {
		t.Errorf("Plan created snapshots: %d", len(list))
	}
}

func TestNothingToRestore(t *testing.T) {
	f := setup(t)
	f.baseline()
	s := f.save("s")
	res := f.restore(s, Options{})
	if res.Recovery != nil || len(res.Applied) != 0 {
		t.Errorf("no-op restore did work: %+v", res)
	}
}

func TestUncapturedFilesAreUntouched(t *testing.T) {
	f := setup(t)
	f.write("main.go", "v1")
	f.write(".env", "SECRET=old")
	f.write("node_modules/lib/index.js", "v1")
	s := f.save("s")

	f.write("main.go", "v2")
	f.write(".env", "SECRET=new")
	f.write("node_modules/lib/index.js", "v2")
	f.write("node_modules/added.js", "x")

	f.restore(s, Options{})
	if f.read("main.go") != "v1" {
		t.Error("main.go not restored")
	}
	if f.read(".env") != "SECRET=new" || f.read("node_modules/lib/index.js") != "v2" || !f.exists("node_modules/added.js") {
		t.Error("restore touched sensitive or excluded files")
	}
}

func TestKeepNew(t *testing.T) {
	f := setup(t)
	f.write("a.go", "v1")
	s := f.save("s")
	f.write("a.go", "v2")
	f.write("b.go", "new")
	f.restore(s, Options{KeepNew: true})
	if f.read("a.go") != "v1" || !f.exists("b.go") {
		t.Error("--keep-new not honored")
	}
}

func TestSkippedAtSnapshotIsNeverDeleted(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores permissions")
	}
	f := setup(t)
	f.write("a.go", "x")
	f.write("locked.dat", "important")
	os.Chmod(filepath.Join(f.root, "locked.dat"), 0o000)
	s := f.save("s") // locked.dat is skipped as unreadable
	os.Chmod(filepath.Join(f.root, "locked.dat"), 0o644)

	p := f.plan(s, Options{})
	if len(p.Actions) != 0 || len(p.NotComparable) != 1 {
		t.Fatalf("actions=%v notComparable=%v", p.Actions, p.NotComparable)
	}
	f.restore(s, Options{})
	if f.read("locked.dat") != "important" {
		t.Error("file skipped at snapshot time was deleted")
	}
}

func TestCorruptBlobAbortsBeforeAnyChange(t *testing.T) {
	f := setup(t)
	f.write("a.go", "original content")
	f.write("b.go", "b1")
	s := f.save("s")
	f.write("a.go", "changed")
	f.write("b.go", "b2")

	m, _ := f.snap.Load(s)
	for _, file := range m.Files {
		if file.Path == "a.go" {
			p := filepath.Join(f.data, "blobs", file.Hash[:2], file.Hash)
			os.Chmod(p, 0o600)
			os.WriteFile(p, []byte("rotten"), 0o600)
		}
	}
	_, err := f.engine.Apply(context.Background(), f.ws, f.cfg, f.plan(s, Options{}))
	if !errors.Is(err, ErrIntegrity) {
		t.Fatalf("err = %v, want ErrIntegrity", err)
	}
	if f.read("a.go") != "changed" || f.read("b.go") != "b2" {
		t.Error("workspace modified despite integrity failure")
	}
	if list, _ := f.snap.DB.ListSnapshots(context.Background(), f.ws.ID); len(list) != 1 {
		t.Error("recovery snapshot created despite integrity failure")
	}
}

func TestChangeAfterPlanIsNotOverwritten(t *testing.T) {
	f := setup(t)
	f.write("a.go", "v1")
	f.write("b.go", "v1")
	s := f.save("s")
	f.write("a.go", "v2")
	f.write("b.go", "v2")

	p := f.plan(s, Options{})
	// The user keeps editing between planning and applying.
	f.write("a.go", "v3 unsaved work")

	_, err := f.engine.Apply(context.Background(), f.ws, f.cfg, p)
	if !errors.Is(err, ErrRecoveryIncomplete) {
		t.Fatalf("err = %v, want ErrRecoveryIncomplete", err)
	}
	if f.read("a.go") != "v3 unsaved work" || f.read("b.go") != "v2" {
		t.Error("workspace modified although the plan was stale")
	}
}

func TestSymlinkedParentIsReplacedNotFollowed(t *testing.T) {
	f := setup(t)
	f.write("a/x.go", "v1")
	s := f.save("s")

	outside := t.TempDir()
	os.RemoveAll(filepath.Join(f.root, "a"))
	os.Symlink(outside, filepath.Join(f.root, "a"))

	// The symlink was created after the snapshot, so restore removes it and
	// recreates the real directory. It must never write through it.
	f.restore(s, Options{})
	if entries, _ := os.ReadDir(outside); len(entries) != 0 {
		t.Error("restore wrote through a symlink outside the workspace")
	}
	if fi, err := os.Lstat(filepath.Join(f.root, "a")); err != nil || !fi.IsDir() {
		t.Error("a was not restored as a real directory")
	}
	if f.read("a/x.go") != "v1" {
		t.Errorf("a/x.go = %q", f.read("a/x.go"))
	}
}

func TestSymlinkedParentKeptIsAConflict(t *testing.T) {
	f := setup(t)
	f.write("a/x.go", "v1")
	s := f.save("s")
	outside := t.TempDir()
	os.RemoveAll(filepath.Join(f.root, "a"))
	os.Symlink(outside, filepath.Join(f.root, "a"))

	// With --keep-new the symlink stays, so writing a/x.go would go through it.
	p := f.plan(s, Options{KeepNew: true})
	if len(p.Actions) != 0 || len(p.Conflicts) != 1 || !strings.Contains(p.Conflicts[0].Reason, "symbolic link") {
		t.Fatalf("actions=%v conflicts=%v", p.Actions, p.Conflicts)
	}
	f.engine.Apply(context.Background(), f.ws, f.cfg, p)
	if entries, _ := os.ReadDir(outside); len(entries) != 0 {
		t.Error("restore wrote through a symlink outside the workspace")
	}
}

func TestDirectoryReplacedByFile(t *testing.T) {
	f := setup(t)
	f.write("a", "was a file")
	s := f.save("s")
	os.Remove(filepath.Join(f.root, "a"))
	f.write("a/child.go", "x")

	f.restore(s, Options{})
	if f.read("a") != "was a file" {
		t.Errorf("a = %q", f.read("a"))
	}
}

func TestNonEmptyDirectoryIsAConflict(t *testing.T) {
	f := setup(t)
	f.write("a", "was a file")
	s := f.save("s")
	os.Remove(filepath.Join(f.root, "a"))
	f.write("a/node_modules/x.js", "ignored content must survive")

	res, err := f.engine.Apply(context.Background(), f.ws, f.cfg, f.plan(s, Options{}))
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Conflicts) != 1 || f.read("a/node_modules/x.js") != "ignored content must survive" {
		t.Errorf("conflicts=%v", res.Conflicts)
	}
}

func TestParentFileReplaced(t *testing.T) {
	f := setup(t)
	f.write("a/b.go", "v1")
	s := f.save("s")
	os.RemoveAll(filepath.Join(f.root, "a"))
	f.write("a", "now a file")

	f.restore(s, Options{})
	if f.read("a/b.go") != "v1" {
		t.Errorf("a/b.go = %q", f.read("a/b.go"))
	}
}

func TestRestoreFailsWhileLocked(t *testing.T) {
	f := setup(t)
	f.write("a", "1")
	s := f.save("s")
	f.write("a", "2")
	p := f.plan(s, Options{})
	l, _ := f.snap.Lock(f.ws)
	defer l.Release()
	if _, err := f.engine.Apply(context.Background(), f.ws, f.cfg, p); !errors.Is(err, lock.ErrLocked) {
		t.Errorf("err = %v, want ErrLocked", err)
	}
}

func TestRecoveryCoversNowExcludedFile(t *testing.T) {
	f := setup(t)
	f.cfg.Snapshot.Exclude = nil
	f.write("build/out.txt", "v1")
	s := f.save("s")
	f.write("build/out.txt", "v2 not otherwise captured")

	// Default rules exclude build/, so a normal save would not capture the
	// file restore is about to overwrite. The recovery must include it.
	f.cfg = config.Default()
	res := f.restore(s, Options{})
	rec, _ := f.snap.Load(*res.Recovery)
	found := false
	for _, file := range rec.Files {
		if file.Path == "build/out.txt" {
			found = true
		}
	}
	if !found || f.read("build/out.txt") != "v1" {
		t.Errorf("recovery missing overwritten file (found=%v) or not restored", found)
	}
}

func TestEscapingSymlinkWarns(t *testing.T) {
	f := setup(t)
	os.Symlink("/etc/hosts", filepath.Join(f.root, "hosts"))
	s := f.save("s")
	p := f.plan(s, Options{})
	if len(p.Warnings) != 1 || !strings.Contains(p.Warnings[0], "outside the workspace") {
		t.Errorf("warnings = %v", p.Warnings)
	}
}

func TestTempFilesAreIgnoredByScan(t *testing.T) {
	f := setup(t)
	f.write("a", "x")
	f.write(".rewind-tmp-deadbeef", "crash leftover")
	s := f.save("s")
	m, _ := f.snap.Load(s)
	for _, file := range m.Files {
		if strings.HasPrefix(file.Path, ".rewind-tmp-") {
			t.Error("temp file captured")
		}
	}
	_ = manifest.Format
}

func TestPlanReportsGitState(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	f := setup(t)
	git := func(args ...string) {
		cmd := exec.Command("git", append([]string{"-C", f.root}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@e", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@e")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	git("init", "-q", "-b", "main")
	f.write("a.go", "v1")
	git("add", ".")
	git("commit", "-q", "-m", "one")
	s := f.save("s")

	f.write("a.go", "v2")
	git("add", "a.go")
	git("commit", "-q", "-m", "agent commit")
	f.write("a.go", "v3")
	git("add", "a.go")

	p := f.plan(s, Options{})
	if len(p.GitDrift) != 1 || !strings.HasPrefix(p.GitDrift[0], "HEAD:") {
		t.Errorf("GitDrift = %v", p.GitDrift)
	}
	if len(p.StagedNow) != 1 || p.StagedNow[0] != "a.go" {
		t.Errorf("StagedNow = %v", p.StagedNow)
	}
	f.restore(s, Options{})
	if f.read("a.go") != "v1" {
		t.Errorf("a.go = %q", f.read("a.go"))
	}
}

func TestCaseOnlyRenameOnCaseInsensitiveFS(t *testing.T) {
	f := setup(t)
	f.engine.CaseInsensitive = func(string) bool { return true } // simulate macOS
	f.write("Readme.md", "docs")
	f.write("main.go", "v1")
	s := f.save("s")

	// Rename by letter case only, plus an unrelated change.
	os.Rename(filepath.Join(f.root, "Readme.md"), filepath.Join(f.root, "README.md"))
	f.write("main.go", "v2")

	p := f.plan(s, Options{})
	conflicted := map[string]bool{}
	for _, c := range p.Conflicts {
		conflicted[c.Path] = strings.Contains(c.Reason, "letter case")
	}
	if !conflicted["README.md"] || !conflicted["Readme.md"] {
		t.Fatalf("conflicts = %+v", p.Conflicts)
	}
	for _, a := range p.Actions {
		if strings.EqualFold(a.Path, "readme.md") {
			t.Errorf("case-colliding action planned: %+v", a)
		}
	}

	res, err := f.engine.Apply(context.Background(), f.ws, f.cfg, p)
	if err != nil {
		t.Fatal(err)
	}
	if f.read("README.md") != "docs" {
		t.Error("the renamed file was deleted or changed")
	}
	if f.read("main.go") != "v1" || len(res.Applied) != 1 {
		t.Errorf("unrelated change not restored: main.go=%q applied=%d", f.read("main.go"), len(res.Applied))
	}
}

func TestCaseOnlyRenameOnCaseSensitiveFS(t *testing.T) {
	f := setup(t)
	f.engine.CaseInsensitive = func(string) bool { return false } // Linux
	f.write("Readme.md", "docs")
	s := f.save("s")
	os.Rename(filepath.Join(f.root, "Readme.md"), filepath.Join(f.root, "README.md"))

	// On a case-sensitive filesystem these are different files, and the
	// rename is undone normally.
	f.restore(s, Options{})
	if f.read("Readme.md") != "docs" || f.exists("README.md") {
		t.Error("case rename not reverted on a case-sensitive filesystem")
	}
}
