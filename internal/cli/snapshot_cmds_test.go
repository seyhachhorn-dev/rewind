package cli

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/seyhachhorn-dev/rewind/internal/storage/metadata"
	"github.com/seyhachhorn-dev/rewind/internal/workspace"
)

// initWorkspace creates and initializes a workspace and chdirs into it.
func initWorkspace(t *testing.T) string {
	t.Helper()
	_, project := isolate(t)
	if err := os.WriteFile(filepath.Join(project, "main.go"), []byte("package main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(project, ".env"), []byte("TOKEN=x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(project)
	if _, _, err := run(t, "init"); err != nil {
		t.Fatal(err)
	}
	return project
}

func TestSnapshotWorkflow(t *testing.T) {
	initWorkspace(t)

	out, _, err := run(t, "save", "before-agent")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`Saved snapshot "before-agent"`, "Files:    1", "1 sensitive (.env)"} {
		if !strings.Contains(out, want) {
			t.Errorf("save output missing %q:\n%s", want, out)
		}
	}

	out, _, err = run(t, "list")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "before-agent") || !strings.Contains(out, "complete") {
		t.Errorf("list output:\n%s", out)
	}

	out, _, err = run(t, "inspect", "before-agent", "--files", "--verify")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Status:   complete", "main.go", "sensitive  .env", "Integrity: OK"} {
		if !strings.Contains(out, want) {
			t.Errorf("inspect output missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, ".rewind/config.yaml") {
		t.Errorf("rewind's own config was captured:\n%s", out)
	}

	out, _, err = run(t, "status")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "Snapshots: 1") || !strings.Contains(out, "Latest:    before-agent") {
		t.Errorf("status output:\n%s", out)
	}

	if _, _, err := run(t, "save", "before-agent"); !errors.Is(err, metadata.ErrNameTaken) {
		t.Errorf("duplicate save err = %v", err)
	}

	out, _, err = run(t, "delete", "before-agent", "--yes")
	if err != nil || !strings.Contains(out, "Deleted snapshot") {
		t.Fatalf("delete: %v\n%s", err, out)
	}
	out, _, _ = run(t, "list")
	if !strings.Contains(out, "No snapshots yet") {
		t.Errorf("list after delete:\n%s", out)
	}
}

func TestDeleteConfirmation(t *testing.T) {
	initWorkspace(t)
	if _, _, err := run(t, "save", "s1"); err != nil {
		t.Fatal(err)
	}

	out, _, err := runWithInput(t, strings.NewReader("n\n"), "delete", "s1")
	if err != nil || !strings.Contains(out, "Aborted") {
		t.Fatalf("answer n: %v\n%s", err, out)
	}

	// Non-interactive stdin without --yes must refuse, not assume.
	f, err := os.CreateTemp(t.TempDir(), "stdin")
	if err != nil {
		t.Fatal(err)
	}
	f.WriteString("y\n")
	f.Seek(0, 0)
	if _, _, err := runWithInput(t, f, "delete", "s1"); !errors.Is(err, errNotConfirmed) {
		t.Fatalf("non-tty err = %v, want errNotConfirmed", err)
	}

	out, _, err = runWithInput(t, strings.NewReader("y\n"), "delete", "s1")
	if err != nil || !strings.Contains(out, "Deleted") {
		t.Fatalf("answer y: %v\n%s", err, out)
	}
}

func TestInspectVerifyFailsOnCorruption(t *testing.T) {
	initWorkspace(t)
	if _, _, err := run(t, "save", "s1"); err != nil {
		t.Fatal(err)
	}
	// Corrupt every content blob except the manifest (which is checked on
	// load and would fail earlier with a different error).
	blobs := filepath.Join(os.Getenv("HOME"), ".local", "share", "rewind", "blobs")
	content := []byte("package main\n")
	filepath.WalkDir(blobs, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		if b, _ := os.ReadFile(p); string(b) == string(content) {
			os.Chmod(p, 0o600)
			os.WriteFile(p, []byte("tampered"), 0o600)
		}
		return nil
	})

	out, _, err := run(t, "inspect", "s1", "--verify")
	if !errors.Is(err, errVerifyFailed) || !strings.Contains(out, "Integrity: FAILED (1 of") {
		t.Errorf("err = %v\n%s", err, out)
	}
}

func TestCommandsOutsideWorkspace(t *testing.T) {
	_, project := isolate(t)
	t.Chdir(project)
	for _, args := range [][]string{{"status"}, {"save", "x"}, {"list"}, {"inspect", "x"}, {"delete", "x", "--yes"}} {
		if _, _, err := run(t, args...); !errors.Is(err, workspace.ErrNotWorkspace) {
			t.Errorf("%v: err = %v, want ErrNotWorkspace", args, err)
		}
	}
}

func TestSaveFromSubdirectory(t *testing.T) {
	project := initWorkspace(t)
	sub := filepath.Join(project, "internal", "pkg")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(sub)
	out, _, err := run(t, "save", "from-sub")
	if err != nil || !strings.Contains(out, "Files:    1") {
		t.Errorf("save from subdir: %v\n%s", err, out)
	}
}

func TestInspectUnknownSnapshot(t *testing.T) {
	initWorkspace(t)
	if _, _, err := run(t, "inspect", "nope"); !errors.Is(err, metadata.ErrNotFound) {
		t.Errorf("err = %v, want ErrNotFound", err)
	}
}

// Regression: restore used to roll back .rewind/config.yaml, silently
// removing settings such as allow_restore that were added after the
// snapshot, which then blocked undoing the restore.
func TestRestoreNeverChangesRewindConfig(t *testing.T) {
	project := initWorkspace(t)
	cfgPath := filepath.Join(project, ".rewind", "config.yaml")
	if _, _, err := run(t, "save", "s1"); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(cfgPath)
	edited := string(b) + "# edited after the snapshot\n"
	os.WriteFile(cfgPath, []byte(edited), 0o644)
	os.WriteFile(filepath.Join(project, "main.go"), []byte("changed"), 0o644)

	out, _, err := run(t, "diff", "s1")
	if err != nil || strings.Contains(out, ".rewind") {
		t.Errorf("diff reports rewind config: %v\n%s", err, out)
	}
	if _, _, err := run(t, "restore", "s1", "--yes"); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(cfgPath); string(got) != edited {
		t.Error("restore changed .rewind/config.yaml")
	}
}
