package workspace

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/seyhachhorn-dev/rewind/internal/config"
)

// testEnv returns a project directory and Options whose home and data dirs
// are isolated inside t.TempDir().
func testEnv(t *testing.T) (project string, opts Options) {
	t.Helper()
	base := t.TempDir()
	home := filepath.Join(base, "home")
	project = filepath.Join(home, "src", "app")
	mustMkdir(t, project)
	return project, Options{HomeDir: home, DataDir: filepath.Join(home, ".local", "share", "rewind")}
}

func TestInitCreatesConfig(t *testing.T) {
	project, opts := testEnv(t)

	res, err := Init(project, opts)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Created {
		t.Error("Created = false on first init")
	}
	if res.ConfigPath != filepath.Join(res.Root, ".rewind", "config.yaml") {
		t.Errorf("ConfigPath = %s", res.ConfigPath)
	}
	cfg, err := config.Load(res.ConfigPath)
	if err != nil {
		t.Fatalf("written config does not load: %v", err)
	}
	if cfg.Version != config.SchemaVersion {
		t.Errorf("Version = %d", cfg.Version)
	}
}

func TestInitIsIdempotentAndPreservesEdits(t *testing.T) {
	project, opts := testEnv(t)
	res, err := Init(project, opts)
	if err != nil {
		t.Fatal(err)
	}
	edited := "version: 1\nsnapshot:\n  exclude: [tmp/]\n"
	if err := os.WriteFile(res.ConfigPath, []byte(edited), 0o644); err != nil {
		t.Fatal(err)
	}

	res2, err := Init(project, opts)
	if err != nil {
		t.Fatal(err)
	}
	if res2.Created {
		t.Error("Created = true on second init")
	}
	got, _ := os.ReadFile(res.ConfigPath)
	if string(got) != edited {
		t.Errorf("second init modified config:\n%s", got)
	}
}

func TestInitRejectsInvalidExistingConfig(t *testing.T) {
	project, opts := testEnv(t)
	mustMkdir(t, filepath.Join(project, ".rewind"))
	path := filepath.Join(project, ".rewind", "config.yaml")
	if err := os.WriteFile(path, []byte("version: 1\nbogus: true\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	_, err := Init(project, opts)
	if err == nil || !strings.Contains(err.Error(), "invalid") {
		t.Fatalf("err = %v, want invalid config error", err)
	}
	got, _ := os.ReadFile(path)
	if string(got) != "version: 1\nbogus: true\n" {
		t.Error("invalid config was overwritten")
	}
}

func TestInitPopulatesEmptyRewindDir(t *testing.T) {
	project, opts := testEnv(t)
	mustMkdir(t, filepath.Join(project, ".rewind"))

	res, err := Init(project, opts)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Created {
		t.Error("Created = false")
	}
}

func TestInitRejectsSymlinkedRewindDir(t *testing.T) {
	project, opts := testEnv(t)
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(project, ".rewind")); err != nil {
		t.Fatal(err)
	}

	if _, err := Init(project, opts); err == nil || !strings.Contains(err.Error(), "symbolic link") {
		t.Fatalf("err = %v, want symlink error", err)
	}
	if entries, _ := os.ReadDir(outside); len(entries) != 0 {
		t.Error("init wrote through the symlink")
	}
}

func TestInitRejectsRewindFile(t *testing.T) {
	project, opts := testEnv(t)
	if err := os.WriteFile(filepath.Join(project, ".rewind"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Init(project, opts); err == nil {
		t.Fatal("expected error when .rewind is a file")
	}
}

func TestInitRejectsNestedWorkspace(t *testing.T) {
	project, opts := testEnv(t)
	if _, err := Init(project, opts); err != nil {
		t.Fatal(err)
	}
	child := filepath.Join(project, "services", "api")
	mustMkdir(t, child)

	_, err := Init(child, opts)
	if !errors.Is(err, ErrNested) {
		t.Fatalf("err = %v, want ErrNested", err)
	}
	if _, err := os.Stat(filepath.Join(child, ".rewind")); !os.IsNotExist(err) {
		t.Error("nested .rewind was created")
	}
}

func TestInitRejectsUnsafeRoots(t *testing.T) {
	project, opts := testEnv(t)
	mustMkdir(t, opts.DataDir)
	inData := filepath.Join(opts.DataDir, "x")
	mustMkdir(t, inData)

	symlinkToHome := filepath.Join(t.TempDir(), "home-link")
	if err := os.Symlink(opts.HomeDir, symlinkToHome); err != nil {
		t.Fatal(err)
	}

	tests := map[string]string{
		"filesystem root":   "/",
		"home":              opts.HomeDir,
		"home via symlink":  symlinkToHome,
		"inside data dir":   inData,
		"contains data dir": filepath.Join(opts.HomeDir, ".local"),
	}
	for name, dir := range tests {
		t.Run(name, func(t *testing.T) {
			if _, err := Init(dir, opts); !errors.Is(err, ErrUnsafeRoot) {
				t.Errorf("Init(%s) err = %v, want ErrUnsafeRoot", dir, err)
			}
		})
	}
	_ = project
}

func TestInitRejectsNonDirectory(t *testing.T) {
	project, opts := testEnv(t)
	file := filepath.Join(project, "file.txt")
	if err := os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Init(file, opts); err == nil {
		t.Error("expected error for file path")
	}
	if _, err := Init(filepath.Join(project, "missing"), opts); err == nil {
		t.Error("expected error for missing path")
	}
}

func TestFindRoot(t *testing.T) {
	project, opts := testEnv(t)
	res, err := Init(project, opts)
	if err != nil {
		t.Fatal(err)
	}
	deep := filepath.Join(project, "a", "b")
	mustMkdir(t, deep)

	got, err := FindRoot(deep)
	if err != nil {
		t.Fatal(err)
	}
	if got != res.Root {
		t.Errorf("FindRoot = %s, want %s", got, res.Root)
	}

	if _, err := FindRoot(t.TempDir()); !errors.Is(err, ErrNotWorkspace) {
		t.Errorf("FindRoot(outside) err = %v, want ErrNotWorkspace", err)
	}
}

func TestDetect(t *testing.T) {
	project, opts := testEnv(t)
	mustMkdir(t, filepath.Join(project, ".git"))
	for _, f := range []string{"compose.yaml", "go.mod", "package.json"} {
		if err := os.WriteFile(filepath.Join(project, f), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// A directory named like a marker must not count.
	mustMkdir(t, filepath.Join(project, "Cargo.toml"))

	res, err := Init(project, opts)
	if err != nil {
		t.Fatal(err)
	}
	det := res.Detection
	if det.GitRoot != res.Root {
		t.Errorf("GitRoot = %q, want %q", det.GitRoot, res.Root)
	}
	if len(det.ComposeFiles) != 1 || det.ComposeFiles[0] != "compose.yaml" {
		t.Errorf("ComposeFiles = %v", det.ComposeFiles)
	}
	var names []string
	for _, e := range det.Ecosystems {
		names = append(names, e.Name)
	}
	if strings.Join(names, ",") != "Go,Node.js" {
		t.Errorf("Ecosystems = %v", names)
	}
}

func TestDetectGitInParent(t *testing.T) {
	project, _ := testEnv(t)
	repo := filepath.Dir(project)
	if err := os.WriteFile(filepath.Join(repo, ".git"), []byte("gitdir: elsewhere\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	det, err := Detect(project)
	if err != nil {
		t.Fatal(err)
	}
	if det.GitRoot != repo {
		t.Errorf("GitRoot = %q, want %q", det.GitRoot, repo)
	}
}

func TestIsWithin(t *testing.T) {
	tests := []struct {
		path, base string
		want       bool
	}{
		{"/a/b", "/a/b", true},
		{"/a/b/c", "/a/b", true},
		{"/a/bc", "/a/b", false},
		{"/a", "/a/b", false},
		{"/a/..b", "/a", true}, // a directory literally named "..b"
	}
	for _, tt := range tests {
		if got := isWithin(tt.path, tt.base); got != tt.want {
			t.Errorf("isWithin(%q, %q) = %v, want %v", tt.path, tt.base, got, tt.want)
		}
	}
}

func mustMkdir(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
}
