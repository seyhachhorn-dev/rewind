package cli

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/seyhachhorn-dev/rewind/internal/buildinfo"
)

// run executes the CLI in-process with isolated HOME and XDG directories.
func run(t *testing.T, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	return runWithInput(t, nil, args...)
}

func runWithInput(t *testing.T, in io.Reader, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	cmd := NewRootCommand()
	if in != nil {
		cmd.SetIn(in)
	}
	var out, errOut bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&errOut)
	cmd.SetArgs(args)
	err = cmd.Execute()
	return out.String(), errOut.String(), err
}

// isolate points HOME and XDG_DATA_HOME into a temp dir and returns a
// project directory inside the fake home.
func isolate(t *testing.T) (home, project string) {
	t.Helper()
	home = t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_DATA_HOME", "")
	t.Setenv("XDG_STATE_HOME", "")
	t.Setenv(EnvAllowRoot, "")
	t.Setenv("GIT_CEILING_DIRECTORIES", home)
	project = filepath.Join(home, "projects", "app")
	if err := os.MkdirAll(project, 0o755); err != nil {
		t.Fatal(err)
	}
	return home, project
}

func TestVersionCommand(t *testing.T) {
	out, _, err := run(t, "version")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(out, "rewind "+buildinfo.Version) {
		t.Errorf("version output = %q", out)
	}
}

func TestVersionFlag(t *testing.T) {
	out, _, err := run(t, "--version")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(out, "rewind ") {
		t.Errorf("--version output = %q", out)
	}
}

func TestVersionRejectsArgs(t *testing.T) {
	if _, _, err := run(t, "version", "extra"); err == nil {
		t.Error("expected error for extra argument")
	}
}

func TestInitCommand(t *testing.T) {
	home, project := isolate(t)
	if err := os.WriteFile(filepath.Join(project, "go.mod"), []byte("module x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Chdir(project)

	out, _, err := run(t, "init")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Initialized Rewind workspace", ".rewind/config.yaml", "Go (go.mod)", "never captured"} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}
	if _, err := os.Stat(filepath.Join(project, ".rewind", "config.yaml")); err != nil {
		t.Errorf("config not created: %v", err)
	}

	dataDir := filepath.Join(home, ".local", "share", "rewind")
	fi, err := os.Stat(dataDir)
	if err != nil {
		t.Fatalf("data dir not created: %v", err)
	}
	if fi.Mode().Perm() != 0o700 {
		t.Errorf("data dir perm = %#o, want 0700", fi.Mode().Perm())
	}

	out, _, err = run(t, "init")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "already initialized") {
		t.Errorf("second init output:\n%s", out)
	}
}

func TestInitWithPathArgument(t *testing.T) {
	_, project := isolate(t)
	if _, _, err := run(t, "init", project); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(project, ".rewind", "config.yaml")); err != nil {
		t.Errorf("config not created: %v", err)
	}
}

func TestInitRefusesHomeDirectory(t *testing.T) {
	home, _ := isolate(t)
	_, _, err := run(t, "init", home)
	if err == nil || !strings.Contains(err.Error(), "home directory") {
		t.Fatalf("err = %v, want home directory refusal", err)
	}
}

func TestInitRefusesRoot(t *testing.T) {
	_, project := isolate(t)
	old := geteuid
	t.Cleanup(func() { geteuid = old })
	geteuid = func() int { return 0 }

	if _, _, err := run(t, "init", project); !errors.Is(err, errRunningAsRoot) {
		t.Fatalf("err = %v, want errRunningAsRoot", err)
	}
	if _, err := os.Stat(filepath.Join(project, ".rewind")); !os.IsNotExist(err) {
		t.Error("init as root created files")
	}

	t.Setenv(EnvAllowRoot, "1")
	if _, _, err := run(t, "init", project); err != nil {
		t.Fatalf("with %s=1: %v", EnvAllowRoot, err)
	}
}

func TestDebugLogsGoToStderr(t *testing.T) {
	_, project := isolate(t)
	out, errOut, err := run(t, "--log-level", "debug", "init", project)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "level=DEBUG") {
		t.Error("debug logs leaked into stdout")
	}
	if !strings.Contains(errOut, "level=DEBUG") {
		t.Errorf("expected debug logs on stderr, got %q", errOut)
	}
}

func TestInvalidLogLevel(t *testing.T) {
	if _, _, err := run(t, "--log-level", "loud", "version"); err == nil {
		t.Error("expected error for invalid log level")
	}
}
