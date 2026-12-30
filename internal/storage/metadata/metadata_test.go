package metadata

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func openDB(t *testing.T) (*DB, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "metadata.db")
	db, err := Open(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db, path
}

func TestMigrationsAreIdempotent(t *testing.T) {
	ctx := context.Background()
	db, path := openDB(t)
	db.Close()

	db2, err := Open(ctx, path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer db2.Close()
	var v int
	if err := db2.sql.QueryRow("PRAGMA user_version").Scan(&v); err != nil || v != 2 {
		t.Errorf("user_version = %d, %v", v, err)
	}
}

func TestRejectsNewerSchema(t *testing.T) {
	ctx := context.Background()
	db, path := openDB(t)
	if _, err := db.sql.Exec("PRAGMA user_version = 999"); err != nil {
		t.Fatal(err)
	}
	db.Close()
	if _, err := Open(ctx, path); err == nil {
		t.Fatal("expected error for newer schema")
	}
}

func TestEnsureWorkspace(t *testing.T) {
	ctx := context.Background()
	db, _ := openDB(t)

	ws, created, err := db.EnsureWorkspace(ctx, "/home/dev/app")
	if err != nil || !created || len(ws.ID) != 32 {
		t.Fatalf("first: %+v created=%v err=%v", ws, created, err)
	}
	again, created, err := db.EnsureWorkspace(ctx, "/home/dev/app")
	if err != nil || created || again.ID != ws.ID {
		t.Fatalf("second: %+v created=%v err=%v", again, created, err)
	}
	if _, err := db.WorkspaceByRoot(ctx, "/elsewhere"); !errors.Is(err, ErrNotFound) {
		t.Errorf("err = %v, want ErrNotFound", err)
	}
}

func newSnapshot(wsID, name string, at time.Time) Snapshot {
	return Snapshot{
		ID: NewID(), WorkspaceID: wsID, Name: name, CreatedAt: at, Status: "complete",
		ManifestHash: "m", FileCount: 2, TotalBytes: 10, GitHead: "abc", GitBranch: "main",
	}
}

func TestSnapshotLifecycle(t *testing.T) {
	ctx := context.Background()
	db, _ := openDB(t)
	ws, _, _ := db.EnsureWorkspace(ctx, "/w")

	t0 := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	a := newSnapshot(ws.ID, "first", t0)
	b := newSnapshot(ws.ID, "second", t0.Add(time.Minute))
	for _, s := range []Snapshot{a, b} {
		if err := db.CreateSnapshot(ctx, s, []string{"h1", "h2", "h1"}); err != nil {
			t.Fatal(err)
		}
	}

	list, err := db.ListSnapshots(ctx, ws.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 2 || list[0].Name != "second" || list[1].Name != "first" {
		t.Fatalf("list = %+v", list)
	}
	if !list[1].CreatedAt.Equal(t0) || list[1].GitBranch != "main" || list[1].Kind != KindUser {
		t.Errorf("round trip mismatch: %+v", list[1])
	}

	if err := db.CreateSnapshot(ctx, newSnapshot(ws.ID, "first", t0), nil); !errors.Is(err, ErrNameTaken) {
		t.Errorf("duplicate name err = %v, want ErrNameTaken", err)
	}

	if err := db.DeleteSnapshot(ctx, a.ID); err != nil {
		t.Fatal(err)
	}
	var refs int
	db.sql.QueryRow(`SELECT COUNT(*) FROM snapshot_blobs WHERE snapshot_id = ?`, a.ID).Scan(&refs)
	if refs != 0 {
		t.Errorf("blob refs not cascaded: %d", refs)
	}
	if err := db.DeleteSnapshot(ctx, a.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("second delete err = %v", err)
	}
}

func TestFindSnapshot(t *testing.T) {
	ctx := context.Background()
	db, _ := openDB(t)
	ws, _, _ := db.EnsureWorkspace(ctx, "/w")
	other, _, _ := db.EnsureWorkspace(ctx, "/other")

	s := newSnapshot(ws.ID, "before-agent", time.Now())
	s.ID = "aaaa1111" + s.ID[8:]
	s2 := newSnapshot(ws.ID, "x", time.Now())
	s2.ID = "aaaa2222" + s2.ID[8:]
	foreign := newSnapshot(other.ID, "elsewhere", time.Now())
	foreign.ID = "bbbb0000" + foreign.ID[8:]
	for _, x := range []Snapshot{s, s2, foreign} {
		if err := db.CreateSnapshot(ctx, x, nil); err != nil {
			t.Fatal(err)
		}
	}

	if got, err := db.FindSnapshot(ctx, ws.ID, "before-agent"); err != nil || got.ID != s.ID {
		t.Errorf("by name: %v %v", got.ID, err)
	}
	if got, err := db.FindSnapshot(ctx, ws.ID, "AAAA1"); err != nil || got.ID != s.ID {
		t.Errorf("by prefix: %v %v", got.ID, err)
	}
	if _, err := db.FindSnapshot(ctx, ws.ID, "aaaa"); !errors.Is(err, ErrAmbiguous) {
		t.Errorf("ambiguous err = %v", err)
	}
	if _, err := db.FindSnapshot(ctx, ws.ID, "aaa"); !errors.Is(err, ErrNotFound) {
		t.Errorf("too-short prefix err = %v", err)
	}
	if _, err := db.FindSnapshot(ctx, ws.ID, "bbbb0000"); !errors.Is(err, ErrNotFound) {
		t.Errorf("other workspace's snapshot was found: %v", err)
	}
}
