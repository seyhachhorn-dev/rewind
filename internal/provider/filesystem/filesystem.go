// Package filesystem captures workspace files.
//
// Capture happens in two steps so that later phases can reuse them:
//
//	Scan   walks the tree and decides what to capture (no content read)
//	Store  hashes and stores content in the blob store
//
// `rewind diff` will use Scan plus hashing without storing anything.
package filesystem

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/seyhachhorn-dev/rewind/internal/config"
	"github.com/seyhachhorn-dev/rewind/internal/manifest"
	"github.com/seyhachhorn-dev/rewind/internal/pathmatch"
	"github.com/seyhachhorn-dev/rewind/internal/storage/blob"
)

// TempPrefix names temporary files that restore creates next to their
// targets. If a crash leaves one behind, scans ignore it.
const TempPrefix = ".rewind-tmp-"

// Rules decide which paths are captured.
//
// A file is captured if it matches Include, or if it matches none of
// Exclude, Sensitive, or Ignored and is within MaxFileSize. A directory that
// is excluded or ignored is not descended into, unless an anchored Include
// pattern could match something inside it.
type Rules struct {
	Exclude   *pathmatch.Set
	Sensitive *pathmatch.Set
	Include   *pathmatch.Set
	// MaxFileSize in bytes; 0 means unlimited.
	MaxFileSize int64
	// Ignored reports paths ignored by the VCS (e.g. .gitignore). May be nil.
	Ignored func(rel string, isDir bool) bool
}

// Candidate is a path chosen for capture, before its content is read.
type Candidate struct {
	manifest.File
	// sizeAtScan is used to detect files modified during capture.
	sizeAtScan int64
}

// ScanResult is the output of Scan.
type ScanResult struct {
	Candidates []Candidate
	Skipped    []manifest.Skipped
	// Incomplete is true if some paths could not be examined.
	Incomplete bool
}

// Scan walks root and applies rules. It never follows symbolic links and
// never descends into .git directories.
func Scan(ctx context.Context, root string, rules Rules) (ScanResult, error) {
	var res ScanResult
	// excludedDirs tracks directories that are excluded but still walked
	// because an include pattern might match inside them.
	excludedDirs := map[string]bool{}

	err := filepath.WalkDir(root, func(abs string, d fs.DirEntry, walkErr error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		relOS, err := filepath.Rel(root, abs)
		if err != nil {
			return err
		}
		rel := filepath.ToSlash(relOS)
		if walkErr != nil {
			if rel == "." {
				return walkErr
			}
			res.Skipped = append(res.Skipped, manifest.Skipped{Path: rel, Reason: manifest.SkipUnreadable, Detail: errDetail(walkErr)})
			res.Incomplete = true
			if d != nil && d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if rel == "." {
			return nil
		}
		parentExcluded := excludedDirs[path.Dir(rel)]
		included := rules.Include.Match(rel, d.IsDir())

		if d.IsDir() {
			// Git internals are captured by the Git provider, never as files.
			// Rewind's own settings (.rewind/) are not workspace state:
			// restoring them would change the rules that govern restore.
			if d.Name() == ".git" || rel == config.DirName {
				return fs.SkipDir
			}
			if included {
				return nil
			}
			if rules.Sensitive.Match(rel, true) && !parentExcluded {
				res.Skipped = append(res.Skipped, manifest.Skipped{Path: rel + "/", Reason: manifest.SkipSensitive})
				return fs.SkipDir
			}
			excluded := parentExcluded || rules.Exclude.Match(rel, true) || ignored(rules, rel, true)
			if !excluded {
				return nil
			}
			if rules.Include.CouldMatchBelow(rel) {
				excludedDirs[rel] = true
				return nil
			}
			return fs.SkipDir
		}

		// .git can also be a file (worktrees, submodules).
		if d.Name() == ".git" || strings.HasPrefix(d.Name(), TempPrefix) {
			return nil
		}
		sensitive := rules.Sensitive.Match(rel, false)
		if !included {
			if parentExcluded || rules.Exclude.Match(rel, false) {
				return nil
			}
			if sensitive {
				res.Skipped = append(res.Skipped, manifest.Skipped{Path: rel, Reason: manifest.SkipSensitive})
				return nil
			}
			if ignored(rules, rel, false) {
				return nil
			}
		}

		info, err := d.Info() // lstat semantics: does not follow symlinks
		if err != nil {
			res.Skipped = append(res.Skipped, manifest.Skipped{Path: rel, Reason: manifest.SkipUnreadable, Detail: errDetail(err)})
			res.Incomplete = true
			return nil
		}
		f := manifest.File{
			Path:      rel,
			Mode:      info.Mode().Perm(),
			ModTime:   info.ModTime().UTC(),
			Sensitive: sensitive,
		}
		switch {
		case info.Mode().IsRegular():
			if !included && rules.MaxFileSize > 0 && info.Size() > rules.MaxFileSize {
				res.Skipped = append(res.Skipped, manifest.Skipped{
					Path: rel, Reason: manifest.SkipTooLarge,
					Detail: fmt.Sprintf("%d bytes", info.Size()),
				})
				return nil
			}
			f.Type = manifest.TypeFile
			f.Size = info.Size()
		case info.Mode()&fs.ModeSymlink != 0:
			target, err := os.Readlink(abs)
			if err != nil {
				res.Skipped = append(res.Skipped, manifest.Skipped{Path: rel, Reason: manifest.SkipUnreadable, Detail: errDetail(err)})
				res.Incomplete = true
				return nil
			}
			f.Type = manifest.TypeSymlink
			f.Target = target
			f.Size = int64(len(target))
		default:
			res.Skipped = append(res.Skipped, manifest.Skipped{Path: rel, Reason: manifest.SkipSpecial, Detail: info.Mode().Type().String()})
			return nil
		}
		res.Candidates = append(res.Candidates, Candidate{File: f, sizeAtScan: f.Size})
		return nil
	})
	return res, err
}

func ignored(r Rules, rel string, isDir bool) bool {
	return r.Ignored != nil && r.Ignored(rel, isDir)
}

// StoreResult is the output of Store.
type StoreResult struct {
	Files    []manifest.File
	Skipped  []manifest.Skipped
	Warnings []string
	NewBytes int64 // bytes newly written to the blob store (after dedup)
	// Incomplete is true if some candidates could not be captured faithfully.
	Incomplete bool
}

// Store reads each candidate's content into the blob store.
//
// Each file is hashed first; content is copied only if the store lacks that
// hash, so unchanged files cost one read and no writes. Files are opened
// through an os.Root, which refuses to follow symlinks out of the workspace
// even if a file is swapped for a symlink after Scan.
func Store(ctx context.Context, root string, cands []Candidate, store *blob.Store) (StoreResult, error) {
	var res StoreResult
	r, err := os.OpenRoot(root)
	if err != nil {
		return res, err
	}
	defer r.Close()

	for _, c := range cands {
		if err := ctx.Err(); err != nil {
			return res, err
		}
		f := c.File
		if f.Type == manifest.TypeSymlink {
			res.Files = append(res.Files, f)
			continue
		}
		ref, changed, err := storeFile(r, f.Path, store)
		if err != nil {
			res.Skipped = append(res.Skipped, manifest.Skipped{Path: f.Path, Reason: manifest.SkipUnreadable, Detail: errDetail(err)})
			res.Incomplete = true
			continue
		}
		if changed || ref.Size != c.sizeAtScan {
			res.Warnings = append(res.Warnings, fmt.Sprintf("%s changed while it was being captured; the stored copy may not match any single moment", f.Path))
			res.Incomplete = true
		}
		f.Hash, f.Size = ref.Hash, ref.Size
		if ref.New {
			res.NewBytes += ref.Size
		}
		res.Files = append(res.Files, f)
	}
	return res, nil
}

func storeFile(r *os.Root, rel string, store *blob.Store) (ref blob.Ref, changed bool, err error) {
	name := filepath.FromSlash(rel)
	hash, size, err := hashFile(r, name)
	if err != nil {
		return blob.Ref{}, false, err
	}
	ok, err := store.Has(hash)
	if err != nil {
		return blob.Ref{}, false, err
	}
	if ok {
		return blob.Ref{Hash: hash, Size: size}, false, nil
	}

	fh, err := openRegular(r, name)
	if err != nil {
		return blob.Ref{}, false, err
	}
	defer fh.Close()
	ref, err = store.Put(fh)
	if err != nil {
		return blob.Ref{}, false, err
	}
	// The stored blob is self-consistent either way; a mismatch only means
	// the file changed between the two reads.
	return ref, ref.Hash != hash, nil
}

func hashFile(r *os.Root, name string) (string, int64, error) {
	fh, err := openRegular(r, name)
	if err != nil {
		return "", 0, err
	}
	defer fh.Close()
	h := sha256.New()
	n, err := io.Copy(h, fh)
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

var errNotRegular = errors.New("no longer a regular file")

// openRegular opens name for reading and confirms it is a regular file.
// O_NONBLOCK prevents a FIFO swapped in after Scan from blocking forever
// on open; it has no effect on regular files.
func openRegular(r *os.Root, name string) (*os.File, error) {
	fh, err := r.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	fi, err := fh.Stat()
	if err != nil {
		fh.Close()
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		fh.Close()
		return nil, errNotRegular
	}
	return fh, nil
}

// errDetail returns the underlying error text without the absolute path
// that os errors embed, keeping manifests independent of the machine.
func errDetail(err error) string {
	var pe *fs.PathError
	if errors.As(err, &pe) {
		return pe.Op + ": " + pe.Err.Error()
	}
	return err.Error()
}

// Entry types reported by Inspect that never appear in manifests.
const (
	TypeDir   manifest.FileType = "dir"
	TypeOther manifest.FileType = "other"
)

// Inspect describes the entry at rel without following a final symlink.
// Regular files are hashed. It returns an error satisfying
// errors.Is(err, fs.ErrNotExist) if nothing exists there.
func Inspect(r *os.Root, rel string) (*manifest.File, error) {
	name := filepath.FromSlash(rel)
	info, err := r.Lstat(name)
	if err != nil {
		return nil, err
	}
	f := &manifest.File{Path: rel, Mode: info.Mode().Perm(), ModTime: info.ModTime().UTC()}
	switch {
	case info.Mode().IsRegular():
		f.Type = manifest.TypeFile
		if f.Hash, f.Size, err = hashFile(r, name); err != nil {
			return nil, err
		}
	case info.Mode()&fs.ModeSymlink != 0:
		f.Type = manifest.TypeSymlink
		if f.Target, err = r.Readlink(name); err != nil {
			return nil, err
		}
		f.Size = int64(len(f.Target))
	case info.IsDir():
		f.Type = TypeDir
	default:
		f.Type = TypeOther
	}
	return f, nil
}

// Hash computes content hashes for candidates without storing anything.
// Used by diff to describe the current workspace.
func Hash(ctx context.Context, root string, cands []Candidate) ([]manifest.File, []manifest.Skipped, error) {
	r, err := os.OpenRoot(root)
	if err != nil {
		return nil, nil, err
	}
	defer r.Close()
	var files []manifest.File
	var skipped []manifest.Skipped
	for _, c := range cands {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		f := c.File
		if f.Type == manifest.TypeFile {
			hash, size, err := hashFile(r, filepath.FromSlash(f.Path))
			if err != nil {
				skipped = append(skipped, manifest.Skipped{Path: f.Path, Reason: manifest.SkipUnreadable, Detail: errDetail(err)})
				continue
			}
			f.Hash, f.Size = hash, size
		}
		files = append(files, f)
	}
	return files, skipped, nil
}

// CaseInsensitive reports whether the filesystem holding the workspace at
// root treats names that differ only in letter case as the same file, as
// macOS (APFS, HFS+) and Windows do by default. It compares the workspace's
// .rewind directory with .REWIND, so it needs no writes.
func CaseInsensitive(root string) bool {
	a, err := os.Stat(filepath.Join(root, config.DirName))
	if err != nil {
		return false
	}
	b, err := os.Stat(filepath.Join(root, strings.ToUpper(config.DirName)))
	return err == nil && os.SameFile(a, b)
}

// CompileRules builds Rules from configuration. Ignored is left nil; set it
// from the VCS if the workspace has one.
func CompileRules(cfg config.Snapshot) (Rules, error) {
	var r Rules
	var err error
	if r.Exclude, err = pathmatch.Compile(cfg.Exclude); err != nil {
		return r, err
	}
	if r.Sensitive, err = pathmatch.Compile(cfg.Sensitive); err != nil {
		return r, err
	}
	if r.Include, err = pathmatch.Compile(cfg.Include); err != nil {
		return r, err
	}
	r.MaxFileSize = cfg.MaxFileSizeMB << 20
	return r, nil
}
