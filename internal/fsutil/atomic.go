// Package fsutil contains crash-safe filesystem primitives.
package fsutil

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// CreateFileAtomic writes data to path, but only if path does not already
// exist. Readers never observe a partially written file, and an existing
// file is never replaced, even if another process creates it concurrently.
//
// It works by writing and fsyncing a temporary file in the same directory,
// then hard-linking it into place. link(2) fails with EEXIST instead of
// overwriting, which makes the "does it exist?" check and the create a single
// atomic step. (A plain rename(2) would silently replace the target.)
//
// If path exists, the returned error satisfies errors.Is(err, fs.ErrExist).
func CreateFileAtomic(path string, data []byte, perm fs.FileMode) (err error) {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return fmt.Errorf("create temp file: %w", err)
	}
	tmpName := tmp.Name()
	// The temporary name is always removed: on failure it is garbage, and on
	// success the data is reachable through the new link.
	defer func() {
		if rmErr := os.Remove(tmpName); rmErr != nil && !errors.Is(rmErr, fs.ErrNotExist) && err == nil {
			err = fmt.Errorf("remove temp file: %w", rmErr)
		}
	}()

	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return fmt.Errorf("write temp file: %w", err)
	}
	// CreateTemp uses 0600; apply the requested mode explicitly so it is not
	// affected by the umask.
	if err := tmp.Chmod(perm); err != nil {
		tmp.Close()
		return fmt.Errorf("chmod temp file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return fmt.Errorf("sync temp file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp file: %w", err)
	}

	if err := os.Link(tmpName, path); err != nil {
		var linkErr *os.LinkError
		if errors.As(err, &linkErr) && errors.Is(linkErr.Err, fs.ErrExist) {
			return fmt.Errorf("%s: %w", path, fs.ErrExist)
		}
		return fmt.Errorf("link %s: %w", path, err)
	}
	return syncDir(dir)
}

// syncDir fsyncs a directory so that a newly created entry survives a crash.
func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return fmt.Errorf("open dir for sync: %w", err)
	}
	defer d.Close()
	if err := d.Sync(); err != nil {
		return fmt.Errorf("sync dir %s: %w", dir, err)
	}
	return nil
}
