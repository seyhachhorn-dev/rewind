package filesystem

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"syscall"
	"testing"

	"github.com/seyhachhorn-dev/rewind/internal/config"
	"github.com/seyhachhorn-dev/rewind/internal/manifest"
	"github.com/seyhachhorn-dev/rewind/internal/pathmatch"
	"github.com/seyhachhorn-dev/rewind/internal/storage/blob"
)

func rulesFrom(cfg config.Snapshot) Rules {
	return Rules{
		Exclude:     pathmatch.MustCompile(cfg.Exclude),
		Sensitive:   pathmatch.MustCompile(cfg.Sensitive),
		Include:     pathmatch.MustCompile(cfg.Include),
		MaxFileSize: cfg.MaxFileSizeMB << 20,
	}
}

func write(t *testing.T, root, rel, content string) {
	t.Helper()
	p := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func paths(cands []Candidate) []string {
	var out []string
	for _, c := range cands {
		out = append(out, c.Path)
	}
	return out
}

func skippedBy(res ScanResult, reason string) []string {
	var out []string
	for _, s := range res.Skipped {
		if s.Reason == reason {
			out = append(out, s.Path)
		}
	}
	return out
}

func TestScanDefaultRules(t *testing.T) {
	root := t.TempDir()
	write(t, root, "main.go", "package main")
	write(t, root, "src/app.js", "x")
	write(t, root, ".env", "SECRET=1")
	write(t, root, "api/.env.local", "SECRET=2")
	write(t, root, "certs/server.pem", "key")
	write(t, root, "node_modules/lib/index.js", "x")
	write(t, root, "web/node_modules/lib/index.js", "x")
	write(t, root, ".git/HEAD", "ref: refs/heads/main")
	write(t, root, "build/out.bin", "x")
	if err := os.Symlink("main.go", filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/etc/passwd", filepath.Join(root, "escape")); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(root, "pipe"), 0o644); err != nil {
		t.Fatal(err)
	}

	res, err := Scan(context.Background(), root, rulesFrom(config.Default().Snapshot))
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"escape", "link", "main.go", "src/app.js"}
	if got := paths(res.Candidates); !slices.Equal(got, want) {
		t.Errorf("candidates = %v, want %v", got, want)
	}
	if got := skippedBy(res, manifest.SkipSensitive); !slices.Equal(got, []string{".env", "api/.env.local", "certs/server.pem"}) {
		t.Errorf("sensitive skipped = %v", got)
	}
	if got := skippedBy(res, manifest.SkipSpecial); !slices.Equal(got, []string{"pipe"}) {
		t.Errorf("special skipped = %v", got)
	}
	for _, c := range res.Candidates {
		if c.Path == "escape" && (c.Type != manifest.TypeSymlink || c.Target != "/etc/passwd") {
			t.Errorf("symlink recorded wrongly: %+v", c)
		}
	}
	if res.Incomplete {
		t.Error("Incomplete = true")
	}
}

func TestScanIncludeOverrides(t *testing.T) {
	root := t.TempDir()
	write(t, root, ".env", "SECRET=1")
	write(t, root, "node_modules/patched/index.js", "x")
	write(t, root, "node_modules/other/index.js", "x")
	write(t, root, "ignored.log", "x")

	cfg := config.Default().Snapshot
	cfg.Include = []string{".env", "node_modules/patched/index.js", "ignored.log"}
	rules := rulesFrom(cfg)
	rules.Ignored = func(rel string, _ bool) bool { return rel == "ignored.log" }

	res, err := Scan(context.Background(), root, rules)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{".env", "ignored.log", "node_modules/patched/index.js"}
	if got := paths(res.Candidates); !slices.Equal(got, want) {
		t.Errorf("candidates = %v, want %v", got, want)
	}
	for _, c := range res.Candidates {
		if c.Path == ".env" && !c.Sensitive {
			t.Error(".env not marked sensitive")
		}
	}
}

func TestScanVCSIgnored(t *testing.T) {
	root := t.TempDir()
	write(t, root, "keep.txt", "x")
	write(t, root, "debug.log", "x")
	write(t, root, "tmp/cache.dat", "x")

	rules := rulesFrom(config.Default().Snapshot)
	rules.Ignored = func(rel string, isDir bool) bool {
		return rel == "debug.log" || (isDir && rel == "tmp")
	}
	res, err := Scan(context.Background(), root, rules)
	if err != nil {
		t.Fatal(err)
	}
	if got := paths(res.Candidates); !slices.Equal(got, []string{"keep.txt"}) {
		t.Errorf("candidates = %v", got)
	}
}

func TestScanMaxFileSize(t *testing.T) {
	root := t.TempDir()
	write(t, root, "small.txt", "x")
	big := make([]byte, 2<<20)
	if err := os.WriteFile(filepath.Join(root, "big.bin"), big, 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default().Snapshot
	cfg.MaxFileSizeMB = 1
	res, err := Scan(context.Background(), root, rulesFrom(cfg))
	if err != nil {
		t.Fatal(err)
	}
	if got := paths(res.Candidates); !slices.Equal(got, []string{"small.txt"}) {
		t.Errorf("candidates = %v", got)
	}
	if got := skippedBy(res, manifest.SkipTooLarge); !slices.Equal(got, []string{"big.bin"}) {
		t.Errorf("too large = %v", got)
	}
}

func TestScanUnreadableDirectory(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores permissions")
	}
	root := t.TempDir()
	write(t, root, "ok.txt", "x")
	write(t, root, "locked/secret.txt", "x")
	locked := filepath.Join(root, "locked")
	if err := os.Chmod(locked, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(locked, 0o755) })

	res, err := Scan(context.Background(), root, rulesFrom(config.Default().Snapshot))
	if err != nil {
		t.Fatal(err)
	}
	if !res.Incomplete || !slices.Equal(skippedBy(res, manifest.SkipUnreadable), []string{"locked"}) {
		t.Errorf("Incomplete=%v skipped=%v", res.Incomplete, res.Skipped)
	}
}

func TestStore(t *testing.T) {
	root := t.TempDir()
	write(t, root, "a.txt", "same")
	write(t, root, "b.txt", "same")
	write(t, root, "c.sh", "#!/bin/sh")
	if err := os.Chmod(filepath.Join(root, "c.sh"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("a.txt", filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	store, err := blob.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	scan, err := Scan(ctx, root, rulesFrom(config.Default().Snapshot))
	if err != nil {
		t.Fatal(err)
	}

	res, err := Store(ctx, root, scan.Candidates, store)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Files) != 4 || res.Incomplete {
		t.Fatalf("res = %+v", res)
	}
	byPath := map[string]manifest.File{}
	for _, f := range res.Files {
		byPath[f.Path] = f
	}
	if byPath["a.txt"].Hash != byPath["b.txt"].Hash {
		t.Error("identical files have different hashes")
	}
	if byPath["c.sh"].Mode != 0o755 {
		t.Errorf("c.sh mode = %v", byPath["c.sh"].Mode)
	}
	if byPath["link"].Hash != "" || byPath["link"].Target != "a.txt" {
		t.Errorf("link = %+v", byPath["link"])
	}
	if want := int64(len("same") + len("#!/bin/sh")); res.NewBytes != want {
		t.Errorf("NewBytes = %d, want %d (dedup)", res.NewBytes, want)
	}

	// A second capture of unchanged files writes nothing new.
	res2, err := Store(ctx, root, scan.Candidates, store)
	if err != nil {
		t.Fatal(err)
	}
	if res2.NewBytes != 0 {
		t.Errorf("second Store NewBytes = %d, want 0", res2.NewBytes)
	}
}

func TestStoreRefusesSymlinkSwappedAfterScan(t *testing.T) {
	root := t.TempDir()
	write(t, root, "a.txt", "content")
	outside := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(outside, []byte("outside"), 0o644); err != nil {
		t.Fatal(err)
	}
	store, _ := blob.Open(t.TempDir())
	ctx := context.Background()
	scan, err := Scan(ctx, root, rulesFrom(config.Default().Snapshot))
	if err != nil {
		t.Fatal(err)
	}

	// Race simulation: replace the scanned file with a symlink out of root.
	os.Remove(filepath.Join(root, "a.txt"))
	if err := os.Symlink(outside, filepath.Join(root, "a.txt")); err != nil {
		t.Fatal(err)
	}
	res, err := Store(ctx, root, scan.Candidates, store)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Files) != 0 || !res.Incomplete {
		t.Errorf("content outside the workspace was captured: %+v", res)
	}
}

func TestStoreDetectsChangedFile(t *testing.T) {
	root := t.TempDir()
	write(t, root, "a.txt", "before")
	store, _ := blob.Open(t.TempDir())
	ctx := context.Background()
	scan, _ := Scan(ctx, root, rulesFrom(config.Default().Snapshot))

	write(t, root, "a.txt", "after, and longer")
	res, err := Store(ctx, root, scan.Candidates, store)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Incomplete || len(res.Warnings) != 1 {
		t.Errorf("change not detected: %+v", res)
	}
}

func TestCaseInsensitiveDetection(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, ".rewind"), 0o755); err != nil {
		t.Fatal(err)
	}
	got := CaseInsensitive(root)
	switch runtime.GOOS {
	case "linux":
		if got {
			t.Error("Linux temp directory reported as case-insensitive")
		}
	case "darwin":
		// macOS defaults to case-insensitive APFS (as on CI runners).
		if !got {
			t.Error("macOS temp directory reported as case-sensitive")
		}
	}
	if CaseInsensitive(t.TempDir()) {
		t.Error("directory without .rewind reported as case-insensitive")
	}
}
