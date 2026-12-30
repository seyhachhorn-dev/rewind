// Package metadata stores the workspace registry and snapshot index in
// SQLite. It holds no file content; that lives in the blob store.
package metadata

import (
	"context"
	"crypto/rand"
	"database/sql"
	"embed"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"sort"
	"strings"
	"time"

	_ "modernc.org/sqlite" // registers the pure-Go "sqlite" driver
)

//go:embed migrations/*.sql
var migrationFiles embed.FS

// ErrNotFound means no matching row exists.
var ErrNotFound = errors.New("not found")

// DB is the metadata database.
type DB struct {
	sql *sql.DB
}

// Open opens (creating if needed) the database at path and applies any
// pending migrations.
func Open(ctx context.Context, path string) (*DB, error) {
	q := url.Values{}
	for _, p := range []string{
		"foreign_keys(1)",    // enforce REFERENCES / ON DELETE CASCADE
		"busy_timeout(5000)", // wait for other rewind processes instead of failing
		"journal_mode(WAL)",  // readers do not block the writer
		"synchronous(FULL)",  // durability over speed; metadata writes are rare
	} {
		q.Add("_pragma", p)
	}
	// BEGIN IMMEDIATE takes the write lock up front, avoiding SQLITE_BUSY
	// when two connections both try to upgrade a read transaction.
	q.Set("_txlock", "immediate")

	db, err := sql.Open("sqlite", "file:"+path+"?"+q.Encode())
	if err != nil {
		return nil, err
	}
	if err := db.PingContext(ctx); err != nil {
		db.Close()
		return nil, fmt.Errorf("open metadata database %s: %w", path, err)
	}
	d := &DB{sql: db}
	if err := d.migrate(ctx); err != nil {
		db.Close()
		return nil, err
	}
	return d, nil
}

// Close closes the database.
func (d *DB) Close() error { return d.sql.Close() }

// migrate applies migrations/NNNN_*.sql files whose number exceeds the
// database's user_version, each in its own transaction.
func (d *DB) migrate(ctx context.Context) error {
	names, err := fs.Glob(migrationFiles, "migrations/*.sql")
	if err != nil {
		return err
	}
	sort.Strings(names)

	var current int
	if err := d.sql.QueryRowContext(ctx, "PRAGMA user_version").Scan(&current); err != nil {
		return err
	}
	if current > len(names) {
		return fmt.Errorf("metadata database schema version %d is newer than this rewind supports (%d); upgrade rewind", current, len(names))
	}

	for i := current; i < len(names); i++ {
		body, err := migrationFiles.ReadFile(names[i])
		if err != nil {
			return err
		}
		tx, err := d.sql.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, string(body)); err != nil {
			tx.Rollback()
			return fmt.Errorf("apply %s: %w", names[i], err)
		}
		// PRAGMA does not accept bound parameters; i+1 is an integer we control.
		if _, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", i+1)); err != nil {
			tx.Rollback()
			return err
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("apply %s: %w", names[i], err)
		}
	}
	return nil
}

// NewID returns a random 128-bit identifier as 32 hex characters.
func NewID() string {
	b := make([]byte, 16)
	rand.Read(b) // never returns an error (Go 1.24+)
	return hex.EncodeToString(b)
}

// Workspace is a registered workspace.
type Workspace struct {
	ID        string
	Root      string
	CreatedAt time.Time
}

// EnsureWorkspace returns the workspace registered at root, registering it
// if necessary. created reports whether a new row was inserted.
func (d *DB) EnsureWorkspace(ctx context.Context, root string) (ws Workspace, created bool, err error) {
	ws, err = d.WorkspaceByRoot(ctx, root)
	if err == nil {
		return ws, false, nil
	}
	if !errors.Is(err, ErrNotFound) {
		return Workspace{}, false, err
	}
	ws = Workspace{ID: NewID(), Root: root, CreatedAt: time.Now().UTC()}
	res, err := d.sql.ExecContext(ctx,
		`INSERT INTO workspaces (id, root, created_at) VALUES (?, ?, ?) ON CONFLICT (root) DO NOTHING`,
		ws.ID, ws.Root, formatTime(ws.CreatedAt))
	if err != nil {
		return Workspace{}, false, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		// A concurrent process registered it first.
		ws, err = d.WorkspaceByRoot(ctx, root)
		return ws, false, err
	}
	return ws, true, nil
}

// WorkspaceByRoot looks up a workspace by its canonical root path.
func (d *DB) WorkspaceByRoot(ctx context.Context, root string) (Workspace, error) {
	var ws Workspace
	var created string
	err := d.sql.QueryRowContext(ctx,
		`SELECT id, root, created_at FROM workspaces WHERE root = ?`, root).
		Scan(&ws.ID, &ws.Root, &created)
	if errors.Is(err, sql.ErrNoRows) {
		return Workspace{}, fmt.Errorf("workspace %s: %w", root, ErrNotFound)
	}
	if err != nil {
		return Workspace{}, err
	}
	ws.CreatedAt, err = parseTime(created)
	return ws, err
}

// Snapshot is a snapshot's index entry. The full record is the manifest
// blob identified by ManifestHash.
type Snapshot struct {
	ID           string
	WorkspaceID  string
	Name         string
	CreatedAt    time.Time
	Status       string
	ManifestHash string
	FileCount    int
	TotalBytes   int64
	GitHead      string
	GitBranch    string
	Kind         string // KindUser or KindRecovery
}

// Snapshot kinds.
const (
	KindUser     = "user"
	KindRecovery = "recovery"
)

// ShortID returns the abbreviated snapshot ID shown to users.
func (s Snapshot) ShortID() string { return s.ID[:12] }

// ErrNameTaken means a snapshot with that name already exists.
var ErrNameTaken = errors.New("a snapshot with this name already exists in this workspace")

// CreateSnapshot inserts a snapshot and the blobs it references in one
// transaction, so a snapshot is either fully indexed or absent.
func (d *DB) CreateSnapshot(ctx context.Context, s Snapshot, blobs []string) error {
	tx, err := d.sql.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback() // no-op after Commit

	if s.Kind == "" {
		s.Kind = KindUser
	}
	_, err = tx.ExecContext(ctx, `
		INSERT INTO snapshots (id, workspace_id, name, created_at, status, manifest_hash,
		                       file_count, total_bytes, git_head, git_branch, kind)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		s.ID, s.WorkspaceID, s.Name, formatTime(s.CreatedAt), s.Status, s.ManifestHash,
		s.FileCount, s.TotalBytes, s.GitHead, s.GitBranch, s.Kind)
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE constraint failed: snapshots.workspace_id, snapshots.name") {
			return fmt.Errorf("%q: %w", s.Name, ErrNameTaken)
		}
		return err
	}
	stmt, err := tx.PrepareContext(ctx, `INSERT OR IGNORE INTO snapshot_blobs (snapshot_id, hash) VALUES (?, ?)`)
	if err != nil {
		return err
	}
	defer stmt.Close()
	for _, h := range blobs {
		if _, err := stmt.ExecContext(ctx, s.ID, h); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// NameExists reports whether the workspace already has a snapshot named name.
func (d *DB) NameExists(ctx context.Context, workspaceID, name string) (bool, error) {
	var n int
	err := d.sql.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM snapshots WHERE workspace_id = ? AND name = ?`, workspaceID, name).Scan(&n)
	return n > 0, err
}

const snapshotColumns = `id, workspace_id, name, created_at, status, manifest_hash, file_count, total_bytes, git_head, git_branch, kind`

// ListSnapshots returns a workspace's snapshots, newest first.
func (d *DB) ListSnapshots(ctx context.Context, workspaceID string) ([]Snapshot, error) {
	rows, err := d.sql.QueryContext(ctx,
		`SELECT `+snapshotColumns+` FROM snapshots WHERE workspace_id = ? ORDER BY created_at DESC, id`, workspaceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Snapshot
	for rows.Next() {
		s, err := scanSnapshot(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// ErrAmbiguous means a snapshot reference matches more than one snapshot.
var ErrAmbiguous = errors.New("ambiguous snapshot reference")

// FindSnapshot resolves ref to a snapshot in the workspace. An exact name
// match wins; otherwise ref is treated as an ID prefix of at least 4 hex
// characters.
func (d *DB) FindSnapshot(ctx context.Context, workspaceID, ref string) (Snapshot, error) {
	row := d.sql.QueryRowContext(ctx,
		`SELECT `+snapshotColumns+` FROM snapshots WHERE workspace_id = ? AND name = ?`, workspaceID, ref)
	s, err := scanSnapshot(row)
	if err == nil {
		return s, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return Snapshot{}, err
	}

	if len(ref) >= 4 && isHex(ref) {
		rows, err := d.sql.QueryContext(ctx,
			`SELECT `+snapshotColumns+` FROM snapshots WHERE workspace_id = ? AND substr(id, 1, ?) = ? LIMIT 2`,
			workspaceID, len(ref), strings.ToLower(ref))
		if err != nil {
			return Snapshot{}, err
		}
		defer rows.Close()
		var matches []Snapshot
		for rows.Next() {
			s, err := scanSnapshot(rows)
			if err != nil {
				return Snapshot{}, err
			}
			matches = append(matches, s)
		}
		if err := rows.Err(); err != nil {
			return Snapshot{}, err
		}
		switch len(matches) {
		case 1:
			return matches[0], nil
		case 2:
			return Snapshot{}, fmt.Errorf("%w: %q matches several snapshot IDs; use more characters", ErrAmbiguous, ref)
		}
	}
	return Snapshot{}, fmt.Errorf("snapshot %q: %w", ref, ErrNotFound)
}

// DeleteSnapshot removes a snapshot's index entry and blob references. The
// blobs themselves stay on disk until garbage collection.
func (d *DB) DeleteSnapshot(ctx context.Context, id string) error {
	res, err := d.sql.ExecContext(ctx, `DELETE FROM snapshots WHERE id = ?`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("snapshot %s: %w", id, ErrNotFound)
	}
	return nil
}

type scanner interface{ Scan(dest ...any) error }

func scanSnapshot(r scanner) (Snapshot, error) {
	var s Snapshot
	var created string
	if err := r.Scan(&s.ID, &s.WorkspaceID, &s.Name, &created, &s.Status, &s.ManifestHash,
		&s.FileCount, &s.TotalBytes, &s.GitHead, &s.GitBranch, &s.Kind); err != nil {
		return Snapshot{}, err
	}
	var err error
	s.CreatedAt, err = parseTime(created)
	return s, err
}

// Times are stored as fixed-width UTC RFC 3339 strings so that they sort
// correctly as text.
const timeLayout = "2006-01-02T15:04:05.000000000Z"

func formatTime(t time.Time) string { return t.UTC().Format(timeLayout) }

func parseTime(s string) (time.Time, error) { return time.Parse(timeLayout, s) }

func isHex(s string) bool {
	for _, c := range strings.ToLower(s) {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}
