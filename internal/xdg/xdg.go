// Package xdg resolves rewind's per-user directories according to the
// XDG Base Directory Specification.
//
// https://specifications.freedesktop.org/basedir-spec/latest/
package xdg

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

const appName = "rewind"

// Dirs holds the absolute paths of rewind's per-user directories.
type Dirs struct {
	Data   string // snapshots, blobs, metadata.db  ($XDG_DATA_HOME/rewind)
	Config string // global config.yaml             ($XDG_CONFIG_HOME/rewind)
	Cache  string // disposable, rebuildable data    ($XDG_CACHE_HOME/rewind)
	State  string // logs, locks, history            ($XDG_STATE_HOME/rewind)
}

// Resolve returns rewind's directories for the current user. It does not
// create them.
func Resolve() (Dirs, error) {
	return resolve(os.Getenv, os.UserHomeDir)
}

func resolve(getenv func(string) string, homeDir func() (string, error)) (Dirs, error) {
	home, err := homeDir()
	if err != nil {
		return Dirs{}, fmt.Errorf("determine home directory: %w", err)
	}
	if !filepath.IsAbs(home) {
		return Dirs{}, fmt.Errorf("home directory %q is not an absolute path", home)
	}

	base := func(env, fallback string) string {
		// The spec says relative paths in these variables are invalid and
		// must be ignored, so a stray relative value cannot redirect
		// storage into the current working directory.
		if v := getenv(env); v != "" && filepath.IsAbs(v) {
			return filepath.Join(filepath.Clean(v), appName)
		}
		return filepath.Join(home, fallback, appName)
	}

	return Dirs{
		Data:   base("XDG_DATA_HOME", ".local/share"),
		Config: base("XDG_CONFIG_HOME", ".config"),
		Cache:  base("XDG_CACHE_HOME", ".cache"),
		State:  base("XDG_STATE_HOME", ".local/state"),
	}, nil
}

// EnsurePrivateDir creates dir (and missing parents) with mode 0700 and
// verifies that it is a directory. Snapshot data may contain source code and,
// when opted in, secrets, so it must not be readable by other users.
//
// It returns an error if an existing directory is accessible by group or
// other; it does not silently chmod a directory it did not create.
func EnsurePrivateDir(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create %s: %w", dir, err)
	}
	fi, err := os.Stat(dir)
	if err != nil {
		return fmt.Errorf("stat %s: %w", dir, err)
	}
	if !fi.IsDir() {
		return fmt.Errorf("%s exists but is not a directory", dir)
	}
	if perm := fi.Mode().Perm(); perm&0o077 != 0 {
		return &InsecurePermError{Path: dir, Perm: perm}
	}
	return nil
}

// InsecurePermError reports a private directory with permissions that are
// too open.
type InsecurePermError struct {
	Path string
	Perm os.FileMode
}

func (e *InsecurePermError) Error() string {
	return fmt.Sprintf("%s has permissions %#o; it must not be accessible by other users (run: chmod 700 %s)", e.Path, e.Perm, e.Path)
}

// IsInsecurePerm reports whether err is an *InsecurePermError.
func IsInsecurePerm(err error) bool {
	var target *InsecurePermError
	return errors.As(err, &target)
}
