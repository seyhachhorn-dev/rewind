package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/seyhachhorn-dev/rewind/internal/config"
	"github.com/seyhachhorn-dev/rewind/internal/provider"
	"github.com/seyhachhorn-dev/rewind/internal/storage/blob"
)

var appDB = config.Database{Name: "app", Type: "postgres", ComposeService: "db", Database: "app_dev", User: "postgres", AllowRestore: true}

// fake scripts client tool behavior and records every SQL statement.
type fake struct {
	serverVersion string
	dumpTool      string
	restoreTool   string
	dump          string
	tables        string // psql \gexec output
	failRestore   bool
	failDump      bool
	exists        bool
	closed        bool     // the database refuses connections
	databases     []string // names present in pg_database
	sql           []string
}

func (f *fake) run(_ context.Context, _ string, _ config.Database, tool string, args []string, stdin io.Reader, stdout io.Writer) error {
	switch {
	case len(args) == 1 && args[0] == "--version":
		v := f.dumpTool
		if tool == "pg_restore" {
			v = f.restoreTool
		}
		fmt.Fprintln(stdout, v)
	case tool == "pg_dump":
		if f.failDump {
			stdout.Write([]byte("partial"))
			return errors.New("pg_dump: connection lost")
		}
		stdout.Write([]byte(f.dump))
	case tool == "pg_restore":
		io.Copy(io.Discard, stdin)
		if f.failRestore {
			return errors.New("pg_restore: error: relation already exists")
		}
	case tool == "psql" && stdin != nil: // \gexec table script
		fmt.Fprint(stdout, f.tables)
	case tool == "psql":
		q := args[len(args)-1]
		f.sql = append(f.sql, q)
		switch {
		case q == "SHOW server_version":
			if f.closed {
				return errors.New(`psql: error: FATAL:  database "app_dev" is not currently accepting connections`)
			}
			fmt.Fprintln(stdout, f.serverVersion)
		case strings.HasPrefix(q, "SELECT datname FROM pg_database"):
			fmt.Fprintln(stdout, strings.Join(f.databases, "\n"))
		case q == "SHOW server_version_num":
			fmt.Fprintln(stdout, "170002")
		case strings.HasPrefix(q, "SELECT pg_encoding_to_char"):
			if f.exists {
				fmt.Fprintln(stdout, "UTF8|en_US.utf8|en_US.utf8|postgres")
			}
		}
	}
	return nil
}

func newFake() *fake {
	return &fake{
		serverVersion: "17.2", dumpTool: "pg_dump (PostgreSQL) 17.2", restoreTool: "pg_restore (PostgreSQL) 17.2",
		dump: "PGDMP-fake-dump", tables: "public.users\t3\npublic.orders\t10\n", exists: true,
		databases: []string{"app_dev"},
	}
}

func env(t *testing.T) provider.Env {
	t.Helper()
	store, err := blob.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return provider.Env{Root: t.TempDir(), Blobs: store, Logger: slog.New(slog.DiscardHandler)}
}

func TestCapture(t *testing.T) {
	e := env(t)
	c, err := NewWithRunner([]config.Database{appDB}, newFake().run).Capture(context.Background(), e)
	if err != nil {
		t.Fatal(err)
	}
	st, _ := decodeState(c.State)
	d := st.Databases[0]
	if d.Error != "" || d.ServerVersion != "17.2" || len(d.Tables) != 2 || d.Tables[1].Rows != 10 {
		t.Fatalf("state = %+v", d)
	}
	if len(c.Blobs) != 1 || c.Blobs[0] != d.DumpHash {
		t.Fatalf("blobs = %v", c.Blobs)
	}
	if data, _ := e.Blobs.ReadAll(d.DumpHash); string(data) != "PGDMP-fake-dump" {
		t.Errorf("stored dump = %q", data)
	}
}

func TestCaptureFailedDumpStoresNothing(t *testing.T) {
	e := env(t)
	f := newFake()
	f.failDump = true
	c, err := NewWithRunner([]config.Database{appDB}, f.run).Capture(context.Background(), e)
	if err != nil {
		t.Fatal(err)
	}
	st, _ := decodeState(c.State)
	if st.Databases[0].Error == "" || len(c.Blobs) != 0 || len(c.Warnings) != 1 || !strings.Contains(c.Warnings[0], "not captured") {
		t.Errorf("state=%+v blobs=%v warnings=%v", st.Databases[0], c.Blobs, c.Warnings)
	}
}

func TestCaptureRefusesOlderPgDump(t *testing.T) {
	f := newFake()
	f.dumpTool = "pg_dump (PostgreSQL) 14.11"
	c, _ := NewWithRunner([]config.Database{appDB}, f.run).Capture(context.Background(), env(t))
	st, _ := decodeState(c.State)
	if !strings.Contains(st.Databases[0].Error, "older than the server") {
		t.Errorf("error = %q", st.Databases[0].Error)
	}
}

func TestPlanRestoreGates(t *testing.T) {
	ctx := context.Background()
	snapState := func(dbs ...DBState) json.RawMessage {
		data, _ := json.Marshal(State{Databases: dbs})
		return data
	}
	captured := DBState{Name: "app", Database: "app_dev", DumpHash: strings.Repeat("a", 64), DumpTool: "pg_dump (PostgreSQL) 17.2"}

	notAllowed := appDB
	notAllowed.AllowRestore = false
	tests := map[string]struct {
		dbs       []config.Database
		state     json.RawMessage
		fake      func(*fake)
		wantSteps int
		wantNote  string
	}{
		"allowed":        {[]config.Database{appDB}, snapState(captured), nil, 1, ""},
		"not allowed":    {[]config.Database{notAllowed}, snapState(captured), nil, 0, "allow_restore: true"},
		"not configured": {nil, snapState(captured), nil, 0, "no longer configured"},
		"not captured":   {[]config.Database{appDB}, snapState(DBState{Name: "app", Error: "boom"}), nil, 0, "was not captured"},
		"old pg_restore": {[]config.Database{appDB}, snapState(captured), func(f *fake) { f.restoreTool = "pg_restore (PostgreSQL) 16.1" }, 0, "newer pg_restore"},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			f := newFake()
			if tt.fake != nil {
				tt.fake(f)
			}
			plan, err := NewWithRunner(tt.dbs, f.run).PlanRestore(ctx, env(t), tt.state)
			if err != nil {
				t.Fatal(err)
			}
			if len(plan.Steps) != tt.wantSteps {
				t.Errorf("steps = %v", plan.Steps)
			}
			if tt.wantNote != "" && (len(plan.Notes) == 0 || !strings.Contains(plan.Notes[0], tt.wantNote)) {
				t.Errorf("notes = %v, want %q", plan.Notes, tt.wantNote)
			}
		})
	}
}

func restoreStep(t *testing.T, e provider.Env) provider.Step {
	t.Helper()
	ref, _ := e.Blobs.Put(strings.NewReader("PGDMP"))
	want, _ := json.Marshal([]Table{{"public.users", 3}, {"public.orders", 10}})
	return provider.Step{Provider: Name, Action: ActionRestore, Subject: "app", Target: ref.Hash, Data: want}
}

func TestRestoreSwapSequence(t *testing.T) {
	e := env(t)
	f := newFake()
	res := NewWithRunner([]config.Database{appDB}, f.run).Apply(context.Background(), e, []provider.Step{restoreStep(t, e)})
	if res[0].Err != nil {
		t.Fatal(res[0].Err)
	}
	joined := strings.Join(f.sql, "\n")
	order := []string{
		`DROP DATABASE IF EXISTS "app_dev_rewind_tmp" WITH (FORCE)`,
		`CREATE DATABASE "app_dev_rewind_tmp" TEMPLATE template0 ENCODING 'UTF8'`,
		`ALTER DATABASE "app_dev" ALLOW_CONNECTIONS false`,
		`pg_terminate_backend`,
		`ALTER DATABASE "app_dev" RENAME TO "app_dev_rewind_old"`,
		`ALTER DATABASE "app_dev_rewind_tmp" RENAME TO "app_dev"`,
		`DROP DATABASE IF EXISTS "app_dev_rewind_old" WITH (FORCE)`,
	}
	pos := 0
	for _, want := range order {
		i := strings.Index(joined[pos:], want)
		if i < 0 {
			t.Fatalf("statement %q missing or out of order in:\n%s", want, joined)
		}
		pos += i + len(want)
	}
}

func TestFailedRestoreNeverTouchesOriginal(t *testing.T) {
	e := env(t)
	f := newFake()
	f.failRestore = true
	res := NewWithRunner([]config.Database{appDB}, f.run).Apply(context.Background(), e, []provider.Step{restoreStep(t, e)})
	if res[0].Err == nil || !strings.Contains(res[0].Err.Error(), "app_dev was not changed") {
		t.Fatalf("err = %v", res[0].Err)
	}
	for _, q := range f.sql {
		if strings.Contains(q, `"app_dev"`) && !strings.HasPrefix(q, "SELECT") {
			t.Errorf("original database touched after failed pg_restore: %s", q)
		}
	}
	if last := f.sql[len(f.sql)-1]; !strings.Contains(last, `DROP DATABASE IF EXISTS "app_dev_rewind_tmp"`) {
		t.Errorf("temporary database not cleaned up; last statement: %s", last)
	}
}

func TestVerifyDetectsMismatch(t *testing.T) {
	e := env(t)
	f := newFake()
	f.tables = "public.users\t3\n" // orders missing after restore
	res := NewWithRunner([]config.Database{appDB}, f.run).Apply(context.Background(), e, []provider.Step{restoreStep(t, e)})
	if res[0].Err == nil || !strings.Contains(res[0].Err.Error(), "public.orders dropped") {
		t.Errorf("err = %v", res[0].Err)
	}
}

func TestApplyRequiresAllowRestore(t *testing.T) {
	e := env(t)
	db := appDB
	db.AllowRestore = false
	f := newFake()
	res := NewWithRunner([]config.Database{db}, f.run).Apply(context.Background(), e, []provider.Step{restoreStep(t, e)})
	if res[0].Err == nil || len(f.sql) != 0 {
		t.Errorf("err=%v sql=%v", res[0].Err, f.sql)
	}
}

func TestHelpers(t *testing.T) {
	for in, want := range map[string]int{"17.2": 17, "16.4 (Debian 16.4-1)": 16, "pg_dump (PostgreSQL) 17.2": 17, "9.6.24": 9, "x": 0} {
		if got := major(in); got != want {
			t.Errorf("major(%q) = %d, want %d", in, got, want)
		}
	}
	if got := derivedName(strings.Repeat("x", 63), "_rewind_tmp"); len(got) != 63 || !strings.HasSuffix(got, "_rewind_tmp") {
		t.Errorf("derivedName = %q (%d)", got, len(got))
	}
	if quoteIdent(`a"b`) != `"a""b"` || quoteLiteral("it's") != `'it''s'` {
		t.Error("quoting")
	}
	got := compareTables(
		[]Table{{"public.a", 1}, {"public.b", 2}},
		[]Table{{"public.a", 5}, {"public.c", 0}},
	)
	want := "table public.a: 1 → 5 rows|table public.b dropped (had 2 rows)|table public.c created (0 rows)"
	if strings.Join(got, "|") != want {
		t.Errorf("compareTables = %q", got)
	}
}

// assertOrder checks that each statement appears in sql, in this order.
func assertOrder(t *testing.T, sql []string, order ...string) {
	t.Helper()
	joined := strings.Join(sql, "\n")
	pos := 0
	for _, want := range order {
		i := strings.Index(joined[pos:], want)
		if i < 0 {
			t.Fatalf("statement %q missing or out of order in:\n%s", want, joined)
		}
		pos += i + len(want)
	}
}

func TestCaptureRepairsInterruptedSwap(t *testing.T) {
	// A restore was killed after renaming app_dev away and before renaming
	// the temporary database into place.
	f := newFake()
	f.databases = []string{"app_dev_rewind_old"}
	c, err := NewWithRunner([]config.Database{appDB}, f.run).Capture(context.Background(), env(t))
	if err != nil {
		t.Fatal(err)
	}
	assertOrder(t, f.sql,
		`ALTER DATABASE "app_dev_rewind_old" RENAME TO "app_dev"`,
		`ALTER DATABASE "app_dev" ALLOW_CONNECTIONS true`,
		`SHOW server_version`,
	)
	if len(c.Warnings) != 1 || !strings.Contains(c.Warnings[0], "interrupted") || strings.Contains(c.Warnings[0], "not captured") {
		t.Errorf("warnings = %v", c.Warnings)
	}
	if st, _ := decodeState(c.State); st.Databases[0].Error != "" {
		t.Errorf("capture failed after repair: %s", st.Databases[0].Error)
	}
}

func TestNoRepairWhenOriginalExists(t *testing.T) {
	// Both exist: the swap completed and only the final DROP was missed.
	// The current database must be left alone.
	f := newFake()
	f.databases = []string{"app_dev", "app_dev_rewind_old"}
	c, _ := NewWithRunner([]config.Database{appDB}, f.run).Capture(context.Background(), env(t))
	for _, q := range f.sql {
		if strings.Contains(q, "RENAME") || strings.Contains(q, "ALLOW_CONNECTIONS") {
			t.Errorf("unexpected repair statement: %s", q)
		}
	}
	if len(c.Warnings) != 0 {
		t.Errorf("warnings = %v", c.Warnings)
	}
}

func TestRestoreRepairsBeforeDroppingLeftovers(t *testing.T) {
	e := env(t)
	f := newFake()
	f.databases = []string{"app_dev_rewind_old"}
	NewWithRunner([]config.Database{appDB}, f.run).Apply(context.Background(), e, []provider.Step{restoreStep(t, e)})
	// The rename back must come before any DROP of the old database;
	// otherwise the cleanup would destroy the only copy of the original.
	assertOrder(t, f.sql,
		`ALTER DATABASE "app_dev_rewind_old" RENAME TO "app_dev"`,
		`DROP DATABASE IF EXISTS "app_dev_rewind_old"`,
	)
}

func TestClosedDatabaseExplainsFix(t *testing.T) {
	f := newFake()
	f.closed = true
	c, _ := NewWithRunner([]config.Database{appDB}, f.run).Capture(context.Background(), env(t))
	st, _ := decodeState(c.State)
	if !strings.Contains(st.Databases[0].Error, `ALTER DATABASE "app_dev" ALLOW_CONNECTIONS true`) {
		t.Errorf("error = %q", st.Databases[0].Error)
	}
	for _, q := range f.sql {
		if strings.Contains(q, "ALLOW_CONNECTIONS") {
			t.Error("rewind re-enabled connections it did not disable")
		}
	}
}

// startPostgres runs a throwaway postgres:17-alpine Compose project with
// database app_dev and returns its env and a psql helper. It skips the test
// if Docker or the image is unavailable (it never pulls).
func startPostgres(t *testing.T) (provider.Env, func(database, sql string) string) {
	t.Helper()
	if testing.Short() {
		t.Skip("short mode")
	}
	if err := exec.Command("docker", "image", "inspect", "postgres:17-alpine").Run(); err != nil {
		t.Skip("docker or postgres:17-alpine not available")
	}
	e := env(t)
	project := fmt.Sprintf("rewindpg%d%d", os.Getpid(), time.Now().UnixNano()%1000)
	os.WriteFile(filepath.Join(e.Root, "compose.yaml"), []byte(fmt.Sprintf(`name: %s
services:
  db:
    image: postgres:17-alpine
    environment:
      POSTGRES_PASSWORD: test-only
      POSTGRES_DB: app_dev
    healthcheck:
      test: ["CMD", "pg_isready", "-U", "postgres", "-d", "app_dev"]
      interval: 1s
`, project)), 0o644)
	t.Cleanup(func() {
		cmd := exec.Command("docker", "compose", "down", "--volumes", "--timeout", "1")
		cmd.Dir = e.Root
		cmd.Run()
	})
	up := exec.Command("docker", "compose", "up", "-d", "--pull", "never", "--wait")
	up.Dir = e.Root
	if out, err := up.CombinedOutput(); err != nil {
		t.Fatalf("compose up: %v\n%s", err, out)
	}
	psql := func(database, sql string) string {
		t.Helper()
		cmd := exec.Command("docker", "compose", "exec", "-T", "db", "psql", "-U", "postgres", "-d", database, "-At", "-v", "ON_ERROR_STOP=1", "-c", sql)
		cmd.Dir = e.Root
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("psql %q: %v\n%s", sql, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	return e, psql
}

func TestRealPostgresInterruptedSwap(t *testing.T) {
	e, psql := startPostgres(t)
	ctx := context.Background()
	psql("app_dev", "CREATE TABLE users (id int); INSERT INTO users SELECT generate_series(1, 42)")

	// Recreate the exact state of a restore killed between its renames.
	psql("postgres", `ALTER DATABASE app_dev ALLOW_CONNECTIONS false`)
	psql("postgres", `ALTER DATABASE app_dev RENAME TO app_dev_rewind_old`)

	p := New([]config.Database{appDB})
	c, err := p.Capture(ctx, e)
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Warnings) != 1 || !strings.Contains(c.Warnings[0], "interrupted") {
		t.Fatalf("warnings = %v", c.Warnings)
	}
	if got := psql("app_dev", "SELECT count(*) FROM users"); got != "42" {
		t.Errorf("users = %s, want 42", got)
	}
	if got := psql("postgres", "SELECT count(*) FROM pg_database WHERE datname LIKE '%rewind%'"); got != "0" {
		t.Errorf("leftover rewind databases: %s", got)
	}
	st, _ := decodeState(c.State)
	if st.Databases[0].Error != "" || len(st.Databases[0].Tables) != 1 {
		t.Errorf("capture after repair = %+v", st.Databases[0])
	}
}

// TestRealPostgres runs a full capture → change → restore cycle against a
// real PostgreSQL container. It runs only if Docker is reachable and the
// postgres:17-alpine image is already present (it never pulls).
func TestRealPostgres(t *testing.T) {
	if testing.Short() {
		t.Skip("short mode")
	}
	if err := exec.Command("docker", "image", "inspect", "postgres:17-alpine").Run(); err != nil {
		t.Skip("docker or postgres:17-alpine not available")
	}
	ctx := context.Background()
	e := env(t)
	project := fmt.Sprintf("rewindpg%d", os.Getpid())
	os.WriteFile(filepath.Join(e.Root, "compose.yaml"), []byte(fmt.Sprintf(`name: %s
services:
  db:
    image: postgres:17-alpine
    environment:
      POSTGRES_PASSWORD: test-only
      POSTGRES_DB: app_dev
    healthcheck:
      test: ["CMD", "pg_isready", "-U", "postgres", "-d", "app_dev"]
      interval: 1s
`, project)), 0o644)
	compose := func(args ...string) {
		t.Helper()
		cmd := exec.Command("docker", append([]string{"compose"}, args...)...)
		cmd.Dir = e.Root
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("docker compose %v: %v\n%s", args, err, out)
		}
	}
	t.Cleanup(func() {
		cmd := exec.Command("docker", "compose", "down", "--volumes", "--timeout", "1")
		cmd.Dir = e.Root
		cmd.Run()
	})
	compose("up", "-d", "--pull", "never", "--wait")
	psql := func(sql string) string {
		t.Helper()
		cmd := exec.Command("docker", "compose", "exec", "-T", "db", "psql", "-U", "postgres", "-d", "app_dev", "-At", "-v", "ON_ERROR_STOP=1", "-c", sql)
		cmd.Dir = e.Root
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("psql %q: %v\n%s", sql, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	psql("CREATE TABLE users (id serial PRIMARY KEY, email text NOT NULL)")
	psql("INSERT INTO users (email) VALUES ('a@x'), ('b@x'), ('c@x')")

	p := New([]config.Database{appDB})
	c, err := p.Capture(ctx, e)
	if err != nil || len(c.Warnings) > 0 {
		t.Fatalf("capture: %v %v", err, c.Warnings)
	}

	// A "migration" goes wrong: new table, deleted rows, altered schema.
	psql("CREATE TABLE audit (id int)")
	psql("DELETE FROM users WHERE id > 1")
	psql("ALTER TABLE users ADD COLUMN broken int")

	changes, err := p.Diff(ctx, e, c.State)
	if err != nil || len(changes) != 2 {
		t.Fatalf("diff = %v, %v", changes, err)
	}

	// An open connection must not block the restore.
	holder := exec.Command("docker", "compose", "exec", "-T", "db", "psql", "-U", "postgres", "-d", "app_dev", "-c", "SELECT pg_sleep(30)")
	holder.Dir = e.Root
	holder.Start()
	defer holder.Process.Kill()
	time.Sleep(500 * time.Millisecond)

	plan, err := p.PlanRestore(ctx, e, c.State)
	if err != nil || len(plan.Steps) != 1 {
		t.Fatalf("plan = %+v, %v", plan, err)
	}
	for _, r := range p.Apply(ctx, e, plan.Steps) {
		if r.Err != nil {
			t.Fatalf("restore: %v", r.Err)
		}
	}
	if got := psql("SELECT count(*) FROM users"); got != "3" {
		t.Errorf("users = %s, want 3", got)
	}
	if got := psql("SELECT count(*) FROM information_schema.columns WHERE table_name = 'users' AND column_name = 'broken'"); got != "0" {
		t.Error("schema change was not rolled back")
	}
	if got := psql("SELECT count(*) FROM pg_tables WHERE tablename = 'audit'"); got != "0" {
		t.Error("table created after the snapshot still exists")
	}
	if got := psql("SELECT count(*) FROM pg_database WHERE datname LIKE '%rewind%'"); got != "0" {
		t.Errorf("leftover rewind databases: %s", got)
	}
	if changes, _ := p.Diff(ctx, e, c.State); len(changes) != 0 {
		t.Errorf("diff after restore = %v", changes)
	}
}
