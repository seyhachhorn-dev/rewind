package cli

import (
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func TestDiffAndRestoreWorkflow(t *testing.T) {
	project := initWorkspace(t)
	write := func(rel, content string) {
		t.Helper()
		p := filepath.Join(project, rel)
		os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("go.mod", "module x\n")
	if _, _, err := run(t, "save", "before-agent"); err != nil {
		t.Fatal(err)
	}

	// Simulate an agent run.
	write("main.go", "package main // rewritten\n")
	write("go.mod", "module x\nrequire y v1\n")
	write("agent_notes.md", "x")
	write(".env", "TOKEN=agent-leaked-this")

	out, _, err := run(t, "diff", "before-agent")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"WORKSPACE DIFF  before-agent", "Source code:\n  1 file modified, 1 file created",
		"Dependencies:\n  1 file modified", "M  main.go", "A  agent_notes.md"} {
		if !strings.Contains(out, want) {
			t.Errorf("diff missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "agent-leaked-this") || strings.Contains(out, ".env") {
		t.Errorf("diff exposed sensitive file:\n%s", out)
	}

	out, _, err = run(t, "restore", "before-agent", "--dry-run")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "Restore  2 files") || !strings.Contains(out, "Delete   1 file") || !strings.Contains(out, "DRY RUN — nothing was changed.") || !strings.Contains(out, "  rewind restore before-agent\n") {
		t.Errorf("dry-run output:\n%s", out)
	}
	if b, _ := os.ReadFile(filepath.Join(project, "main.go")); !strings.Contains(string(b), "rewritten") {
		t.Error("dry run changed files")
	}

	out, _, err = run(t, "restore", "before-agent", "--yes")
	if err != nil {
		t.Fatalf("restore: %v\n%s", err, out)
	}
	if !strings.Contains(out, "Restored 3 file changes") || !strings.Contains(out, "Verified") {
		t.Errorf("restore output:\n%s", out)
	}
	if b, _ := os.ReadFile(filepath.Join(project, "main.go")); string(b) != "package main\n" {
		t.Errorf("main.go = %q", b)
	}
	if b, _ := os.ReadFile(filepath.Join(project, ".env")); string(b) != "TOKEN=agent-leaked-this" {
		t.Error("restore touched .env")
	}

	out, _, _ = run(t, "diff", "before-agent")
	if !strings.Contains(out, "No differences.") {
		t.Errorf("diff after restore:\n%s", out)
	}

}

func TestRestoreUndoHint(t *testing.T) {
	project := initWorkspace(t)
	if _, _, err := run(t, "save", "s1"); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(project, "main.go"), []byte("changed"), 0o644)

	out, _, err := run(t, "restore", "s1", "-y")
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`To undo: rewind restore (\S+)`).FindStringSubmatch(out)
	if m == nil {
		t.Fatalf("no undo hint:\n%s", out)
	}
	if _, _, err := run(t, "restore", m[1], "-y"); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(project, "main.go")); string(b) != "changed" {
		t.Errorf("undo did not bring back the pre-restore state: %q", b)
	}

	out, _, _ = run(t, "list")
	if !strings.Contains(out, "recovery") {
		t.Errorf("list does not show recovery kind:\n%s", out)
	}
}

func TestRestoreRequiresConfirmation(t *testing.T) {
	project := initWorkspace(t)
	run(t, "save", "s1")
	os.WriteFile(filepath.Join(project, "main.go"), []byte("changed"), 0o644)

	f, _ := os.CreateTemp(t.TempDir(), "stdin")
	if _, _, err := runWithInput(t, f, "restore", "s1"); !errors.Is(err, errNotConfirmed) {
		t.Fatalf("err = %v, want errNotConfirmed", err)
	}
	out, _, err := runWithInput(t, strings.NewReader("n\n"), "restore", "s1")
	if err != nil || !strings.Contains(out, "Aborted. Nothing was changed.") {
		t.Fatalf("answer n: %v\n%s", err, out)
	}
	if b, _ := os.ReadFile(filepath.Join(project, "main.go")); string(b) != "changed" {
		t.Error("file changed without confirmation")
	}
}

func TestRestoreNothingToDo(t *testing.T) {
	initWorkspace(t)
	run(t, "save", "s1")
	out, _, err := run(t, "restore", "s1", "--yes")
	if err != nil || !strings.Contains(out, "Nothing to restore") {
		t.Errorf("%v\n%s", err, out)
	}
	out, _, _ = run(t, "list")
	if strings.Contains(out, "recovery-") {
		t.Error("no-op restore created a recovery snapshot")
	}
}
