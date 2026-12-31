// Package diff compares a snapshot with the current workspace.
//
// Only paths and metadata are compared and reported, never file contents,
// so diff output cannot leak secret values.
package diff

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/seyhachhorn-dev/rewind/internal/config"
	"github.com/seyhachhorn-dev/rewind/internal/manifest"
	"github.com/seyhachhorn-dev/rewind/internal/provider/filesystem"
)

// Kind classifies a change, described from the snapshot to the present.
type Kind string

const (
	Created  Kind = "created"  // exists now, not in the snapshot
	Deleted  Kind = "deleted"  // in the snapshot, missing now
	Modified Kind = "modified" // content (or symlink target) differs
	Mode     Kind = "mode"     // only permission bits differ
	Type     Kind = "type"     // file vs symlink vs directory
)

// Change is one differing path. Snapshot is nil for Created; Current is nil
// for Deleted.
type Change struct {
	Path     string
	Kind     Kind
	Snapshot *manifest.File
	Current  *manifest.File
}

// Result is the outcome of Compare.
type Result struct {
	Changes []Change // sorted by path
	// NotComparable lists current paths that the snapshot skipped
	// (unreadable, sensitive, too large). Their snapshot state is unknown,
	// so they are neither "created" nor safe to delete on restore.
	NotComparable []string
	// Unreadable lists current paths that could not be read now.
	Unreadable []manifest.Skipped
}

// Compare diffs the workspace at root against m, using rules to decide
// which current paths are in scope.
func Compare(ctx context.Context, root string, rules filesystem.Rules, m *manifest.Manifest) (Result, error) {
	var res Result
	scan, err := filesystem.Scan(ctx, root, rules)
	if err != nil {
		return res, err
	}
	current, unreadable, err := filesystem.Hash(ctx, root, scan.Candidates)
	if err != nil {
		return res, err
	}
	res.Unreadable = unreadable
	for _, s := range scan.Skipped {
		if s.Reason == manifest.SkipUnreadable {
			res.Unreadable = append(res.Unreadable, s)
		}
	}

	r, err := os.OpenRoot(root)
	if err != nil {
		return res, err
	}
	defer r.Close()

	cur := make(map[string]*manifest.File, len(current))
	for i := range current {
		cur[current[i].Path] = &current[i]
	}
	snap := make(map[string]*manifest.File, len(m.Files))
	for i := range m.Files {
		// Snapshots made before .rewind/ was excluded may contain it.
		if strings.HasPrefix(m.Files[i].Path, config.DirName+"/") {
			continue
		}
		snap[m.Files[i].Path] = &m.Files[i]
	}
	unreadableNow := map[string]bool{}
	for _, s := range res.Unreadable {
		unreadableNow[s.Path] = true
	}

	for _, want := range snap {
		if err := ctx.Err(); err != nil {
			return res, err
		}
		have, ok := cur[want.Path]
		if !ok {
			if unreadableNow[want.Path] {
				continue // reported in Unreadable; state unknown
			}
			// Not in the scan: either gone, or out of scope under the
			// current rules. Look at the path directly, unless a parent is
			// no longer a real directory, in which case the path is gone.
			if parentReplaced(r, want.Path) {
				res.Changes = append(res.Changes, Change{Path: want.Path, Kind: Deleted, Snapshot: want})
				continue
			}
			have, err = filesystem.Inspect(r, want.Path)
			switch {
			case errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR):
				res.Changes = append(res.Changes, Change{Path: want.Path, Kind: Deleted, Snapshot: want})
				continue
			case err != nil:
				res.Unreadable = append(res.Unreadable, manifest.Skipped{Path: want.Path, Reason: manifest.SkipUnreadable, Detail: err.Error()})
				continue
			}
		}
		if k, differ := compareFiles(want, have); differ {
			res.Changes = append(res.Changes, Change{Path: want.Path, Kind: k, Snapshot: want, Current: have})
		}
	}

	skipped := skippedMatcher(m.Skipped)
	for p, have := range cur {
		if _, ok := snap[p]; ok {
			continue
		}
		if skipped(p) {
			res.NotComparable = append(res.NotComparable, p)
			continue
		}
		res.Changes = append(res.Changes, Change{Path: p, Kind: Created, Current: have})
	}

	slices.SortFunc(res.Changes, func(a, b Change) int { return strings.Compare(a.Path, b.Path) })
	slices.Sort(res.NotComparable)
	slices.SortFunc(res.Unreadable, func(a, b manifest.Skipped) int { return strings.Compare(a.Path, b.Path) })
	return res, nil
}

// parentReplaced reports whether any parent directory of rel is now a
// symlink or a non-directory. A symlinked parent must not be followed: the
// snapshot recorded a real directory there.
func parentReplaced(r *os.Root, rel string) bool {
	parts := strings.Split(path.Dir(rel), "/")
	if parts[0] == "." {
		return false
	}
	for i := range parts {
		info, err := r.Lstat(filepath.FromSlash(strings.Join(parts[:i+1], "/")))
		if err != nil {
			return false // missing (Inspect reports it) or unreadable
		}
		if !info.IsDir() {
			return true
		}
	}
	return false
}

func compareFiles(want, have *manifest.File) (Kind, bool) {
	switch {
	case want.Type != have.Type:
		return Type, true
	case want.Type == manifest.TypeFile && want.Hash != have.Hash:
		return Modified, true
	case want.Type == manifest.TypeSymlink && want.Target != have.Target:
		return Modified, true
	case want.Type == manifest.TypeFile && want.Mode != have.Mode:
		// Symlink permission bits are meaningless on Linux; ignore them.
		return Mode, true
	}
	return "", false
}

// skippedMatcher reports whether p was skipped by the snapshot, directly or
// via a skipped directory ("dir/").
func skippedMatcher(skipped []manifest.Skipped) func(string) bool {
	files := map[string]bool{}
	var dirs []string
	for _, s := range skipped {
		if d, ok := strings.CutSuffix(s.Path, "/"); ok {
			dirs = append(dirs, d)
		} else {
			files[s.Path] = true
		}
	}
	return func(p string) bool {
		if files[p] {
			return true
		}
		for d := path.Dir(p); d != "."; d = path.Dir(d) {
			if files[d] || slices.Contains(dirs, d) {
				return true
			}
		}
		return false
	}
}

// Category groups paths for the summary view.
type Category string

const (
	Source        Category = "Source code"
	Dependencies  Category = "Dependencies"
	Configuration Category = "Configuration"
	Docker        Category = "Docker"
)

// Categories lists categories in display order.
var Categories = []Category{Source, Dependencies, Configuration, Docker}

var dependencyFiles = map[string]bool{
	"go.mod": true, "go.sum": true, "go.work": true, "go.work.sum": true,
	"package.json": true, "package-lock.json": true, "npm-shrinkwrap.json": true,
	"yarn.lock": true, "pnpm-lock.yaml": true, "bun.lockb": true, "bun.lock": true,
	"pyproject.toml": true, "poetry.lock": true, "Pipfile": true, "Pipfile.lock": true,
	"uv.lock": true, "setup.py": true, "setup.cfg": true,
	"Cargo.toml": true, "Cargo.lock": true,
	"Gemfile": true, "Gemfile.lock": true,
	"composer.json": true, "composer.lock": true,
	"pom.xml": true, "build.gradle": true, "build.gradle.kts": true, "gradle.lockfile": true,
	"mix.exs": true, "mix.lock": true, "pubspec.yaml": true, "pubspec.lock": true,
}

// Classify assigns a path to a summary category.
func Classify(p string) Category {
	base := path.Base(p)
	lower := strings.ToLower(base)
	switch {
	case dependencyFiles[base], strings.HasPrefix(lower, "requirements") && strings.HasSuffix(lower, ".txt"):
		return Dependencies
	case strings.HasPrefix(lower, "dockerfile"), strings.HasSuffix(lower, ".dockerfile"), lower == ".dockerignore",
		(strings.HasPrefix(lower, "compose") || strings.HasPrefix(lower, "docker-compose")) &&
			(strings.HasSuffix(lower, ".yml") || strings.HasSuffix(lower, ".yaml")):
		return Docker
	case strings.HasPrefix(p, ".rewind/"), strings.HasPrefix(lower, ".env"),
		hasAnySuffix(lower, ".yaml", ".yml", ".toml", ".ini", ".conf", ".cfg", ".properties"),
		lower == ".editorconfig", lower == ".gitignore", lower == ".gitattributes", lower == ".npmrc", lower == ".nvmrc":
		return Configuration
	}
	return Source
}

func hasAnySuffix(s string, suffixes ...string) bool {
	for _, suf := range suffixes {
		if strings.HasSuffix(s, suf) {
			return true
		}
	}
	return false
}

// GitDrift describes how the repository's position differs from the
// snapshot's. It returns nil if they match or either side is unknown.
func GitDrift(snap, cur *manifest.Git) []string {
	if snap == nil || cur == nil {
		return nil
	}
	var out []string
	if snap.Branch != cur.Branch {
		out = append(out, fmt.Sprintf("branch: %s → %s", orDetached(snap.Branch), orDetached(cur.Branch)))
	}
	if snap.Head != cur.Head {
		out = append(out, fmt.Sprintf("HEAD:   %s → %s", short(snap.Head), short(cur.Head)))
	}
	return out
}

func orDetached(b string) string {
	if b == "" {
		return "(detached)"
	}
	return b
}

func short(h string) string {
	switch {
	case h == "":
		return "(no commits)"
	case len(h) > 7:
		return h[:7]
	}
	return h
}
