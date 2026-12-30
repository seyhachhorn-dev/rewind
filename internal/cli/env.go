package cli

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/seyhachhorn-dev/rewind/internal/buildinfo"
	"github.com/seyhachhorn-dev/rewind/internal/config"
	"github.com/seyhachhorn-dev/rewind/internal/manifest"
	"github.com/seyhachhorn-dev/rewind/internal/provider"
	"github.com/seyhachhorn-dev/rewind/internal/provider/docker"
	"github.com/seyhachhorn-dev/rewind/internal/provider/postgres"
	"github.com/seyhachhorn-dev/rewind/internal/snapshot"
	"github.com/seyhachhorn-dev/rewind/internal/storage/blob"
	"github.com/seyhachhorn-dev/rewind/internal/storage/metadata"
	"github.com/seyhachhorn-dev/rewind/internal/workspace"
	"github.com/seyhachhorn-dev/rewind/internal/xdg"
)

// env is everything a workspace command needs. Call close when done.
type env struct {
	dirs   xdg.Dirs
	db     *metadata.DB
	ws     metadata.Workspace
	cfg    config.Project
	engine *snapshot.Engine
}

func (e *env) close() { e.db.Close() }

// openStorage prepares the data and state directories and opens the
// metadata database.
func openStorage(ctx context.Context) (xdg.Dirs, *metadata.DB, error) {
	dirs, err := xdg.Resolve()
	if err != nil {
		return dirs, nil, err
	}
	for _, d := range []string{dirs.Data, dirs.State} {
		if err := xdg.EnsurePrivateDir(d); err != nil {
			return dirs, nil, err
		}
	}
	db, err := metadata.Open(ctx, filepath.Join(dirs.Data, "metadata.db"))
	return dirs, db, err
}

// openWorkspace finds the workspace containing the current directory and
// opens storage for it.
func openWorkspace(ctx context.Context, g *globals) (*env, error) {
	cwd, err := os.Getwd()
	if err != nil {
		return nil, err
	}
	root, err := workspace.FindRoot(cwd)
	if err != nil {
		return nil, err
	}
	cfg, err := config.Load(filepath.Join(root, config.DirName, config.FileName))
	if err != nil {
		return nil, err
	}
	dirs, db, err := openStorage(ctx)
	if err != nil {
		return nil, err
	}
	// Workspaces initialized before the registry existed, or whose data
	// directory was reset, are registered on first use.
	ws, _, err := db.EnsureWorkspace(ctx, root)
	if err != nil {
		db.Close()
		return nil, err
	}
	blobs, err := blob.Open(dirs.Data)
	if err != nil {
		db.Close()
		return nil, err
	}
	return &env{
		dirs: dirs, db: db, ws: ws, cfg: cfg,
		engine: &snapshot.Engine{
			DB:        db,
			Blobs:     blobs,
			LockDir:   dirs.State,
			Version:   buildinfo.Get().Version,
			Logger:    g.logger,
			Providers: defaultProviders(cfg),
		},
	}, nil
}

// defaultProviders lists the service providers rewind runs, in the order
// their restore steps are applied: Docker first, so a Compose database
// service is running before the Postgres provider restores into it.
func defaultProviders(cfg config.Project) []provider.Provider {
	return []provider.Provider{docker.New(), postgres.New(cfg.Databases)}
}

// providerByName returns the registered provider with the given name.
func (e *env) providerByName(name string) provider.Provider {
	for _, p := range e.engine.Providers {
		if p.Name() == name {
			return p
		}
	}
	return nil
}

func (e *env) providerEnv() provider.Env {
	return provider.Env{Root: e.ws.Root, Logger: e.engine.Logger, Blobs: e.engine.Blobs}
}

func formatBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

func formatTime(t time.Time) string { return t.Local().Format("2006-01-02 15:04:05") }

func shortHash(h string) string {
	if len(h) > 7 {
		return h[:7]
	}
	return h
}

// gitSummary renders "main @ 1a2b3c4" style descriptions.
func gitSummary(branch, head string) string {
	switch {
	case head == "" && branch == "":
		return "no commits"
	case head == "":
		return branch + ", no commits yet"
	case branch == "":
		return "detached @ " + shortHash(head)
	default:
		return branch + " @ " + shortHash(head)
	}
}

// joinLimited joins up to n items, summarizing the rest.
func joinLimited(items []string, n int) string {
	if len(items) <= n {
		return strings.Join(items, ", ")
	}
	return fmt.Sprintf("%s, and %d more", strings.Join(items[:n], ", "), len(items)-n)
}

// gitLine renders a branch/HEAD summary with the working-tree state, e.g.
// "main @ 1a2b3c4 (2 staged, 1 unstaged)" or "main, no commits yet (no changes)".
func gitLine(g *manifest.Git) string {
	staged, unstaged := countChanges(g)
	changes := "no changes"
	if staged > 0 || unstaged > 0 {
		changes = fmt.Sprintf("%d staged, %d unstaged", staged, unstaged)
	}
	return fmt.Sprintf("%s (%s)", gitSummary(g.Branch, g.Head), changes)
}
