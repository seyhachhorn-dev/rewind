// Package blob implements a content-addressable store: every blob is named
// by the SHA-256 of its contents, so identical content is stored once and
// any corruption is detectable by re-hashing.
//
// Layout:
//
//	<data>/blobs/ab/abcdef...   (first two hex chars shard the directory)
//	<data>/temporary/           (in-progress writes; same filesystem)
//
// Blobs are immutable and written read-only (0400). The hash covers the
// uncompressed content; if compression is added later, it changes how bytes
// are stored on disk, not how blobs are named.
package blob

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
)

// ErrNotFound means the store has no blob with the requested hash.
var ErrNotFound = errors.New("blob not found")

// ErrCorrupt means a blob's content no longer matches its hash.
var ErrCorrupt = errors.New("blob is corrupt")

// Store is a content-addressable blob store rooted in a data directory.
type Store struct {
	blobDir string
	tmpDir  string
}

// Open prepares a store under dataDir, creating its directories (0700).
func Open(dataDir string) (*Store, error) {
	s := &Store{
		blobDir: filepath.Join(dataDir, "blobs"),
		tmpDir:  filepath.Join(dataDir, "temporary"),
	}
	for _, d := range []string{s.blobDir, s.tmpDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return nil, fmt.Errorf("create %s: %w", d, err)
		}
	}
	return s, nil
}

// Ref identifies stored content.
type Ref struct {
	Hash string // lowercase hex SHA-256
	Size int64
	// New is true if this Put stored new bytes, false if the content was
	// already present (deduplicated).
	New bool
}

// ValidHash reports whether h is a well-formed lowercase hex SHA-256.
// Hashes come from manifests on disk, so they must be validated before
// being turned into paths; otherwise "../../x" would be a path traversal.
func ValidHash(h string) bool {
	if len(h) != sha256.Size*2 {
		return false
	}
	for i := 0; i < len(h); i++ {
		c := h[i]
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

func (s *Store) path(hash string) (string, error) {
	if !ValidHash(hash) {
		return "", fmt.Errorf("invalid blob hash %q", hash)
	}
	return filepath.Join(s.blobDir, hash[:2], hash), nil
}

// Has reports whether a blob with the given hash exists.
func (s *Store) Has(hash string) (bool, error) {
	p, err := s.path(hash)
	if err != nil {
		return false, err
	}
	_, err = os.Lstat(p)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

// Put streams r into the store and returns its reference. Writing goes to a
// temporary file that is hashed as it is written, fsynced, then hard-linked
// into place. A crash at any point leaves at most a stray temporary file,
// never a partial blob under a valid name.
func (s *Store) Put(r io.Reader) (ref Ref, err error) {
	tmp, err := os.CreateTemp(s.tmpDir, "blob-*")
	if err != nil {
		return Ref{}, fmt.Errorf("create temp blob: %w", err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName) // the blob is reachable via its link on success

	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(tmp, h), r)
	if err != nil {
		tmp.Close()
		return Ref{}, fmt.Errorf("write blob: %w", err)
	}
	if err := tmp.Chmod(0o400); err != nil {
		tmp.Close()
		return Ref{}, err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return Ref{}, fmt.Errorf("sync blob: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return Ref{}, err
	}

	ref = Ref{Hash: hex.EncodeToString(h.Sum(nil)), Size: n}
	dst, _ := s.path(ref.Hash)
	shard := filepath.Dir(dst)
	if err := os.MkdirAll(shard, 0o700); err != nil {
		return Ref{}, err
	}
	switch err := os.Link(tmpName, dst); {
	case err == nil:
		ref.New = true
		if err := syncDir(shard); err != nil {
			return Ref{}, err
		}
	case errors.Is(err, fs.ErrExist):
		// Same content already stored (possibly by a concurrent writer).
	default:
		return Ref{}, fmt.Errorf("link blob: %w", err)
	}
	return ref, nil
}

// Size returns the stored size of a blob.
func (s *Store) Size(hash string) (int64, error) {
	p, err := s.path(hash)
	if err != nil {
		return 0, err
	}
	fi, err := os.Stat(p)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, fmt.Errorf("%w: %s", ErrNotFound, hash)
	}
	if err != nil {
		return 0, err
	}
	return fi.Size(), nil
}

// Open returns a reader for the blob. It does not verify the content; use
// Verify, or hash while reading, when integrity matters.
func (s *Store) Open(hash string) (io.ReadCloser, error) {
	p, err := s.path(hash)
	if err != nil {
		return nil, err
	}
	f, err := os.Open(p)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("%w: %s", ErrNotFound, hash)
	}
	return f, err
}

// ReadAll reads a blob fully and verifies its hash. Use it for small blobs
// such as manifests.
func (s *Store) ReadAll(hash string) ([]byte, error) {
	rc, err := s.Open(hash)
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	data, err := io.ReadAll(rc)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(data)
	if hex.EncodeToString(sum[:]) != hash {
		return nil, fmt.Errorf("%w: %s", ErrCorrupt, hash)
	}
	return data, nil
}

// Verify re-hashes a blob and returns ErrNotFound or ErrCorrupt on failure.
func (s *Store) Verify(hash string) error {
	rc, err := s.Open(hash)
	if err != nil {
		return err
	}
	defer rc.Close()
	h := sha256.New()
	if _, err := io.Copy(h, rc); err != nil {
		return err
	}
	if hex.EncodeToString(h.Sum(nil)) != hash {
		return fmt.Errorf("%w: %s", ErrCorrupt, hash)
	}
	return nil
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}
