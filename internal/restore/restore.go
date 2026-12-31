// Package restore returns a workspace's files to the state recorded in a
// snapshot.
//
// Restoring is split into Plan (read-only, used by --dry-run) and Apply.
// Apply's safety sequence:
//
//  1. take the workspace lock;
//  2. verify every blob it will write, before touching anything;
//  3. save a recovery snapshot, and abort unless it contains every file
//     about to be overwritten or deleted;
//  4. immediately before each change, re-check that the file still matches
//     the plan; skip and report it otherwise (never overwrite unseen data);
//  5. write through os.Root, refusing symlinked parent directories;
//  6. re-inspect every changed path and report mismatches;
//  7. if requested, apply service provider steps (after files, so restored
//     configuration is what services start with).
//
// Only files are restored. Git refs, HEAD, and the index are never
// modified; drift is reported instead. Modification times are not
// restored: restored files get the current time, as with `git checkout`,
// so build tools correctly see them as changed.
package restore

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/seyhachhorn-dev/rewind/internal/config"
	"github.com/seyhachhorn-dev/rewind/internal/diff"
	"github.com/seyhachhorn-dev/rewind/internal/manifest"
	"github.com/seyhachhorn-dev/rewind/internal/provider"
	"github.com/seyhachhorn-dev/rewind/internal/provider/filesystem"
	"github.com/seyhachhorn-dev/rewind/internal/snapshot"
	"github.com/seyhachhorn-dev/rewind/internal/storage/metadata"
)

// Op is a restore operation.
type Op string

const (
	OpDelete Op = "delete" // remove a file created since the snapshot
	OpWrite  Op = "write"  // create or replace a file or symlink
	OpChmod  Op = "chmod"  // change permission bits only
)

// Action is one planned change.
type Action struct {
	Op   Op
	Path string
	Kind diff.Kind      // the difference that motivates it
	Want *manifest.File // snapshot state (write, chmod)
	Have *manifest.File // current state at planning time; nil if absent
}

// Conflict is a path restore will not change, and why.
type Conflict struct {
	Path   string
	Reason string
}

// Plan is a complete description of what Apply will do.
type Plan struct {
	Snapshot      metadata.Snapshot
	Manifest      *manifest.Manifest
	Actions       []Action   // deletes, then writes, then chmods
	Conflicts     []Conflict // found while planning; never applied
	NotComparable []string   // skipped by the snapshot; left untouched
	Unreadable    []manifest.Skipped
	GitDrift      []string
	// StagedInSnapshot counts files that were staged when the snapshot was
	// taken. Their staged state is not restored.
	StagedInSnapshot int
	// StagedNow lists files staged in the index right now. Restore leaves
	// the index alone, so these stay staged.
	StagedNow []string
	// Services are provider steps (start/stop Compose services, restore
	// databases). They are always planned so the user can see them, but a
	// step is applied only if its provider is in ApplyProviders.
	Services       []provider.Step
	ServiceNotes   []string
	ApplyProviders map[string]bool
	Warnings       []string
}

// AppliedServices returns the provider steps Apply will execute.
func (p *Plan) AppliedServices() []provider.Step {
	var out []provider.Step
	for _, s := range p.Services {
		if p.ApplyProviders[s.Provider] {
			out = append(out, s)
		}
	}
	return out
}

// Count returns the number of actions with the given op.
func (p *Plan) Count(op Op) int {
	n := 0
	for _, a := range p.Actions {
		if a.Op == op {
			n++
		}
	}
	return n
}

// Options adjust planning.
type Options struct {
	// KeepNew leaves files created since the snapshot in place instead of
	// deleting them.
	KeepNew bool
	// Providers names the service providers whose steps are applied, e.g.
	// "docker" (--services) or "postgres" (--databases).
	Providers []string
}

// Engine plans and applies restores.
type Engine struct {
	Snap   *snapshot.Engine
	Logger *slog.Logger
	// CaseInsensitive reports whether the workspace's filesystem ignores
	// letter case. Nil means detect it (filesystem.CaseInsensitive); tests
	// override it to exercise macOS behavior on Linux.
	CaseInsensitive func(root string) bool
}

// HasChanges reports whether Apply would do anything.
func (p *Plan) HasChanges() bool {
	return len(p.Actions) > 0 || len(p.AppliedServices()) > 0
}

// Plan computes the actions needed to restore snap. It changes nothing.
func (e *Engine) Plan(ctx context.Context, ws metadata.Workspace, cfg config.Project, snap metadata.Snapshot, opts Options) (*Plan, error) {
	m, err := e.Snap.Load(snap)
	if err != nil {
		return nil, err
	}
	rules, repo, warnings, err := snapshot.Rules(ctx, ws.Root, cfg)
	if err != nil {
		return nil, err
	}
	d, err := diff.Compare(ctx, ws.Root, rules, m)
	if err != nil {
		return nil, err
	}
	p := &Plan{
		Snapshot:      snap,
		Manifest:      m,
		NotComparable: d.NotComparable,
		Unreadable:    d.Unreadable,
		Warnings:      warnings,
	}
	if m.Status == manifest.StatusPartial {
		p.Warnings = append(p.Warnings, "this snapshot is partial; files it could not capture are left as they are")
	}

	for _, c := range d.Changes {
		switch c.Kind {
		case diff.Created:
			if !opts.KeepNew {
				p.Actions = append(p.Actions, Action{Op: OpDelete, Path: c.Path, Kind: c.Kind, Have: c.Current})
			}
		case diff.Deleted, diff.Modified:
			p.Actions = append(p.Actions, Action{Op: OpWrite, Path: c.Path, Kind: c.Kind, Want: c.Snapshot, Have: c.Current})
		case diff.Mode:
			p.Actions = append(p.Actions, Action{Op: OpChmod, Path: c.Path, Kind: c.Kind, Want: c.Snapshot, Have: c.Current})
		case diff.Type:
			if c.Current.Type == filesystem.TypeOther {
				p.Conflicts = append(p.Conflicts, Conflict{c.Path, "is now a special file (socket, FIFO, or device); remove it manually"})
				continue
			}
			// Directories are replaced only if they are empty once planned
			// deletions have run; Apply checks this.
			p.Actions = append(p.Actions, Action{Op: OpWrite, Path: c.Path, Kind: c.Kind, Want: c.Snapshot, Have: c.Current})
		}
	}
	sortActions(p.Actions)

	caseInsensitive := filesystem.CaseInsensitive
	if e.CaseInsensitive != nil {
		caseInsensitive = e.CaseInsensitive
	}
	if caseInsensitive(ws.Root) {
		p.Actions, p.Conflicts = rejectCaseCollisions(p.Actions, p.Conflicts, m, d.Changes)
	}

	// Reject writes whose parent directories are symlinks or files that are
	// not themselves being removed.
	removed := map[string]bool{}
	for _, a := range p.Actions {
		if a.Op == OpDelete {
			removed[a.Path] = true
		}
	}
	r, err := os.OpenRoot(ws.Root)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	kept := p.Actions[:0]
	for _, a := range p.Actions {
		if a.Op == OpWrite {
			if err := checkParents(r, a.Path, removed); err != nil {
				p.Conflicts = append(p.Conflicts, Conflict{a.Path, err.Error()})
				continue
			}
		}
		kept = append(kept, a)
	}
	p.Actions = kept

	for _, f := range m.Files {
		if f.Type == manifest.TypeSymlink && escapes(f.Path, f.Target) {
			p.Warnings = append(p.Warnings, fmt.Sprintf("symlink %s points outside the workspace (%s)", f.Path, f.Target))
		}
	}
	if repo != nil && m.Git != nil {
		if cur, err := repo.Status(ctx); err == nil {
			p.GitDrift = diff.GitDrift(m.Git, cur)
			for _, c := range cur.Changes {
				if c.Staged != "." {
					p.StagedNow = append(p.StagedNow, c.Path)
				}
			}
		}
	}
	if m.Git != nil {
		for _, c := range m.Git.Changes {
			if c.Staged != "." {
				p.StagedInSnapshot++
			}
		}
	}

	p.ApplyProviders = map[string]bool{}
	for _, name := range opts.Providers {
		p.ApplyProviders[name] = true
	}
	penv := provider.Env{Root: ws.Root, Logger: e.Logger, Blobs: e.Snap.Blobs}
	for _, prov := range e.Snap.Providers {
		state, ok := m.Providers[prov.Name()]
		if !ok {
			continue
		}
		r, ok := prov.(provider.Restorer)
		if !ok {
			continue
		}
		pp, err := r.PlanRestore(ctx, penv, state)
		if err != nil {
			p.ServiceNotes = append(p.ServiceNotes, fmt.Sprintf("%s: cannot plan service restore: %v", prov.Name(), err))
			continue
		}
		p.Services = append(p.Services, pp.Steps...)
		for _, n := range pp.Notes {
			p.ServiceNotes = append(p.ServiceNotes, prov.Name()+": "+n)
		}
	}
	return p, nil
}

func sortActions(actions []Action) {
	rank := map[Op]int{OpDelete: 0, OpWrite: 1, OpChmod: 2}
	slices.SortStableFunc(actions, func(a, b Action) int {
		if d := rank[a.Op] - rank[b.Op]; d != 0 {
			return d
		}
		return strings.Compare(a.Path, b.Path)
	})
}

// Result reports what Apply did.
type Result struct {
	Recovery  *metadata.Snapshot // nil if nothing needed changing
	Applied   []Action
	Conflicts []Conflict // skipped: planning conflicts and files changed since planning
	Failed    []Conflict // attempted but failed
	// VerifyFailures lists paths that do not match the snapshot afterwards.
	VerifyFailures []string
	// Services reports each applied provider step; Err is nil on success.
	Services []provider.Result
}

// ErrIntegrity means snapshot content is missing or corrupt; nothing was
// changed.
var ErrIntegrity = errors.New("snapshot integrity check failed; nothing was changed")

// ErrRecoveryIncomplete means the recovery snapshot did not capture every
// file restore would change; nothing was changed.
var ErrRecoveryIncomplete = errors.New("recovery snapshot is incomplete; nothing was changed")

// Apply executes the plan. See the package documentation for the safety
// sequence.
func (e *Engine) Apply(ctx context.Context, ws metadata.Workspace, cfg config.Project, p *Plan) (*Result, error) {
	res := &Result{Conflicts: slices.Clone(p.Conflicts)}
	if !p.HasChanges() {
		return res, nil
	}
	l, err := e.Snap.Lock(ws)
	if err != nil {
		return nil, err
	}
	defer l.Release()

	// 2. Integrity before anything else.
	verified := map[string]bool{}
	for _, a := range p.Actions {
		if a.Op != OpWrite || a.Want.Type != manifest.TypeFile || verified[a.Want.Hash] {
			continue
		}
		if err := e.Snap.Blobs.Verify(a.Want.Hash); err != nil {
			return nil, fmt.Errorf("%w: %s: %v", ErrIntegrity, a.Path, err)
		}
		verified[a.Want.Hash] = true
	}
	services := p.AppliedServices()
	applying := map[string]bool{}
	for _, s := range services {
		applying[s.Provider] = true
	}
	for name := range applying {
		for _, h := range p.Manifest.ProviderBlobs[name] {
			if err := e.Snap.Blobs.Verify(h); err != nil {
				return nil, fmt.Errorf("%w: %s data: %v", ErrIntegrity, name, err)
			}
		}
	}

	// 3. Recovery snapshot that provably covers everything we will change.
	var mustInclude []string
	for _, a := range p.Actions {
		if a.Have != nil && a.Have.Type != filesystem.TypeDir {
			mustInclude = append(mustInclude, a.Path)
		}
	}
	rec, err := e.Snap.SaveRecovery(ctx, ws, cfg, mustInclude)
	if err != nil {
		return nil, fmt.Errorf("create recovery snapshot: %w", err)
	}
	res.Recovery = &rec.Snapshot
	// Providers whose state we are about to change must have been captured
	// by the recovery snapshot, or the change could not be undone.
	for name := range applying {
		if _, ok := rec.Manifest.Providers[name]; !ok {
			return res, fmt.Errorf("%w: current %s state could not be captured (recovery snapshot %q kept)",
				ErrRecoveryIncomplete, name, rec.Snapshot.Name)
		}
		if name != "docker" && hasProviderError(rec.Manifest.Warnings, name) {
			return res, fmt.Errorf("%w: current %s state was captured with errors; see 'rewind inspect %s' (recovery snapshot kept)",
				ErrRecoveryIncomplete, name, rec.Snapshot.Name)
		}
	}
	if missing := uncovered(p.Actions, rec.Manifest); len(missing) > 0 {
		return res, fmt.Errorf("%w: %s not captured or changed since planning (recovery snapshot %q kept)",
			ErrRecoveryIncomplete, strings.Join(missing, ", "), rec.Snapshot.Name)
	}
	e.Logger.Info("recovery snapshot created", "name", rec.Snapshot.Name, "id", rec.Snapshot.ID)

	r, err := os.OpenRoot(ws.Root)
	if err != nil {
		return res, err
	}
	defer r.Close()

	// 4-5. Apply: deletes, empty-directory cleanup, writes, chmods.
	keepDirs := snapshotDirs(p.Manifest)
	var touchedDirs []string
	for _, a := range p.Actions {
		if err := ctx.Err(); err != nil {
			return res, err
		}
		if a.Op == OpDelete {
			if !e.precondition(r, a, res) {
				continue
			}
			if err := r.Remove(filepath.FromSlash(a.Path)); err != nil {
				res.Failed = append(res.Failed, Conflict{a.Path, err.Error()})
				continue
			}
			res.Applied = append(res.Applied, a)
			touchedDirs = append(touchedDirs, path.Dir(a.Path))
		}
	}
	removeEmptyDirs(r, touchedDirs, keepDirs)

	for _, a := range p.Actions {
		if err := ctx.Err(); err != nil {
			return res, err
		}
		switch a.Op {
		case OpWrite:
			if !e.precondition(r, a, res) {
				continue
			}
			if err := checkParents(r, a.Path, nil); err != nil {
				res.Conflicts = append(res.Conflicts, Conflict{a.Path, err.Error()})
				continue
			}
			if a.Have != nil && a.Have.Type == filesystem.TypeDir {
				// Only an empty directory is removed; rmdir fails otherwise.
				if err := r.Remove(filepath.FromSlash(a.Path)); err != nil && !errors.Is(err, fs.ErrNotExist) {
					res.Conflicts = append(res.Conflicts, Conflict{a.Path, "is now a directory that is not empty; remove it manually"})
					continue
				}
			}
			if err := e.write(r, a.Path, a.Want); err != nil {
				res.Failed = append(res.Failed, Conflict{a.Path, err.Error()})
				continue
			}
			res.Applied = append(res.Applied, a)
		case OpChmod:
			if !e.precondition(r, a, res) {
				continue
			}
			if err := r.Chmod(filepath.FromSlash(a.Path), a.Want.Mode); err != nil {
				res.Failed = append(res.Failed, Conflict{a.Path, err.Error()})
				continue
			}
			res.Applied = append(res.Applied, a)
		}
	}

	// 6. Verify what we changed.
	for _, a := range res.Applied {
		cur, err := filesystem.Inspect(r, a.Path)
		switch a.Op {
		case OpDelete:
			// A deleted file may legitimately have been replaced by a
			// directory the snapshot needs (file "a" -> snapshot "a/b").
			if err == nil && !(cur.Type == filesystem.TypeDir && keepDirs[a.Path]) {
				res.VerifyFailures = append(res.VerifyFailures, a.Path+": still exists")
			}
		default:
			if err != nil {
				res.VerifyFailures = append(res.VerifyFailures, a.Path+": "+err.Error())
			} else if !matches(cur, a.Want) {
				res.VerifyFailures = append(res.VerifyFailures, a.Path+": does not match the snapshot")
			}
		}
	}
	// 7. Services run after files, so that restored compose files are the
	// configuration that services start with.
	if len(services) > 0 {
		res.Services = e.applyServices(ctx, ws, services)
	}

	e.Logger.Info("restore applied", "snapshot", p.Snapshot.Name, "applied", len(res.Applied),
		"conflicts", len(res.Conflicts), "failed", len(res.Failed), "verify_failures", len(res.VerifyFailures))
	return res, nil
}

func (e *Engine) applyServices(ctx context.Context, ws metadata.Workspace, steps []provider.Step) []provider.Result {
	penv := provider.Env{Root: ws.Root, Logger: e.Logger, Blobs: e.Snap.Blobs}
	var results []provider.Result
	for _, prov := range e.Snap.Providers {
		r, ok := prov.(provider.Restorer)
		if !ok {
			continue
		}
		var mine []provider.Step
		for _, s := range steps {
			if s.Provider == prov.Name() {
				mine = append(mine, s)
			}
		}
		if len(mine) > 0 {
			results = append(results, r.Apply(ctx, penv, mine)...)
		}
	}
	return results
}

// rejectCaseCollisions turns actions into conflicts when their path differs
// only in letter case from another snapshot or current path. On a
// case-insensitive filesystem such paths name the same file. Renaming
// Readme.md to README.md would otherwise plan "delete README.md" (created
// since the snapshot) and "Readme.md unchanged", and deleting README.md
// would delete the only copy.
func rejectCaseCollisions(actions []Action, conflicts []Conflict, m *manifest.Manifest, changes []diff.Change) ([]Action, []Conflict) {
	byFold := map[string][]string{}
	add := func(p string) {
		k := strings.ToLower(p)
		if !slices.Contains(byFold[k], p) {
			byFold[k] = append(byFold[k], p)
		}
	}
	for _, f := range m.Files {
		add(f.Path)
	}
	for _, c := range changes {
		add(c.Path)
	}
	kept := actions[:0]
	for _, a := range actions {
		var others []string
		for _, p := range byFold[strings.ToLower(a.Path)] {
			if p != a.Path {
				others = append(others, p)
			}
		}
		if len(others) == 0 {
			kept = append(kept, a)
			continue
		}
		conflicts = append(conflicts, Conflict{a.Path, fmt.Sprintf(
			"differs only in letter case from %s; on this case-insensitive filesystem they are the same file, so restore will not touch it. Rename it manually",
			strings.Join(others, ", "))})
	}
	return kept, conflicts
}

// hasProviderError reports whether a recovery snapshot recorded a capture
// failure for the provider. Providers prefix their warnings with their name.
func hasProviderError(warnings []string, name string) bool {
	for _, w := range warnings {
		if strings.HasPrefix(w, name+": ") && strings.Contains(w, "not captured") {
			return true
		}
	}
	return false
}

// precondition reports whether the path still looks as it did at planning
// time, recording a conflict if not. Anything else would mean changing
// data the recovery snapshot may not contain.
func (e *Engine) precondition(r *os.Root, a Action, res *Result) bool {
	cur, err := filesystem.Inspect(r, a.Path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR) {
		res.Failed = append(res.Failed, Conflict{a.Path, err.Error()})
		return false
	}
	if err != nil {
		cur = nil
	}
	ok := false
	switch {
	case a.Have == nil:
		ok = cur == nil
	case a.Have.Type == filesystem.TypeDir:
		// The directory may already have been removed by cleanup.
		ok = cur == nil || cur.Type == filesystem.TypeDir
	case cur != nil:
		ok = sameContent(cur, a.Have)
	}
	if !ok {
		res.Conflicts = append(res.Conflicts, Conflict{a.Path, "changed after the restore was planned; left untouched"})
	}
	return ok
}

// write atomically creates or replaces rel with the snapshot's content: it
// writes a temporary file in the same directory, verifies the hash while
// copying, then renames it over the target.
func (e *Engine) write(r *os.Root, rel string, want *manifest.File) error {
	name := filepath.FromSlash(rel)
	dir := filepath.Dir(name)
	if err := r.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp := filepath.Join(dir, filesystem.TempPrefix+randomSuffix())

	switch want.Type {
	case manifest.TypeSymlink:
		if err := r.Symlink(want.Target, tmp); err != nil {
			return err
		}
	case manifest.TypeFile:
		if err := e.writeTemp(r, tmp, want); err != nil {
			r.Remove(tmp)
			return err
		}
	default:
		return fmt.Errorf("cannot restore entry of type %q", want.Type)
	}
	if err := r.Rename(tmp, name); err != nil {
		r.Remove(tmp)
		return err
	}
	return syncDir(r, dir)
}

func (e *Engine) writeTemp(r *os.Root, tmp string, want *manifest.File) error {
	src, err := e.Snap.Blobs.Open(want.Hash)
	if err != nil {
		return err
	}
	defer src.Close()
	f, err := r.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	h := sha256.New()
	if _, err := io.Copy(io.MultiWriter(f, h), src); err != nil {
		f.Close()
		return err
	}
	if hex.EncodeToString(h.Sum(nil)) != want.Hash {
		f.Close()
		return fmt.Errorf("content does not match snapshot hash (corrupt blob %s)", want.Hash[:12])
	}
	// Explicit chmod: not subject to the umask, unlike the open mode.
	if err := f.Chmod(want.Mode); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// checkParents rejects paths whose parent directories are symlinks or
// non-directories, unless that component is about to be removed. os.Root
// already prevents escaping the workspace; this also prevents writing
// through an in-workspace symlink into the wrong directory.
func checkParents(r *os.Root, rel string, removed map[string]bool) error {
	dir := path.Dir(rel)
	if dir == "." {
		return nil
	}
	parts := strings.Split(dir, "/")
	for i := range parts {
		prefix := strings.Join(parts[:i+1], "/")
		info, err := r.Lstat(filepath.FromSlash(prefix))
		switch {
		case errors.Is(err, fs.ErrNotExist):
			return nil // the rest will be created
		case err != nil:
			return err
		case info.IsDir():
			continue
		case removed[prefix]:
			return nil // will be deleted before writing
		case info.Mode()&fs.ModeSymlink != 0:
			return fmt.Errorf("parent %s is now a symbolic link; refusing to write through it", prefix)
		default:
			return fmt.Errorf("parent %s is now a file; remove it manually", prefix)
		}
	}
	return nil
}

// uncovered lists planned paths whose current state the recovery snapshot
// does not hold.
func uncovered(actions []Action, rec *manifest.Manifest) []string {
	byPath := make(map[string]*manifest.File, len(rec.Files))
	for i := range rec.Files {
		byPath[rec.Files[i].Path] = &rec.Files[i]
	}
	var missing []string
	for _, a := range actions {
		if a.Have == nil || a.Have.Type == filesystem.TypeDir {
			continue
		}
		got, ok := byPath[a.Path]
		if !ok || !sameContent(got, a.Have) {
			missing = append(missing, a.Path)
		}
	}
	return missing
}

func sameContent(a, b *manifest.File) bool {
	if a.Type != b.Type {
		return false
	}
	switch a.Type {
	case manifest.TypeFile:
		return a.Hash == b.Hash
	case manifest.TypeSymlink:
		return a.Target == b.Target
	}
	return true
}

func matches(cur, want *manifest.File) bool {
	if !sameContent(cur, want) {
		return false
	}
	return want.Type != manifest.TypeFile || cur.Mode == want.Mode
}

// snapshotDirs returns every directory that contains a snapshot path.
func snapshotDirs(m *manifest.Manifest) map[string]bool {
	dirs := map[string]bool{}
	for _, f := range m.Files {
		for d := path.Dir(f.Path); d != "."; d = path.Dir(d) {
			if dirs[d] {
				break
			}
			dirs[d] = true
		}
	}
	return dirs
}

// removeEmptyDirs removes directories left empty by deletions, deepest
// first, unless the snapshot needs them. rmdir(2) refuses non-empty
// directories, so ignored or untracked content is never removed.
func removeEmptyDirs(r *os.Root, start []string, keep map[string]bool) {
	seen := map[string]bool{}
	var dirs []string
	for _, d := range start {
		for ; d != "." && !seen[d]; d = path.Dir(d) {
			seen[d] = true
			dirs = append(dirs, d)
		}
	}
	slices.SortFunc(dirs, func(a, b string) int { return strings.Count(b, "/") - strings.Count(a, "/") })
	for _, d := range dirs {
		if !keep[d] {
			r.Remove(filepath.FromSlash(d)) // ENOTEMPTY is expected and fine
		}
	}
}

func escapes(linkPath, target string) bool {
	if filepath.IsAbs(target) {
		return true
	}
	joined := path.Join(path.Dir(linkPath), target)
	return joined == ".." || strings.HasPrefix(joined, "../")
}

func randomSuffix() string {
	b := make([]byte, 8)
	rand.Read(b)
	return hex.EncodeToString(b)
}

func syncDir(r *os.Root, dir string) error {
	d, err := r.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}
