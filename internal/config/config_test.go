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
