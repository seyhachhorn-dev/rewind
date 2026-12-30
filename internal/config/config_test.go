package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestDefaultRoundTrip(t *testing.T) {
	want := Default()
	data, err := Marshal(want)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(data), "# Rewind workspace configuration.") {
		t.Errorf("missing header:\n%s", data)
	}
	got, err := Parse(data)
	if err != nil {
		t.Fatalf("Parse(Marshal(Default())): %v\n%s", err, data)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("round trip mismatch:\n got %+v\nwant %+v", got, want)
	}
}

func TestDefaultTreatsDotEnvAsSensitive(t *testing.T) {
	cfg := Default()
	for _, want := range []string{".env", ".env.*"} {
		found := false
		for _, p := range cfg.Snapshot.Sensitive {
			if p == want {
				found = true
			}
		}
		if !found {
			t.Errorf("default sensitive patterns missing %q", want)
		}
	}
	if len(cfg.Snapshot.Include) != 0 {
		t.Errorf("default include must be empty (explicit opt-in only), got %v", cfg.Snapshot.Include)
	}
}

func TestParseErrors(t *testing.T) {
	tests := []struct {
		name    string
		yaml    string
		wantErr string
	}{
		{"empty", "", "empty"},
		{"missing version", "snapshot: {}\n", "missing required field"},
		{"future version", "version: 99\n", "newer rewind"},
		{"negative version", "version: -1\n", "invalid config version"},
		{"unknown top-level key", "version: 1\nsnapshots: {}\n", "snapshots"},
		{"typo in nested key", "version: 1\nsnapshot:\n  exlude: [a]\n", "exlude"},
		{"empty pattern", "version: 1\nsnapshot:\n  exclude: [\"  \"]\n", "snapshot.exclude[0] is empty"},
		{"wrong type", "version: one\n", "parse config"},
		{"bad glob", "version: 1\nsnapshot:\n  include: [\"[x\"]\n", "snapshot.include"},
		{"negation", "version: 1\nsnapshot:\n  exclude: [\"!a\"]\n", "negation"},
		{"negative size", "version: 1\nsnapshot:\n  max_file_size_mb: -1\n", "max_file_size_mb"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Parse([]byte(tt.yaml))
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("Parse() error = %v, want containing %q", err, tt.wantErr)
			}
		})
	}
}

func TestLoad(t *testing.T) {
	path := filepath.Join(t.TempDir(), FileName)
	if err := os.WriteFile(path, []byte("version: 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Version != 1 {
		t.Errorf("Version = %d", cfg.Version)
	}

	if _, err := Load(filepath.Join(t.TempDir(), "missing.yaml")); !os.IsNotExist(err) {
		t.Errorf("Load(missing) error = %v, want not-exist", err)
	}
}

func TestParseKeepsDefaultsForOmittedKeys(t *testing.T) {
	cfg, err := Parse([]byte("version: 1\nsnapshot:\n  exclude: [tmp/]\n"))
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(cfg.Snapshot.Exclude, []string{"tmp/"}) {
		t.Errorf("Exclude = %v, want replaced list", cfg.Snapshot.Exclude)
	}
	if !reflect.DeepEqual(cfg.Snapshot.Sensitive, Default().Snapshot.Sensitive) {
		t.Errorf("Sensitive = %v, want defaults when omitted", cfg.Snapshot.Sensitive)
	}
	if cfg.Snapshot.MaxFileSizeMB != 100 {
		t.Errorf("MaxFileSizeMB = %d, want default 100", cfg.Snapshot.MaxFileSizeMB)
	}

	cfg, err = Parse([]byte("version: 1\nsnapshot:\n  sensitive: []\n"))
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Snapshot.Sensitive) != 0 {
		t.Errorf("explicit empty list not honored: %v", cfg.Snapshot.Sensitive)
	}
}

func TestDatabaseValidation(t *testing.T) {
	ok := func(extra string) string {
		return "version: 1\ndatabases:\n  - name: app\n    type: postgres\n    database: app_dev\n    user: postgres\n" + extra
	}
	good := []string{
		ok("    compose_service: db\n"),
		ok("    host: localhost\n    port: 5433\n"),
		ok("    host: 127.0.0.1\n"),
		ok("    host: /var/run/postgresql\n    allow_restore: true\n"),
	}
	for _, y := range good {
		if _, err := Parse([]byte(y)); err != nil {
			t.Errorf("valid config rejected: %v\n%s", err, y)
		}
	}
	bad := map[string]string{
		"remote host":       ok("    host: db.prod.example.com\n"),
		"remote ip":         ok("    host: 10.0.0.5\n"),
		"neither":           ok(""),
		"both":              ok("    host: localhost\n    compose_service: db\n"),
		"password field":    ok("    compose_service: db\n    password: hunter2\n"),
		"injection in name": "version: 1\ndatabases:\n  - name: app\n    type: postgres\n    database: \"x; DROP DATABASE y\"\n    user: u\n    host: localhost\n",
		"system db":         "version: 1\ndatabases:\n  - name: app\n    type: postgres\n    database: postgres\n    user: u\n    host: localhost\n",
		"wrong type":        "version: 1\ndatabases:\n  - name: app\n    type: mysql\n    database: d\n    user: u\n    host: localhost\n",
		"socket traversal":  ok("    host: /tmp/../etc\n"),
		"duplicate": "version: 1\ndatabases:\n" +
			"  - {name: a, type: postgres, database: d, user: u, host: localhost}\n" +
			"  - {name: a, type: postgres, database: e, user: u, host: localhost}\n",
	}
	for name, y := range bad {
		if _, err := Parse([]byte(y)); err == nil {
			t.Errorf("%s: invalid config accepted", name)
		}
	}
}
