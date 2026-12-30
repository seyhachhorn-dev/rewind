// Package snapshot creates, loads, and verifies workspace snapshots by
// coordinating the providers, the blob store, and the metadata index.
package snapshot

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"regexp"
	"slices"
	"time"

	"github.com/seyhachhorn-dev/rewind/internal/config"
	"github.com/seyhachhorn-dev/rewind/internal/lock"
	"github.com/seyhachhorn-dev/rewind/internal/manifest"
	"github.com/seyhachhorn-dev/rewind/internal/pathmatch"
	"github.com/seyhachhorn-dev/rewind/internal/provider"
	"github.com/seyhachhorn-dev/rewind/internal/provider/filesystem"
	"github.com/seyhachhorn-dev/rewind/internal/provider/git"
	"github.com/seyhachhorn-dev/rewind/internal/storage/blob"
	"github.com/seyhachhorn-dev/rewind/internal/storage/metadata"
)

// Engine performs snapshot operations.
type Engine struct {
	DB      *metadata.DB
	Blobs   *blob.Store
	LockDir string // directory for per-workspace lock files
	Version string // recorded in manifests
	Logger  *slog.Logger
	Now     func() time.Time // injectable for tests; defaults to time.Now
	// Providers capture service state (e.g. Docker Compose) alongside files.
	Providers []provider.Provider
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
	NewBytes int64 // bytes newly added to the blob store by file capture
	// ProviderBytes is the size of blobs stored by providers (e.g. dumps).
	ProviderBytes int64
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
	return e.save(ctx, ws, cfg, name, metadata.KindUser, nil)
}

// SaveRecovery creates a recovery snapshot before a destructive operation.
// mustInclude lists paths that must be captured even if current rules
// would skip them (e.g. a file restore will overwrite that is now
// excluded). The caller must hold the workspace lock.
func (e *Engine) SaveRecovery(ctx context.Context, ws metadata.Workspace, cfg config.Project, mustInclude []string) (SaveResult, error) {
	base := "recovery-" + e.now().Local().Format("20060102-150405")
	name := base
	for i := 2; ; i++ {
		taken, err := e.DB.NameExists(ctx, ws.ID, name)
		if err != nil {
			return SaveResult{}, err
		}
		if !taken {
			break
		}
		name = fmt.Sprintf("%s-%d", base, i)
	}
	return e.save(ctx, ws, cfg, name, metadata.KindRecovery, mustInclude)
}

func (e *Engine) now() time.Time {
	if e.Now != nil {
		return e.Now()
	}
	return time.Now()
}

// Rules returns the capture rules for the workspace: its configuration plus
// Git's ignore rules when it is in a repository. The returned repo is nil
// outside Git; warnings describe degraded behavior.
func Rules(ctx context.Context, root string, cfg config.Project) (filesystem.Rules, *git.Repo, []string, error) {
	rules, err := filesystem.CompileRules(cfg.Snapshot)
	if err != nil {
		return rules, nil, nil, err
	}
	var warnings []string
	repo, err := git.Open(ctx, root)
	switch {
	case errors.Is(err, git.ErrNotRepo):
		return rules, nil, nil, nil
	case err != nil:
		return rules, nil, []string{"Git state not available: " + err.Error()}, nil
	}
	ignored, err := repo.Ignored(ctx)
	if err != nil {
		warnings = append(warnings, "could not read .gitignore rules; ignored files may be included: "+err.Error())
	}
	rules.Ignored = ignored
	return rules, repo, warnings, nil
}

func (e *Engine) save(ctx context.Context, ws metadata.Workspace, cfg config.Project, name, kind string, mustInclude []string) (SaveResult, error) {
	m := &manifest.Manifest{
		Format:    manifest.Format,
		ID:        metadata.NewID(),
		Name:      name,
		Workspace: ws.Root,
		CreatedAt: e.now().UTC(),
		Tool:      e.Version,
		Status:    manifest.StatusComplete,
		Files:     []manifest.File{},
	}
	var newBytes, providerBytes int64
	partial := func(warning string) {
		m.Status = manifest.StatusPartial
		if warning != "" {
			m.Warnings = append(m.Warnings, warning)
		}
	}

	if len(mustInclude) > 0 {
		cfg.Snapshot.Include = slices.Clone(cfg.Snapshot.Include)
		for _, p := range mustInclude {
			cfg.Snapshot.Include = append(cfg.Snapshot.Include, pathmatch.Literal(p))
		}
	}
	rules, repo, warnings, err := Rules(ctx, ws.Root, cfg)
	if err != nil {
		return SaveResult{}, err
	}
	for _, w := range warnings {
		partial(w)
	}
	if repo != nil {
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

	// Service providers. Their failures are reported as warnings but do not
	// mark the snapshot partial: files and Git, the core of the snapshot,
	// were captured fully.
	penv := provider.Env{Root: ws.Root, Logger: e.Logger, Blobs: e.Blobs}
	for _, p := range e.Providers {
		ok, err := p.Detect(ctx, penv)
		if err != nil {
			m.Warnings = append(m.Warnings, fmt.Sprintf("%s: detection failed: %v", p.Name(), err))
			continue
		}
		if !ok {
			continue
		}
		c, err := p.Capture(ctx, penv)
		for _, w := range c.Warnings {
			m.Warnings = append(m.Warnings, p.Name()+": "+w)
		}
		if err != nil {
			m.Warnings = append(m.Warnings, fmt.Sprintf("%s: state not captured: %v", p.Name(), err))
			continue
		}
		if m.Providers == nil {
			m.Providers = map[string]json.RawMessage{}
		}
		m.Providers[p.Name()] = c.State
		if len(c.Blobs) > 0 {
			if m.ProviderBlobs == nil {
				m.ProviderBlobs = map[string][]string{}
			}
			m.ProviderBlobs[p.Name()] = c.Blobs
			for _, h := range c.Blobs {
				if ok, _ := e.Blobs.Has(h); ok {
					if size, err := e.Blobs.Size(h); err == nil {
						providerBytes += size
					}
				}
			}
		}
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
		Kind:         kind,
	}
	if m.Git != nil {
		snap.GitHead, snap.GitBranch = m.Git.Head, m.Git.Branch
	}
	if err := e.DB.CreateSnapshot(ctx, snap, append(m.Blobs(), mref.Hash)); err != nil {
		return SaveResult{}, err
	}
	e.Logger.Info("snapshot saved", "id", snap.ID, "name", snap.Name, "files", snap.FileCount, "status", snap.Status)
	return SaveResult{Snapshot: snap, Manifest: m, NewBytes: newBytes, ProviderBytes: providerBytes}, nil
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
