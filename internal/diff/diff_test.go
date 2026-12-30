package diff

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/seyhachhorn-dev/rewind/internal/config"
	"github.com/seyhachhorn-dev/rewind/internal/manifest"
	"github.com/seyhachhorn-dev/rewind/internal/provider/filesystem"
	"github.com/seyhachhorn-dev/rewind/internal/snapshot"
	"github.com/seyhachhorn-dev/rewind/internal/storage/blob"
	"github.com/seyhachhorn-dev/rewind/internal/storage/metadata"
)

type env struct {
	root   string
	engine *snapshot.Engine
	ws     metadata.Workspace
}

func setup(t *testing.T) env {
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
	return env{root: root, ws: ws, engine: &snapshot.Engine{DB: db, Blobs: store, LockDir: data, Logger: slog.New(slog.DiscardHandler)}}
}

func (e env) write(t *testing.T, rel, content string, mode os.FileMode) {
	t.Helper()
	p := filepath.Join(e.root, rel)
	os.MkdirAll(filepath.Dir(p), 0o755)
	if err := os.WriteFile(p, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
	os.Chmod(p, mode)
}

func (e env) save(t *testing.T, cfg config.Project) *manifest.Manifest {
	t.Helper()
	res, err := e.engine.Save(context.Background(), e.ws, cfg, "s")
	if err != nil {
		t.Fatal(err)
	}
	return res.Manifest
}

func (e env) compare(t *testing.T, cfg config.Project, m *manifest.Manifest) Result {
	t.Helper()
	rules, err := filesystem.CompileRules(cfg.Snapshot)
	if err != nil {
		t.Fatal(err)
	}
	res, err := Compare(context.Background(), e.root, rules, m)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func kinds(res Result) map[string]Kind {
	out := map[string]Kind{}
	for _, c := range res.Changes {
		out[c.Path] = c.Kind
	}
	return out
}

func TestCompare(t *testing.T) {
	e := setup(t)
	cfg := config.Default()
	e.write(t, "same.go", "x", 0o644)
	e.write(t, "edit.go", "v1", 0o644)
	e.write(t, "gone.go", "x", 0o644)
	e.write(t, "run.sh", "x", 0o644)
	e.write(t, "swap", "file", 0o644)
	os.Symlink("same.go", filepath.Join(e.root, "link"))
	m := e.save(t, cfg)

	e.write(t, "edit.go", "v2", 0o644)
	os.Remove(filepath.Join(e.root, "gone.go"))
	os.Chmod(filepath.Join(e.root, "run.sh"), 0o755)
	e.write(t, "new.go", "x", 0o644)
	os.Remove(filepath.Join(e.root, "swap"))
	os.Symlink("same.go", filepath.Join(e.root, "swap"))
	os.Remove(filepath.Join(e.root, "link"))
	os.Symlink("edit.go", filepath.Join(e.root, "link"))
	e.write(t, ".env", "SECRET=changed", 0o600) // sensitive: out of scope

	got := kinds(e.compare(t, cfg, m))
	want := map[string]Kind{
		"edit.go": Modified, "gone.go": Deleted, "run.sh": Mode,
		"new.go": Created, "swap": Type, "link": Modified,
	}
	if len(got) != len(want) {
		t.Errorf("changes = %v, want %v", got, want)
	}
	for p, k := range want {
		if got[p] != k {
			t.Errorf("%s: kind = %q, want %q", p, got[p], k)
		}
	}
}

func TestCompareNoChanges(t *testing.T) {
	e := setup(t)
	e.write(t, "a", "x", 0o644)
	m := e.save(t, config.Default())
	if res := e.compare(t, config.Default(), m); len(res.Changes) != 0 {
		t.Errorf("changes = %+v", res.Changes)
	}
}

func TestCompareFileNowExcluded(t *testing.T) {
	e := setup(t)
	e.write(t, "build/out.txt", "v1", 0o644)
	cfg := config.Default()
	cfg.Snapshot.Exclude = nil
	m := e.save(t, cfg)

	// Under the default rules build/ is excluded, but the snapshot has the
	// file, so it is still compared rather than reported as deleted.
	if got := kinds(e.compare(t, config.Default(), m)); len(got) != 0 {
		t.Errorf("unchanged excluded file reported: %v", got)
	}
	e.write(t, "build/out.txt", "v2", 0o644)
	if got := kinds(e.compare(t, config.Default(), m)); got["build/out.txt"] != Modified {
		t.Errorf("changes = %v", got)
	}
}

func TestCompareSkippedAtSnapshotIsNotCreated(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores permissions")
	}
	e := setup(t)
	e.write(t, "locked.txt", "x", 0o000)
	m := e.save(t, config.Default())
	os.Chmod(filepath.Join(e.root, "locked.txt"), 0o644)

	res := e.compare(t, config.Default(), m)
	if len(res.Changes) != 0 || len(res.NotComparable) != 1 || res.NotComparable[0] != "locked.txt" {
		t.Errorf("changes=%v notComparable=%v", res.Changes, res.NotComparable)
	}
}

func TestCompareFileReplacedByDirectory(t *testing.T) {
	e := setup(t)
	e.write(t, "a", "file", 0o644)
	m := e.save(t, config.Default())
	os.Remove(filepath.Join(e.root, "a"))
	e.write(t, "a/b", "x", 0o644)

	got := kinds(e.compare(t, config.Default(), m))
	if got["a"] != Type || got["a/b"] != Created {
		t.Errorf("changes = %v", got)
	}
}

func TestCompareParentReplacedByFile(t *testing.T) {
	e := setup(t)
	e.write(t, "a/b", "x", 0o644)
	m := e.save(t, config.Default())
	os.RemoveAll(filepath.Join(e.root, "a"))
	e.write(t, "a", "now a file", 0o644)

	got := kinds(e.compare(t, config.Default(), m))
	if got["a/b"] != Deleted || got["a"] != Created {
		t.Errorf("changes = %v", got)
	}
}

func TestDiffNeverContainsContent(t *testing.T) {
	e := setup(t)
	cfg := config.Default()
	cfg.Snapshot.Include = []string{".env"}
	e.write(t, ".env", "TOKEN=old-secret-value", 0o600)
	m := e.save(t, cfg)
	e.write(t, ".env", "TOKEN=new-secret-value", 0o600)

	res := e.compare(t, cfg, m)
	var buf bytes.Buffer
	for _, c := range res.Changes {
		buf.WriteString(c.Path + string(c.Kind))
		if c.Current != nil {
			buf.WriteString(c.Current.Target)
		}
	}
	if bytes.Contains(buf.Bytes(), []byte("secret-value")) {
		t.Error("diff result contains file content")
	}
}

func TestClassify(t *testing.T) {
	tests := map[string]Category{
		"main.go":                     Source,
		"web/src/App.vue":             Source,
		"go.mod":                      Dependencies,
		"web/package-lock.json":       Dependencies,
		"requirements-dev.txt":        Dependencies,
		"Dockerfile":                  Docker,
		"deploy/Dockerfile.prod":      Docker,
		"compose.yaml":                Docker,
		"docker-compose.override.yml": Docker,
		"config/app.yaml":             Configuration,
		".env.example":                Configuration,
		".rewind/config.yaml":         Configuration,
		"pyproject.toml":              Dependencies,
	}
	for p, want := range tests {
		if got := Classify(p); got != want {
			t.Errorf("Classify(%q) = %q, want %q", p, got, want)
		}
	}
}

func TestGitDrift(t *testing.T) {
	snap := &manifest.Git{Branch: "main", Head: "1111111aaaa"}
	if d := GitDrift(snap, &manifest.Git{Branch: "main", Head: "1111111aaaa"}); d != nil {
		t.Errorf("drift = %v", d)
	}
	d := GitDrift(snap, &manifest.Git{Branch: "", Head: "2222222bbbb"})
	if len(d) != 2 || d[0] != "branch: main → (detached)" || d[1] != "HEAD:   1111111 → 2222222" {
		t.Errorf("drift = %v", d)
	}
	if GitDrift(nil, snap) != nil {
		t.Error("drift with unknown snapshot state")
	}
}

func TestCompareIgnoresRewindDirInOldSnapshots(t *testing.T) {
	e := setup(t)
	e.write(t, "a", "x", 0o644)
	m := e.save(t, config.Default())
	// Simulate a snapshot from an older version that captured .rewind/.
	m.Files = append(m.Files, manifest.File{Path: ".rewind/config.yaml", Type: manifest.TypeFile, Mode: 0o644, Hash: m.Files[0].Hash})
	m.Sort()
	if res := e.compare(t, config.Default(), m); len(res.Changes) != 0 {
		t.Errorf("changes = %+v", res.Changes)
	}
}
