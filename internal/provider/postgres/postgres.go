// Package postgres snapshots and restores local PostgreSQL databases with
// pg_dump and pg_restore.
//
// Only databases listed in .rewind/config.yaml are contacted, and the
// config only accepts local targets (a Compose service, or a loopback host
// or Unix socket). For Compose services the client tools run inside the
// container, so their version always matches the server.
//
// Restore never overwrites a database in place. It restores into a
// temporary database and, only if pg_restore succeeds, swaps it in by
// renaming. If anything fails before the swap, the original is untouched.
package postgres

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/seyhachhorn-dev/rewind/internal/config"
	"github.com/seyhachhorn-dev/rewind/internal/provider"
)

// Name is the provider's manifest key.
const Name = "postgres"

// State is the captured state of all configured databases.
type State struct {
	Databases []DBState `json:"databases"`
}

// DBState describes one captured database.
type DBState struct {
	Name          string  `json:"name"`     // rewind identifier from config
	Database      string  `json:"database"` // server-side database name
	Target        string  `json:"target"`   // e.g. "compose service db"
	ServerVersion string  `json:"server_version,omitempty"`
	DumpTool      string  `json:"dump_tool,omitempty"` // e.g. "pg_dump (PostgreSQL) 17.2"
	DumpHash      string  `json:"dump_hash,omitempty"`
	DumpSize      int64   `json:"dump_size,omitempty"`
	Tables        []Table `json:"tables,omitempty"`
	Error         string  `json:"error,omitempty"` // set if the database was not captured
}

// Table is a table and its exact row count at capture time.
type Table struct {
	Name string `json:"name"` // schema-qualified
	Rows int64  `json:"rows"`
}

// Runner runs a PostgreSQL client tool (pg_dump, pg_restore, psql) against
// db. stdin and stdout may be nil. Errors include the tool's stderr.
type Runner func(ctx context.Context, root string, db config.Database, tool string, args []string, stdin io.Reader, stdout io.Writer) error

// Provider is the PostgreSQL provider.
type Provider struct {
	dbs []config.Database
	run Runner
}

// New returns a provider for the configured databases.
func New(dbs []config.Database) *Provider { return &Provider{dbs: dbs, run: execRunner} }

// NewWithRunner returns a provider with a custom runner (for tests).
func NewWithRunner(dbs []config.Database, r Runner) *Provider { return &Provider{dbs: dbs, run: r} }

// Name implements provider.Provider.
func (p *Provider) Name() string { return Name }

// Detect implements provider.Provider: the provider applies whenever
// databases are configured. It never contacts a server.
func (p *Provider) Detect(context.Context, provider.Env) (bool, error) {
	return len(p.dbs) > 0, nil
}

func target(db config.Database) string {
	if db.ComposeService != "" {
		return "compose service " + db.ComposeService
	}
	port := db.Port
	if port == 0 {
		port = 5432
	}
	if strings.HasPrefix(db.Host, "/") {
		return fmt.Sprintf("socket %s (port %d)", db.Host, port)
	}
	return fmt.Sprintf("%s:%d", db.Host, port)
}

// Capture implements provider.Provider. Each database is captured
// independently; a failure is recorded in its state and as a warning
// without affecting the others.
func (p *Provider) Capture(ctx context.Context, env provider.Env) (provider.Captured, error) {
	var out provider.Captured
	var st State
	for _, db := range p.dbs {
		if repaired, err := p.recoverInterrupted(ctx, env, db); err != nil {
			out.Warnings = append(out.Warnings, fmt.Sprintf("%s: could not check for an interrupted restore: %v", db.Name, firstLine(err.Error())))
		} else if repaired {
			out.Warnings = append(out.Warnings, fmt.Sprintf("%s: an earlier restore was interrupted; renamed %s back to %s (no data was lost)",
				db.Name, derivedName(db.Database, "_rewind_old"), db.Database))
		}
		ds, err := p.captureOne(ctx, env, db)
		if err != nil {
			ds.Error = err.Error()
			out.Warnings = append(out.Warnings, fmt.Sprintf("%s: not captured: %v", db.Name, err))
		} else {
			out.Blobs = append(out.Blobs, ds.DumpHash)
		}
		st.Databases = append(st.Databases, ds)
	}
	data, err := json.Marshal(st)
	out.State = data
	return out, err
}

func (p *Provider) captureOne(ctx context.Context, env provider.Env, db config.Database) (DBState, error) {
	ds := DBState{Name: db.Name, Database: db.Database, Target: target(db)}
	ver, err := p.query(ctx, env, db, db.Database, "SHOW server_version")
	if err != nil {
		if strings.Contains(err.Error(), "not currently accepting connections") {
			// Restore disables connections right before the swap. If it was
			// interrupted in that window, the database stays closed. Rewind
			// cannot tell that apart from a deliberate setting, so it says
			// how to fix it instead of changing it.
			return ds, fmt.Errorf("%s does not accept connections; if an interrupted rewind restore caused this, run: ALTER DATABASE %s ALLOW_CONNECTIONS true",
				db.Database, quoteIdent(db.Database))
		}
		return ds, err
	}
	ds.ServerVersion = ver
	tool, err := p.toolVersion(ctx, env, db, "pg_dump")
	if err != nil {
		return ds, err
	}
	ds.DumpTool = tool
	if major(tool) < major(ver) {
		return ds, fmt.Errorf("pg_dump %d is older than the server (%d); a dump would be unreliable. Install a newer pg_dump or use compose_service", major(tool), major(ver))
	}
	if ds.Tables, err = p.tables(ctx, env, db, db.Database); err != nil {
		return ds, err
	}

	// Stream the dump straight into the blob store. A failing pg_dump
	// closes the pipe with an error, so no partial dump is ever stored.
	pr, pw := io.Pipe()
	go func() {
		err := p.run(ctx, env.Root, db, "pg_dump", []string{"--format=custom", "--dbname=" + db.Database}, nil, pw)
		pw.CloseWithError(err)
	}()
	ref, err := env.Blobs.Put(pr)
	pr.Close()
	if err != nil {
		return ds, fmt.Errorf("pg_dump: %w", err)
	}
	ds.DumpHash, ds.DumpSize = ref.Hash, ref.Size
	return ds, nil
}

// tablesScript lists user tables and their exact row counts. \gexec runs
// each generated SELECT; %I quotes identifiers safely.
const tablesScript = `SELECT format('SELECT %L, count(*) FROM %I.%I', n.nspname || '.' || c.relname, n.nspname, c.relname)
FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
WHERE c.relkind IN ('r', 'p')
  AND n.nspname NOT IN ('pg_catalog', 'information_schema')
  AND n.nspname NOT LIKE 'pg_toast%'
ORDER BY 1
\gexec
`

func (p *Provider) tables(ctx context.Context, env provider.Env, db config.Database, database string) ([]Table, error) {
	var out bytes.Buffer
	args := []string{"-X", "-q", "-v", "ON_ERROR_STOP=1", "-At", "-F", "\t", "--dbname=" + database, "-f", "-"}
	if err := p.run(ctx, env.Root, db, "psql", args, strings.NewReader(tablesScript), &out); err != nil {
		return nil, err
	}
	return parseTables(out.String())
}

func parseTables(s string) ([]Table, error) {
	var tables []Table
	for _, line := range strings.Split(strings.TrimSpace(s), "\n") {
		if line == "" {
			continue
		}
		name, count, ok := strings.Cut(line, "\t")
		if !ok {
			return nil, fmt.Errorf("unexpected psql output %q", line)
		}
		n, err := strconv.ParseInt(count, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("unexpected row count in %q", line)
		}
		tables = append(tables, Table{Name: name, Rows: n})
	}
	return tables, nil
}

// query runs a single SQL statement with psql and returns trimmed output.
func (p *Provider) query(ctx context.Context, env provider.Env, db config.Database, database, sql string) (string, error) {
	var out bytes.Buffer
	args := []string{"-X", "-q", "-v", "ON_ERROR_STOP=1", "-At", "--dbname=" + database, "-c", sql}
	if err := p.run(ctx, env.Root, db, "psql", args, nil, &out); err != nil {
		return "", err
	}
	return strings.TrimSpace(out.String()), nil
}

func (p *Provider) toolVersion(ctx context.Context, env provider.Env, db config.Database, tool string) (string, error) {
	var out bytes.Buffer
	if err := p.run(ctx, env.Root, db, tool, []string{"--version"}, nil, &out); err != nil {
		return "", err
	}
	return strings.TrimSpace(out.String()), nil
}

var majorRE = regexp.MustCompile(`(\d+)(?:\.\d+)?`)

// major extracts the major version from "17.2", "16.4 (Debian ...)", or
// "pg_dump (PostgreSQL) 17.2". It returns 0 if none is found.
func major(v string) int {
	if i := strings.LastIndex(v, ") "); i >= 0 {
		v = v[i+2:]
	}
	m := majorRE.FindStringSubmatch(v)
	if m == nil {
		return 0
	}
	n, _ := strconv.Atoi(m[1])
	return n
}

func decodeState(data json.RawMessage) (*State, error) {
	var st State
	if err := json.Unmarshal(data, &st); err != nil {
		return nil, fmt.Errorf("decode postgres state: %w", err)
	}
	return &st, nil
}

// Describe implements provider.Provider.
func (p *Provider) Describe(data json.RawMessage) ([]string, error) {
	st, err := decodeState(data)
	if err != nil {
		return nil, err
	}
	var lines []string
	for _, d := range st.Databases {
		if d.Error != "" {
			lines = append(lines, fmt.Sprintf("%s (%s via %s): NOT CAPTURED: %s", d.Name, d.Database, d.Target, d.Error))
			continue
		}
		var rows int64
		for _, t := range d.Tables {
			rows += t.Rows
		}
		lines = append(lines, fmt.Sprintf("%s (%s via %s): PostgreSQL %s, %d tables, %d rows, %s dump",
			d.Name, d.Database, d.Target, d.ServerVersion, len(d.Tables), rows, formatBytes(d.DumpSize)))
	}
	return lines, nil
}

// Diff implements provider.Provider by comparing table lists and exact row
// counts. Updates that do not change row counts are not visible here.
func (p *Provider) Diff(ctx context.Context, env provider.Env, data json.RawMessage) ([]provider.Change, error) {
	st, err := decodeState(data)
	if err != nil {
		return nil, err
	}
	var out []provider.Change
	for _, snap := range st.Databases {
		subject := "database " + snap.Name
		db, ok := p.config(snap.Name)
		switch {
		case !ok:
			out = append(out, provider.Change{Subject: subject, Detail: "no longer configured in .rewind/config.yaml"})
			continue
		case snap.Error != "":
			continue // nothing to compare against
		}
		cur, err := p.tables(ctx, env, db, db.Database)
		if err != nil {
			out = append(out, provider.Change{Subject: subject, Detail: "could not inspect: " + firstLine(err.Error())})
			continue
		}
		for _, d := range compareTables(snap.Tables, cur) {
			out = append(out, provider.Change{Subject: subject, Detail: d})
		}
	}
	return out, nil
}

func compareTables(snap, cur []Table) []string {
	before := map[string]int64{}
	for _, t := range snap {
		before[t.Name] = t.Rows
	}
	after := map[string]int64{}
	for _, t := range cur {
		after[t.Name] = t.Rows
	}
	var out []string
	for _, t := range snap {
		n, ok := after[t.Name]
		switch {
		case !ok:
			out = append(out, fmt.Sprintf("table %s dropped (had %d rows)", t.Name, t.Rows))
		case n != t.Rows:
			out = append(out, fmt.Sprintf("table %s: %d → %d rows", t.Name, t.Rows, n))
		}
	}
	for _, t := range cur {
		if _, ok := before[t.Name]; !ok {
			out = append(out, fmt.Sprintf("table %s created (%d rows)", t.Name, t.Rows))
		}
	}
	return out
}

func (p *Provider) config(name string) (config.Database, bool) {
	for _, db := range p.dbs {
		if db.Name == name {
			return db, true
		}
	}
	return config.Database{}, false
}

// ActionRestore replaces a database with a snapshot's dump.
const ActionRestore = "restore"

// PlanRestore implements provider.Restorer.
func (p *Provider) PlanRestore(ctx context.Context, env provider.Env, data json.RawMessage) (provider.Plan, error) {
	var plan provider.Plan
	st, err := decodeState(data)
	if err != nil {
		return plan, err
	}
	for _, snap := range st.Databases {
		db, ok := p.config(snap.Name)
		switch {
		case snap.Error != "" || snap.DumpHash == "":
			plan.Notes = append(plan.Notes, fmt.Sprintf("%s was not captured in this snapshot; left as it is", snap.Name))
			continue
		case !ok:
			plan.Notes = append(plan.Notes, fmt.Sprintf("%s is no longer configured; left as it is", snap.Name))
			continue
		case !db.AllowRestore:
			plan.Notes = append(plan.Notes, fmt.Sprintf("%s: restore not allowed; set allow_restore: true for it in .rewind/config.yaml", snap.Name))
			continue
		}
		if tool, err := p.toolVersion(ctx, env, db, "pg_restore"); err != nil {
			plan.Notes = append(plan.Notes, fmt.Sprintf("%s: could not check pg_restore version: %s", snap.Name, firstLine(err.Error())))
		} else if major(tool) < major(snap.DumpTool) {
			plan.Notes = append(plan.Notes, fmt.Sprintf("%s: the dump was made with %q but pg_restore is %q; a newer pg_restore is required", snap.Name, snap.DumpTool, tool))
			continue
		}
		expected, _ := json.Marshal(snap.Tables)
		plan.Steps = append(plan.Steps, provider.Step{
			Provider: Name, Action: ActionRestore, Subject: snap.Name, Target: snap.DumpHash, Data: expected,
			Detail: fmt.Sprintf("replace %s with the snapshot (%d %s); open connections will be closed", db.Database, len(snap.Tables), plural(len(snap.Tables), "table", "tables")),
		})
	}
	return plan, nil
}

// Apply implements provider.Restorer.
func (p *Provider) Apply(ctx context.Context, env provider.Env, steps []provider.Step) []provider.Result {
	var results []provider.Result
	for _, s := range steps {
		r := provider.Result{Step: s}
		db, ok := p.config(s.Subject)
		switch {
		case s.Action != ActionRestore:
			r.Err = fmt.Errorf("unknown postgres action %q", s.Action)
		case !ok || !db.AllowRestore:
			r.Err = fmt.Errorf("%s is not configured with allow_restore: true", s.Subject)
		default:
			var want []Table
			if err := json.Unmarshal(s.Data, &want); err != nil {
				r.Err = fmt.Errorf("invalid restore step: %w", err)
			} else {
				r.Err = p.restore(ctx, env, db, s.Target, want)
			}
		}
		results = append(results, r)
	}
	return results
}

// restore replaces db with the dump in blob hash:
//
//  1. create an empty temporary database with the original's encoding,
//     locale, and owner;
//  2. pg_restore into it in a single transaction, stopping at the first
//     error (the original is untouched if this fails);
//  3. block new connections to the original, close existing ones, and
//     rename original → old, temporary → original (rolled back on error);
//  4. drop the old database (its content is in the recovery snapshot);
//  5. verify table names and row counts against the snapshot.
func (p *Provider) restore(ctx context.Context, env provider.Env, db config.Database, hash string, want []Table) error {
	tmp := derivedName(db.Database, "_rewind_tmp")
	old := derivedName(db.Database, "_rewind_old")
	maint := "postgres"
	sql := func(stmt string) (string, error) { return p.query(ctx, env, db, maint, stmt) }

	verStr, err := sql("SHOW server_version_num")
	if err != nil {
		return err
	}
	ver, _ := strconv.Atoi(verStr)
	force := ""
	if ver >= 130000 {
		force = " WITH (FORCE)"
	}

	// Roll back an interrupted swap before cleaning up, or the cleanup
	// below would drop the only live copy of the original database.
	if _, err := p.recoverInterrupted(ctx, env, db); err != nil {
		return err
	}

	// Leftovers from an interrupted earlier restore. With the original back
	// in place, an existing old database is a completed restore's previous
	// version (saved in that restore's recovery snapshot), and an existing
	// temporary database is an unfinished pg_restore.
	for _, name := range []string{tmp, old} {
		if _, err := sql("DROP DATABASE IF EXISTS " + quoteIdent(name) + force); err != nil {
			return err
		}
	}

	props, err := sql("SELECT pg_encoding_to_char(encoding) || '|' || datcollate || '|' || datctype || '|' || pg_get_userbyid(datdba) FROM pg_database WHERE datname = " + quoteLiteral(db.Database))
	if err != nil {
		return err
	}
	exists := props != ""
	create := "CREATE DATABASE " + quoteIdent(tmp) + " TEMPLATE template0"
	if exists {
		f := strings.SplitN(props, "|", 4)
		if len(f) == 4 {
			create += fmt.Sprintf(" ENCODING %s LC_COLLATE %s LC_CTYPE %s OWNER %s",
				quoteLiteral(f[0]), quoteLiteral(f[1]), quoteLiteral(f[2]), quoteIdent(f[3]))
		}
	} else {
		create += " OWNER " + quoteIdent(db.User)
	}
	if _, err := sql(create); err != nil {
		return fmt.Errorf("create temporary database: %w", err)
	}
	dropTmp := func() { sql("DROP DATABASE IF EXISTS " + quoteIdent(tmp) + force) }

	dump, err := env.Blobs.Open(hash)
	if err != nil {
		dropTmp()
		return err
	}
	err = p.run(ctx, env.Root, db, "pg_restore",
		[]string{"--exit-on-error", "--single-transaction", "--dbname=" + tmp}, dump, nil)
	dump.Close()
	if err != nil {
		dropTmp()
		return fmt.Errorf("pg_restore failed; %s was not changed: %w", db.Database, err)
	}

	if exists {
		if _, err := sql("ALTER DATABASE " + quoteIdent(db.Database) + " ALLOW_CONNECTIONS false"); err != nil {
			dropTmp()
			return err
		}
		allow := func() { sql("ALTER DATABASE " + quoteIdent(db.Database) + " ALLOW_CONNECTIONS true") }
		if _, err := sql("SELECT count(pg_terminate_backend(pid)) FROM pg_stat_activity WHERE datname = " + quoteLiteral(db.Database) + " AND pid <> pg_backend_pid()"); err != nil {
			allow()
			dropTmp()
			return err
		}
		if _, err := sql("ALTER DATABASE " + quoteIdent(db.Database) + " RENAME TO " + quoteIdent(old)); err != nil {
			allow()
			dropTmp()
			return fmt.Errorf("could not take %s offline (is something still connected?); it was not changed: %w", db.Database, err)
		}
		if _, err := sql("ALTER DATABASE " + quoteIdent(tmp) + " RENAME TO " + quoteIdent(db.Database)); err != nil {
			// Roll back: put the original back where it was.
			sql("ALTER DATABASE " + quoteIdent(old) + " RENAME TO " + quoteIdent(db.Database))
			allow()
			dropTmp()
			return fmt.Errorf("swap failed; %s was put back: %w", db.Database, err)
		}
		if _, err := sql("DROP DATABASE IF EXISTS " + quoteIdent(old) + force); err != nil {
			env.Logger.Warn("could not drop previous database", "name", old, "err", err)
		}
	} else if _, err := sql("ALTER DATABASE " + quoteIdent(tmp) + " RENAME TO " + quoteIdent(db.Database)); err != nil {
		dropTmp()
		return err
	}

	return p.verify(ctx, env, db, want)
}

// verify compares the restored database's tables and row counts with the
// snapshot's.
func (p *Provider) verify(ctx context.Context, env provider.Env, db config.Database, want []Table) error {
	got, err := p.tables(ctx, env, db, db.Database)
	if err != nil {
		return fmt.Errorf("restored, but could not verify: %w", err)
	}
	if diffs := compareTables(want, got); len(diffs) > 0 {
		return fmt.Errorf("restored, but verification found differences: %s", strings.Join(diffs, "; "))
	}
	return nil
}

// recoverInterrupted rolls back a restore that was interrupted between its
// two renames (original → <db>_rewind_old, temporary → original). That
// sequence is the only way the original can be missing while
// <db>_rewind_old exists, so renaming it back restores exactly the
// pre-restore state; it is not destructive. It reports whether a repair
// was made.
func (p *Provider) recoverInterrupted(ctx context.Context, env provider.Env, db config.Database) (bool, error) {
	old := derivedName(db.Database, "_rewind_old")
	out, err := p.query(ctx, env, db, "postgres",
		"SELECT datname FROM pg_database WHERE datname IN ("+quoteLiteral(db.Database)+", "+quoteLiteral(old)+")")
	if err != nil {
		return false, err
	}
	names := strings.Fields(out)
	if slices.Contains(names, db.Database) || !slices.Contains(names, old) {
		return false, nil
	}
	if _, err := p.query(ctx, env, db, "postgres", "ALTER DATABASE "+quoteIdent(old)+" RENAME TO "+quoteIdent(db.Database)); err != nil {
		return false, fmt.Errorf("found %s from an interrupted restore but could not rename it back to %s: %w", old, db.Database, err)
	}
	// Restore disabled connections before renaming; undo that too.
	if _, err := p.query(ctx, env, db, "postgres", "ALTER DATABASE "+quoteIdent(db.Database)+" ALLOW_CONNECTIONS true"); err != nil {
		return true, fmt.Errorf("renamed %s back to %s but could not re-enable connections: %w", old, db.Database, err)
	}
	env.Logger.Warn("repaired interrupted database restore", "database", db.Database, "from", old)
	return true, nil
}

// derivedName appends suffix to name, truncating name so the result fits
// PostgreSQL's 63-byte identifier limit.
func derivedName(name, suffix string) string {
	if len(name)+len(suffix) > 63 {
		name = name[:63-len(suffix)]
	}
	return name + suffix
}

func quoteIdent(s string) string   { return `"` + strings.ReplaceAll(s, `"`, `""`) + `"` }
func quoteLiteral(s string) string { return `'` + strings.ReplaceAll(s, `'`, `''`) + `'` }

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}

func formatBytes(n int64) string {
	switch {
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KiB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%d B", n)
}

// execRunner runs client tools either inside the Compose service container
// or locally against a loopback host or Unix socket.
func execRunner(ctx context.Context, root string, db config.Database, tool string, args []string, stdin io.Reader, stdout io.Writer) error {
	var cmd *exec.Cmd
	if db.ComposeService != "" {
		if err := localDocker(ctx); err != nil {
			return err
		}
		full := []string{"compose", "exec", "-T", db.ComposeService, tool}
		if tool != "pg_dump" && tool != "pg_restore" && tool != "psql" {
			return fmt.Errorf("unsupported tool %q", tool)
		}
		if !slices.Contains(args, "--version") {
			full = append(full, "--username="+db.User)
		}
		cmd = exec.CommandContext(ctx, "docker", append(full, args...)...)
		cmd.Dir = root
	} else {
		if !config.IsLocalHost(db.Host) { // defense in depth; config validation already checks
			return fmt.Errorf("refusing non-local host %q", db.Host)
		}
		full := args
		if !slices.Contains(args, "--version") {
			port := db.Port
			if port == 0 {
				port = 5432
			}
			full = append([]string{"--host=" + db.Host, "--port=" + strconv.Itoa(port), "--username=" + db.User, "--no-password"}, args...)
		}
		cmd = exec.CommandContext(ctx, tool, full...)
		cmd.Dir = root
		cmd.Env = append(os.Environ(), "PGCONNECT_TIMEOUT=5")
	}
	if cmd.Env == nil {
		cmd.Env = os.Environ()
	}
	cmd.Env = append(cmd.Env, "LC_ALL=C")
	var stderr bytes.Buffer
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, stdout, &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return fmt.Errorf("%s: %s", tool, msg)
	}
	return nil
}

var (
	dockerCheckOnce sync.Once
	dockerCheckErr  error
)

// localDocker refuses to run when the Docker CLI targets a remote daemon
// (DOCKER_HOST or a docker context): a "compose service" there is not a
// local development database.
func localDocker(ctx context.Context) error {
	dockerCheckOnce.Do(func() {
		host := os.Getenv("DOCKER_HOST")
		if host == "" {
			out, err := exec.CommandContext(ctx, "docker", "context", "inspect", "--format", "{{.Endpoints.docker.Host}}").Output()
			if err != nil {
				dockerCheckErr = fmt.Errorf("could not determine the Docker endpoint: %w", err)
				return
			}
			host = strings.TrimSpace(string(out))
		}
		if !strings.HasPrefix(host, "unix://") {
			dockerCheckErr = fmt.Errorf("docker targets %q, which is not a local daemon; refusing to touch databases through it", host)
		}
	})
	return dockerCheckErr
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}
