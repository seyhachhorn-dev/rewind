// Package manifest defines the snapshot manifest: a JSON document, stored
// as a blob, that records everything a snapshot captured.
//
// The manifest is the source of truth for a snapshot. The SQLite index can
// be rebuilt from manifests; manifests cannot be rebuilt from the index.
// Manifests are validated on write and on read, because restore will trust
// the paths and hashes they contain.
package manifest

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/seyhachhorn-dev/rewind/internal/storage/blob"
)

// Format is the manifest format version this binary writes. Readers accept
// any version up to Format and reject newer ones.
const Format = 1

// Snapshot statuses.
const (
	StatusComplete = "complete"
	// StatusPartial means some content could not be captured faithfully
	// (unreadable files, files changing during capture, Git errors). The
	// snapshot is still usable; its Warnings say what is missing.
	StatusPartial = "partial"
)

// Manifest describes one snapshot.
type Manifest struct {
	Format    int       `json:"format"`
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	Workspace string    `json:"workspace"` // canonical root at capture time
	CreatedAt time.Time `json:"created_at"`
	Tool      string    `json:"tool"` // rewind version that wrote it
	Status    string    `json:"status"`
	Files     []File    `json:"files"`
	Skipped   []Skipped `json:"skipped,omitempty"`
	Git       *Git      `json:"git,omitempty"`
	// Providers holds each service provider's captured state, keyed by
	// provider name (e.g. "docker"). Readers ignore providers they do not
	// know, so adding providers does not change the manifest format.
	Providers map[string]json.RawMessage `json:"providers,omitempty"`
	// ProviderBlobs lists, per provider, the blobs its state references
	// (e.g. database dumps), so they are verified and never collected.
	ProviderBlobs map[string][]string `json:"provider_blobs,omitempty"`
	Warnings      []string            `json:"warnings,omitempty"`
}

// FileType distinguishes captured entry kinds.
type FileType string

const (
	TypeFile    FileType = "file"
	TypeSymlink FileType = "symlink"
)

// File is one captured filesystem entry. Directories are implied by paths.
type File struct {
	Path    string      `json:"path"` // slash-separated, relative to the workspace root
	Type    FileType    `json:"type"`
	Mode    fs.FileMode `json:"mode"` // permission bits only
	Size    int64       `json:"size"`
	Hash    string      `json:"hash,omitempty"`   // regular files: SHA-256 of content
	Target  string      `json:"target,omitempty"` // symlinks: link target, never followed
	ModTime time.Time   `json:"mtime"`
	// Sensitive marks files matching snapshot.sensitive that were captured
	// only because snapshot.include opted them in.
	Sensitive bool `json:"sensitive,omitempty"`
}

// Skip reasons.
const (
	SkipSensitive  = "sensitive"
	SkipTooLarge   = "too_large"
	SkipSpecial    = "special" // sockets, FIFOs, devices
	SkipUnreadable = "unreadable"
)

// Skipped records a path that was deliberately or necessarily not captured.
// Only the path is recorded, never content.
type Skipped struct {
	Path   string `json:"path"`
	Reason string `json:"reason"`
	Detail string `json:"detail,omitempty"`
}

// Git records repository state at capture time.
type Git struct {
	RepoRoot string `json:"repo_root"`
	// Prefix is the workspace's path inside the repository ("" at the top level).
	Prefix   string      `json:"prefix,omitempty"`
	Head     string      `json:"head,omitempty"`   // empty before the first commit
	Branch   string      `json:"branch,omitempty"` // empty when detached
	Upstream string      `json:"upstream,omitempty"`
	Ahead    int         `json:"ahead,omitempty"`
	Behind   int         `json:"behind,omitempty"`
	Changes  []GitChange `json:"changes,omitempty"`
}

// GitChange is one entry from `git status`: a path whose index or work tree
// differs from HEAD. Untracked files are captured by the filesystem scan.
type GitChange struct {
	Path string `json:"path"` // relative to the workspace root
	// OrigRepoPath is the rename/copy source, relative to the repository
	// root (it may lie outside the workspace).
	OrigRepoPath string `json:"orig_repo_path,omitempty"`
	Staged       string `json:"staged"`   // index vs HEAD: one of ".MTADRCU"
	Unstaged     string `json:"unstaged"` // work tree vs index
	Conflict     bool   `json:"conflict,omitempty"`
	Submodule    bool   `json:"submodule,omitempty"`
	// IndexMode and IndexHash describe the staged content, so that staged
	// and unstaged changes can be told apart and restored separately.
	IndexMode uint32 `json:"index_mode,omitempty"`
	IndexHash string `json:"index_hash,omitempty"`
}

// Sort puts all lists into canonical order so that encoding is
// deterministic.
func (m *Manifest) Sort() {
	slices.SortFunc(m.Files, func(a, b File) int { return strings.Compare(a.Path, b.Path) })
	slices.SortFunc(m.Skipped, func(a, b Skipped) int { return strings.Compare(a.Path, b.Path) })
	if m.Git != nil {
		slices.SortFunc(m.Git.Changes, func(a, b GitChange) int { return strings.Compare(a.Path, b.Path) })
	}
}

// TotalBytes is the sum of captured regular file sizes.
func (m *Manifest) TotalBytes() int64 {
	var n int64
	for _, f := range m.Files {
		n += f.Size
	}
	return n
}

// Blobs returns every blob hash the manifest references, deduplicated.
func (m *Manifest) Blobs() []string {
	seen := map[string]bool{}
	var out []string
	add := func(h string) {
		if h != "" && !seen[h] {
			seen[h] = true
			out = append(out, h)
		}
	}
	for _, f := range m.Files {
		add(f.Hash)
	}
	if m.Git != nil {
		for _, c := range m.Git.Changes {
			add(c.IndexHash)
		}
	}
	for _, hashes := range m.ProviderBlobs {
		for _, h := range hashes {
			add(h)
		}
	}
	slices.Sort(out)
	return out
}

// Encode validates and serializes m.
func Encode(m *Manifest) ([]byte, error) {
	if err := m.Validate(); err != nil {
		return nil, err
	}
	return json.Marshal(m)
}

// Decode parses and validates a manifest.
func Decode(data []byte) (*Manifest, error) {
	var m Manifest
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, fmt.Errorf("decode manifest: %w", err)
	}
	if err := m.Validate(); err != nil {
		return nil, err
	}
	return &m, nil
}

// Validate checks structural invariants that restore relies on.
func (m *Manifest) Validate() error {
	switch {
	case m.Format < 1:
		return fmt.Errorf("invalid manifest format %d", m.Format)
	case m.Format > Format:
		return fmt.Errorf("manifest format %d is newer than this rewind supports (%d); upgrade rewind", m.Format, Format)
	case m.ID == "" || m.Name == "":
		return errors.New("manifest is missing id or name")
	case m.Status != StatusComplete && m.Status != StatusPartial:
		return fmt.Errorf("invalid manifest status %q", m.Status)
	}

	var prev string
	for i, f := range m.Files {
		if err := ValidPath(f.Path); err != nil {
			return fmt.Errorf("files[%d]: %w", i, err)
		}
		if i > 0 && f.Path <= prev {
			return fmt.Errorf("files[%d]: %q is duplicated or out of order", i, f.Path)
		}
		prev = f.Path
		if f.Mode&^fs.ModePerm != 0 {
			return fmt.Errorf("files[%d] %q: mode %v has non-permission bits", i, f.Path, f.Mode)
		}
		switch f.Type {
		case TypeFile:
			if !blob.ValidHash(f.Hash) {
				return fmt.Errorf("files[%d] %q: invalid hash", i, f.Path)
			}
			if f.Size < 0 {
				return fmt.Errorf("files[%d] %q: negative size", i, f.Path)
			}
		case TypeSymlink:
			if f.Target == "" || f.Hash != "" {
				return fmt.Errorf("files[%d] %q: invalid symlink entry", i, f.Path)
			}
		default:
			return fmt.Errorf("files[%d] %q: unknown type %q", i, f.Path, f.Type)
		}
	}
	for i, s := range m.Skipped {
		if err := ValidPath(strings.TrimSuffix(s.Path, "/")); err != nil {
			return fmt.Errorf("skipped[%d]: %w", i, err)
		}
	}
	for name, state := range m.Providers {
		if !providerNameRE.MatchString(name) {
			return fmt.Errorf("invalid provider name %q", name)
		}
		if !json.Valid(state) {
			return fmt.Errorf("provider %q: state is not valid JSON", name)
		}
	}
	for name, hashes := range m.ProviderBlobs {
		if _, ok := m.Providers[name]; !ok {
			return fmt.Errorf("provider_blobs for unknown provider %q", name)
		}
		for _, h := range hashes {
			if !blob.ValidHash(h) {
				return fmt.Errorf("provider %q: invalid blob hash", name)
			}
		}
	}
	if m.Git != nil {
		for i, c := range m.Git.Changes {
			if err := ValidPath(c.Path); err != nil {
				return fmt.Errorf("git.changes[%d]: %w", i, err)
			}
			if c.IndexHash != "" && !blob.ValidHash(c.IndexHash) {
				return fmt.Errorf("git.changes[%d] %q: invalid index hash", i, c.Path)
			}
		}
	}
	return nil
}

var providerNameRE = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,31}$`)

// ValidPath reports whether p is a clean, relative, slash-separated path
// that stays inside the workspace.
func ValidPath(p string) error {
	switch {
	case p == "" || p == ".":
		return errors.New("empty path")
	case strings.ContainsRune(p, 0):
		return fmt.Errorf("path %q contains NUL", p)
	case strings.HasPrefix(p, "/"):
		return fmt.Errorf("path %q is absolute", p)
	case path.Clean(p) != p:
		return fmt.Errorf("path %q is not clean", p)
	case p == ".." || strings.HasPrefix(p, "../"):
		return fmt.Errorf("path %q escapes the workspace", p)
	}
	return nil
}
