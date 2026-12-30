package xdg

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestResolve(t *testing.T) {
	home := func() (string, error) { return "/home/dev", nil }

	tests := []struct {
		name string
		env  map[string]string
		want Dirs
	}{
		{
			name: "defaults",
			env:  map[string]string{},
			want: Dirs{
				Data:   "/home/dev/.local/share/rewind",
				Config: "/home/dev/.config/rewind",
				Cache:  "/home/dev/.cache/rewind",
				State:  "/home/dev/.local/state/rewind",
			},
		},
		{
			name: "absolute overrides",
			env: map[string]string{
				"XDG_DATA_HOME":   "/data",
				"XDG_CONFIG_HOME": "/cfg/",
				"XDG_CACHE_HOME":  "/cache",
				"XDG_STATE_HOME":  "/state",
			},
			want: Dirs{Data: "/data/rewind", Config: "/cfg/rewind", Cache: "/cache/rewind", State: "/state/rewind"},
		},
		{
			name: "relative overrides are ignored",
			env:  map[string]string{"XDG_DATA_HOME": "relative/data"},
			want: Dirs{
				Data:   "/home/dev/.local/share/rewind",
				Config: "/home/dev/.config/rewind",
				Cache:  "/home/dev/.cache/rewind",
				State:  "/home/dev/.local/state/rewind",
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := resolve(func(k string) string { return tt.env[k] }, home)
			if err != nil {
				t.Fatal(err)
			}
			if got != tt.want {
				t.Errorf("resolve() = %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestResolveHomeErrors(t *testing.T) {
	getenv := func(string) string { return "" }
	if _, err := resolve(getenv, func() (string, error) { return "", errors.New("no home") }); err == nil {
		t.Error("expected error when home is unknown")
	}
	if _, err := resolve(getenv, func() (string, error) { return "relative", nil }); err == nil {
		t.Error("expected error for relative home")
	}
}

func TestEnsurePrivateDir(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "a", "rewind")
	if err := EnsurePrivateDir(dir); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o700 {
		t.Errorf("perm = %#o, want 0700", fi.Mode().Perm())
	}
	// Idempotent.
	if err := EnsurePrivateDir(dir); err != nil {
		t.Errorf("second call: %v", err)
	}
}

func TestEnsurePrivateDirRejectsOpenPermissions(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "rewind")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o755); err != nil { // defeat umask
		t.Fatal(err)
	}
	if err := EnsurePrivateDir(dir); !IsInsecurePerm(err) {
		t.Errorf("err = %v, want InsecurePermError", err)
	}
}

func TestEnsurePrivateDirRejectsFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rewind")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := EnsurePrivateDir(path); err == nil {
		t.Error("expected error for regular file")
	}
}
