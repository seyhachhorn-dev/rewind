// Package workspace discovers and initializes Rewind workspaces.
//
// A workspace is a directory tree whose root contains .rewind/config.yaml.
// Every later operation (save, diff, restore) is confined to that tree.
package workspace

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/seyhachhorn-dev/rewind/internal/config"
	"github.com/seyhachhorn-dev/rewind/internal/fsutil"
)

var (
	// ErrNotWorkspace means no enclosing workspace was found.
	ErrNotWorkspace = errors.New("not inside a rewind workspace (run 'rewind init')")
	// ErrNested means the directory is inside an existing workspace.
	ErrNested = errors.New("directory is inside an existing rewind workspace")
	// ErrUnsafeRoot means the directory is too broad or overlaps rewind's
	// own storage.
	ErrUnsafeRoot = errors.New("refusing to use this directory as a workspace root")
)

// Options are the environment-dependent inputs to Init.
type Options struct {
	// HomeDir is the user's home directory. It may not be a workspace root:
	// snapshotting an entire home directory is almost never intended.
	HomeDir string
	// DataDir is rewind's storage directory. A workspace may neither contain
	// it (snapshots would recursively capture themselves) nor live inside it.
	DataDir string
}

// InitResult describes the outcome of Init.
type InitResult struct {
	Root       string
	ConfigPath string
	// Created is false when the workspace was already initialized.
	Created   bool
	Detection Detection
}

// Init makes dir a workspace root by creating .rewind/config.yaml. It is
// idempotent: running it on an initialized workspace with a valid config
// succeeds without modifying anything. It never overwrites an existing file.
func Init(dir string, opts Options) (InitResult, error) {
	root, err := canonicalDir(dir)
	if err != nil {
		return InitResult{}, err
	}
	if err := checkSafeRoot(root, opts); err != nil {
		return InitResult{}, err
	}

	cfgDir := filepath.Join(root, config.DirName)
	cfgPath := filepath.Join(cfgDir, config.FileName)
	res := InitResult{Root: root, ConfigPath: cfgPath}

	exists, err := checkExistingConfigDir(cfgDir, cfgPath)
	if err != nil {
		return InitResult{}, err
	}
	if !exists {
		if parent, ok, err := findAncestorWorkspace(root); err != nil {
			return InitResult{}, err
		} else if ok {
			return InitResult{}, fmt.Errorf("%w: %s", ErrNested, parent)
		}

		data, err := config.Marshal(config.Default())
		if err != nil {
			return InitResult{}, err
		}
		// 0755/0644: the config is meant to be committed and holds no secrets.
		if err := os.Mkdir(cfgDir, 0o755); err != nil && !errors.Is(err, fs.ErrExist) {
			return InitResult{}, fmt.Errorf("create %s: %w", cfgDir, err)
		}
		if err := fsutil.CreateFileAtomic(cfgPath, data, 0o644); err != nil {
			if !errors.Is(err, fs.ErrExist) {
				return InitResult{}, err
			}
			// Lost a race with a concurrent init; validate what it wrote.
			if _, err := config.Load(cfgPath); err != nil {
				return InitResult{}, err
			}
		} else {
			res.Created = true
		}
	}

	det, err := Detect(root)
	if err != nil {
		return InitResult{}, err
	}
	res.Detection = det
	return res, nil
}

// checkExistingConfigDir inspects an existing .rewind entry without
// following symlinks. It reports whether a valid config is already present.
func checkExistingConfigDir(cfgDir, cfgPath string) (bool, error) {
	fi, err := os.Lstat(cfgDir)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	// A symlinked .rewind could redirect writes outside the workspace.
	if fi.Mode()&fs.ModeSymlink != 0 {
		return false, fmt.Errorf("%s is a symbolic link; refusing to use it", cfgDir)
	}
	if !fi.IsDir() {
		return false, fmt.Errorf("%s exists but is not a directory", cfgDir)
	}

	fi, err = os.Lstat(cfgPath)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil // empty .rewind/ left behind; safe to populate
	}
	if err != nil {
		return false, err
	}
	if !fi.Mode().IsRegular() {
		return false, fmt.Errorf("%s exists but is not a regular file", cfgPath)
	}
	if _, err := config.Load(cfgPath); err != nil {
		return false, fmt.Errorf("existing workspace config is invalid; fix or remove it manually: %w", err)
	}
	return true, nil
}

// FindRoot returns the root of the workspace containing dir, walking up the
// directory tree. It returns ErrNotWorkspace if there is none.
func FindRoot(dir string) (string, error) {
	start, err := canonicalDir(dir)
	if err != nil {
		return "", err
	}
	for d := start; ; d = filepath.Dir(d) {
		ok, err := isWorkspaceRoot(d)
		if err != nil {
			return "", err
		}
		if ok {
			return d, nil
		}
		if d == filepath.Dir(d) {
			return "", ErrNotWorkspace
		}
	}
}

func findAncestorWorkspace(root string) (string, bool, error) {
	for d := filepath.Dir(root); ; d = filepath.Dir(d) {
		ok, err := isWorkspaceRoot(d)
		if err != nil || ok {
			return d, ok, err
		}
		if d == filepath.Dir(d) {
			return "", false, nil
		}
	}
}

func isWorkspaceRoot(dir string) (bool, error) {
	fi, err := os.Stat(filepath.Join(dir, config.DirName, config.FileName))
	switch {
	case err == nil:
		return fi.Mode().IsRegular(), nil
	case errors.Is(err, fs.ErrNotExist), errors.Is(err, fs.ErrPermission):
		// An unreadable ancestor (e.g. another user's directory) cannot be
		// a workspace we are allowed to operate on.
		return false, nil
	default:
		return false, err
	}
}

// canonicalDir returns the absolute, symlink-free path of dir and checks
// that it is a directory. Comparing canonical paths is what makes the
// boundary checks in this package resistant to symlink tricks.
func canonicalDir(dir string) (string, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	real, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", fmt.Errorf("resolve %s: %w", dir, err)
	}
	fi, err := os.Stat(real)
	if err != nil {
		return "", err
	}
	if !fi.IsDir() {
		return "", fmt.Errorf("%s is not a directory", dir)
	}
	return real, nil
}

func checkSafeRoot(root string, opts Options) error {
	if root == filepath.Dir(root) {
		return fmt.Errorf("%w: %s is the filesystem root", ErrUnsafeRoot, root)
	}
	if opts.HomeDir != "" && root == canonicalBestEffort(opts.HomeDir) {
		return fmt.Errorf("%w: %s is your home directory; run 'rewind init' inside a project directory", ErrUnsafeRoot, root)
	}
	if opts.DataDir != "" {
		data := canonicalBestEffort(opts.DataDir)
		if isWithin(root, data) || isWithin(data, root) {
			return fmt.Errorf("%w: %s overlaps rewind's data directory %s", ErrUnsafeRoot, root, data)
		}
	}
	return nil
}

// canonicalBestEffort resolves symlinks in the longest existing prefix of
// path, so that paths that do not exist yet (e.g. a fresh data dir) still
// compare correctly against canonical workspace roots.
func canonicalBestEffort(path string) string {
	path = filepath.Clean(path)
	var rest []string
	for p := path; ; p = filepath.Dir(p) {
		if real, err := filepath.EvalSymlinks(p); err == nil {
			for i := len(rest) - 1; i >= 0; i-- {
				real = filepath.Join(real, rest[i])
			}
			return real
		}
		if p == filepath.Dir(p) {
			return path
		}
		rest = append(rest, filepath.Base(p))
	}
}

// isWithin reports whether path is base or a descendant of base. Both must
// be clean absolute paths.
func isWithin(path, base string) bool {
	rel, err := filepath.Rel(base, path)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !startsWithDotDot(rel))
}

func startsWithDotDot(rel string) bool {
	return len(rel) >= 3 && rel[:3] == ".."+string(filepath.Separator)
}
