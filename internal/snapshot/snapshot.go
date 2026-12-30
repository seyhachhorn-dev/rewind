// Package snapshot creates, loads, and verifies workspace snapshots by
// coordinating the providers, the blob store, and the metadata index.
package snapshot

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"regexp"
	"time"

	"github.com/seyachhorn-dev/rewind/internal/config"
	"github.com/seyachhorn-dev/rewind/internal/lock"
	"github.com/seyachhorn-dev/rewind/internal/manifest"
	"github.com/seyachhorn-dev/rewind/internal/pathmatch"
	"github.com/seyachhorn-dev/rewind/internal/provider/filesystem"
	"github.com/seyachhorn-dev/rewind/internal/provider/git"
	"github.com/seyachhorn-dev/rewind/internal/storage/blob"
	"github.com/seyachhorn-dev/rewind/internal/storage/metadata"
)

// Engine performs snapshot operations.
type Engine struct {
	DB      *metadata.DB
	Blobs   *blob.Store
	LockDir string // directory for per-workspace lock files
	Version string // recorded in manifests
	Logger  *slog.Logger
	Now     func() time.Time // injectable for tests; defaults to time.Now
}

var nameRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,99}$`)

// ValidateName checks a snapshot name. Names are restricted so they are
// safe to type unquoted in a shell and cannot be mistaken for flags.
func ValidateName(name string) error {
	if !nameRE.MatchString(name) {
		return fmt.Errorf("invalid snapshot name %q: use 1-100 letters, digits, '.', '_' or '-', starting with a letter or digit", name)
	}
	return nil
}

// Lock acquires the workspace's exclusive lock.
func (e *Engine) Lock(ws metadata.Workspace) (*lock.Lock, error) {
	return lock.Acquire(filepath.Join(e.LockDir, ws.ID+".lock"))
}

// SaveResult reports what Save did.
type SaveResult struct {
	Snapshot metadata.Snapshot
	Manifest *manifest.Manifest
	NewBytes int64 // bytes newly added to the blob store
}

// Save captures the workspace and records it as a new snapshot.
//
// Ordering makes saves crash-safe: content blobs are written first, then the
// manifest blob, and finally the index row in a single transaction. A crash
// before the commit leaves only unreferenced blobs (reclaimed by garbage
// collection), never a snapshot that points at missing content.
//
// Capture is sequential, not atomic: files modified during a save are
// detected and reported, and the snapshot is marked partial.
func (e *Engine) Save(ctx context.Context, ws metadata.Workspace, cfg config.Project, name string) (SaveResult, error) {
	if err := ValidateName(name); err != nil {
		return SaveResult{}, err
	}
	l, err := e.Lock(ws)
	if err != nil {
		return SaveResult{}, err
	}
	defer l.Release()

	// Fail before the expensive capture, not after.
	if taken, err := e.DB.NameExists(ctx, ws.ID, name); err != nil {
		return SaveResult{}, err
	} else if taken {
		return SaveResult{}, fmt.Errorf("%q: %w", name, metadata.ErrNameTaken)
	}

	now := time.Now
	if e.Now != nil {
		now = e.Now
	}
	m := &manifest.Manifest{
		Format:    manifest.Format,
		ID:        metadata.NewID(),
		Name:      name,
		Workspace: ws.Root,
		CreatedAt: now().UTC(),
		Tool:      e.Version,
		Status:    manifest.StatusComplete,
		Files:     []manifest.File{},
	}
	var newBytes int64
	partial := func(warning string) {
		m.Status = manifest.StatusPartial
		if warning != "" {
			m.Warnings = append(m.Warnings, warning)
		}
	}

	rules, err := compileRules(cfg)
	if err != nil {
		return SaveResult{}, err
	}

	repo, err := git.Open(ctx, ws.Root)
	switch {
	case errors.Is(err, git.ErrNotRepo):
		repo = nil
	case err != nil:
		partial("Git state not captured: " + err.Error())
		repo = nil
	}
	if repo != nil {
		ignored, err := repo.Ignored(ctx)
		if err != nil {
			partial("could not read .gitignore rules; ignored files may be captured: " + err.Error())
		}
		rules.Ignored = ignored

		g, warnings, err := repo.Capture(ctx, e.Blobs)
		if err != nil {
			partial("Git state not captured: " + err.Error())
		} else {
			m.Git = g
			for _, w := range warnings {
				partial(w)
			}
		}
	}

	e.Logger.Debug("scanning workspace", "root", ws.Root)
	scan, err := filesystem.Scan(ctx, ws.Root, rules)
	if err != nil {
		return SaveResult{}, fmt.Errorf("scan workspace: %w", err)
	}
	m.Skipped = append(m.Skipped, scan.Skipped...)
	if scan.Incomplete {
		partial("some paths could not be read; see skipped entries")
	}

	e.Logger.Debug("storing files", "candidates", len(scan.Candidates))
	stored, err := filesystem.Store(ctx, ws.Root, scan.Candidates, e.Blobs)
	if err != nil {
		return SaveResult{}, fmt.Errorf("store files: %w", err)
	}
	m.Files = append(m.Files, stored.Files...)
	m.Skipped = append(m.Skipped, stored.Skipped...)
	newBytes += stored.NewBytes
	for _, w := range stored.Warnings {
		partial(w)
	}
	if stored.Incomplete && len(stored.Warnings) == 0 {
		partial("some files could not be read; see skipped entries")
	}

	m.Sort()
	data, err := manifest.Encode(m)
	if err != nil {
		return SaveResult{}, fmt.Errorf("build manifest: %w", err)
	}
	mref, err := e.Blobs.Put(bytes.NewReader(data))
	if err != nil {
		return SaveResult{}, fmt.Errorf("store manifest: %w", err)
	}

	snap := metadata.Snapshot{
		ID:           m.ID,
		WorkspaceID:  ws.ID,
		Name:         m.Name,
		CreatedAt:    m.CreatedAt,
		Status:       m.Status,
		ManifestHash: mref.Hash,
		FileCount:    len(m.Files),
		TotalBytes:   m.TotalBytes(),
	}
	if m.Git != nil {
		snap.GitHead, snap.GitBranch = m.Git.Head, m.Git.Branch
	}
	if err := e.DB.CreateSnapshot(ctx, snap, append(m.Blobs(), mref.Hash)); err != nil {
		return SaveResult{}, err
	}
	e.Logger.Info("snapshot saved", "id", snap.ID, "name", snap.Name, "files", snap.FileCount, "status", snap.Status)
	return SaveResult{Snapshot: snap, Manifest: m, NewBytes: newBytes}, nil
}

func compileRules(cfg config.Project) (filesystem.Rules, error) {
	var r filesystem.Rules
	var err error
	if r.Exclude, err = pathmatch.Compile(cfg.Snapshot.Exclude); err != nil {
		return r, err
	}
	if r.Sensitive, err = pathmatch.Compile(cfg.Snapshot.Sensitive); err != nil {
		return r, err
	}
	if r.Include, err = pathmatch.Compile(cfg.Snapshot.Include); err != nil {
		return r, err
	}
	r.MaxFileSize = cfg.Snapshot.MaxFileSizeMB << 20
	return r, nil
}

// Load reads and validates a snapshot's manifest. The manifest blob's hash
// is verified on read, so a tampered or corrupted manifest is rejected.
func (e *Engine) Load(snap metadata.Snapshot) (*manifest.Manifest, error) {
	data, err := e.Blobs.ReadAll(snap.ManifestHash)
	if err != nil {
		return nil, fmt.Errorf("read manifest of %s: %w", snap.Name, err)
	}
	m, err := manifest.Decode(data)
	if err != nil {
		return nil, fmt.Errorf("manifest of %s: %w", snap.Name, err)
	}
	if m.ID != snap.ID {
		return nil, fmt.Errorf("manifest of %s belongs to snapshot %s", snap.Name, m.ID)
	}
	return m, nil
}

// Problem is an integrity failure found by Verify.
type Problem struct {
	Hash string
	Err  error
}

// Verify re-hashes every blob the manifest references.
func (e *Engine) Verify(ctx context.Context, m *manifest.Manifest) ([]Problem, error) {
	var problems []Problem
	for _, h := range m.Blobs() {
		if err := ctx.Err(); err != nil {
			return problems, err
		}
		if err := e.Blobs.Verify(h); err != nil {
			problems = append(problems, Problem{Hash: h, Err: err})
		}
	}
	return problems, nil
}
