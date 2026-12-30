// Package config defines the per-workspace configuration stored in
// .rewind/config.yaml.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/seyhachhorn-dev/rewind/internal/pathmatch"
)

const (
	// DirName is the per-workspace directory that marks a workspace root.
	DirName = ".rewind"
	// FileName is the configuration file inside DirName.
	FileName = "config.yaml"
	// SchemaVersion is the config format version this binary writes and
	// understands. Bump it only for incompatible changes and add a migration.
	SchemaVersion = 1
)

// Project is the configuration of a single workspace. It contains only
// settings that are safe to commit and share with a team; machine-specific
// state (workspace IDs, snapshot metadata) lives in the user's data directory.
type Project struct {
	Version  int      `yaml:"version"`
	Snapshot Snapshot `yaml:"snapshot"`
	// Databases are captured on every save. Only databases listed here are
	// ever contacted. No passwords: use PGPASSWORD, ~/.pgpass, or container
	// authentication.
	Databases []Database `yaml:"databases,omitempty"`
}

// Database is a local development database to snapshot.
//
// Exactly one of ComposeService (recommended: tools run inside the
// container, matching the server version) or Host must be set. Host must be
// a loopback address or a Unix socket directory; remote hosts are rejected
// so that a production database can never be captured or restored.
type Database struct {
	Name           string `yaml:"name"`                      // rewind's identifier, e.g. "app"
	Type           string `yaml:"type"`                      // "postgres"
	ComposeService string `yaml:"compose_service,omitempty"` // e.g. "db"
	Host           string `yaml:"host,omitempty"`            // localhost, 127.0.0.1, ::1, or /socket/dir
	Port           int    `yaml:"port,omitempty"`            // default 5432
	Database       string `yaml:"database"`                  // database name on the server
	User           string `yaml:"user"`
	// AllowRestore must be true before rewind will replace this database.
	AllowRestore bool `yaml:"allow_restore,omitempty"`
}

// Snapshot controls which files are captured. Pattern matching semantics
// (gitignore-style) are implemented together with snapshot capture.
type Snapshot struct {
	// Exclude lists generated or bulky paths that are never captured.
	Exclude []string `yaml:"exclude"`
	// Sensitive lists paths that may contain secrets. They are never
	// captured unless they also match an entry in Include.
	Sensitive []string `yaml:"sensitive"`
	// Include explicitly opts paths back in. It overrides Exclude,
	// Sensitive, .gitignore, and MaxFileSizeMB.
	Include []string `yaml:"include"`
	// MaxFileSizeMB skips larger files unless they are included. 0 means
	// no limit.
	MaxFileSizeMB int64 `yaml:"max_file_size_mb"`
}

// Default returns the configuration written by `rewind init`.
func Default() Project {
	return Project{
		Version: SchemaVersion,
		Snapshot: Snapshot{
			Exclude: []string{
				".git/", // captured by the Git provider, not as files
				"node_modules/",
				"target/",
				"dist/",
				"build/",
				".venv/",
				"__pycache__/",
				".cache/",
				"coverage/",
			},
			Sensitive: []string{
				".env",
				".env.*",
				"*.pem",
				"*.key",
				"*.p12",
				"*.pfx",
				"id_rsa*",
				"id_ecdsa*",
				"id_ed25519*",
				".netrc",
				".npmrc",
				".pypirc",
				"*.tfstate",
				"*.tfstate.*",
			},
			Include:       []string{},
			MaxFileSizeMB: 100,
		},
	}
}

const header = `# Rewind workspace configuration.
# This file contains no secrets and is safe to commit.
#
# Files ignored by .gitignore are not captured either.
#
# snapshot.exclude           paths never captured (generated or bulky files)
# snapshot.sensitive         paths that may hold secrets; never captured by default
# snapshot.include           explicit opt-ins; overrides everything above
# snapshot.max_file_size_mb  larger files are skipped unless included (0 = no limit)
#
# Patterns: "name" matches at any depth, "dir/" matches directories only,
# "a/b" or "/a" is anchored to the workspace root, "**" spans directories.
# Omitted keys use the built-in defaults; write "sensitive: []" to disable
# the default secret patterns.
#
`

// Marshal renders cfg as YAML with an explanatory header.
func Marshal(cfg Project) ([]byte, error) {
	var buf bytes.Buffer
	buf.WriteString(header)
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(cfg); err != nil {
		return nil, fmt.Errorf("encode config: %w", err)
	}
	if err := enc.Close(); err != nil {
		return nil, fmt.Errorf("encode config: %w", err)
	}
	return buf.Bytes(), nil
}

// Load reads and validates the configuration file at path.
func Load(path string) (Project, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Project{}, err
	}
	cfg, err := Parse(data)
	if err != nil {
		return Project{}, fmt.Errorf("%s: %w", path, err)
	}
	return cfg, nil
}

// Parse decodes and validates configuration bytes. Unknown keys are
// rejected so that typos such as "exlude" fail loudly instead of silently
// capturing files the user meant to exclude.
//
// Omitted keys keep their default values, so deleting a key never silently
// disables a safety default such as the sensitive patterns.
func Parse(data []byte) (Project, error) {
	cfg := Default()
	cfg.Version = 0 // must be stated explicitly
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&cfg); err != nil {
		if errors.Is(err, io.EOF) {
			return Project{}, errors.New("config is empty")
		}
		return Project{}, fmt.Errorf("parse config: %w", err)
	}
	if err := cfg.Validate(); err != nil {
		return Project{}, err
	}
	return cfg, nil
}

// Validate reports whether cfg is usable by this version of rewind.
func (p Project) Validate() error {
	switch {
	case p.Version == 0:
		return errors.New("config is missing required field \"version\"")
	case p.Version > SchemaVersion:
		return fmt.Errorf("config version %d was written by a newer rewind (this binary supports up to %d); upgrade rewind", p.Version, SchemaVersion)
	case p.Version < 0:
		return fmt.Errorf("invalid config version %d", p.Version)
	}
	for field, patterns := range map[string][]string{
		"snapshot.exclude":   p.Snapshot.Exclude,
		"snapshot.sensitive": p.Snapshot.Sensitive,
		"snapshot.include":   p.Snapshot.Include,
	} {
		for i, pat := range patterns {
			if strings.TrimSpace(pat) == "" {
				return fmt.Errorf("%s[%d] is empty", field, i)
			}
		}
		if _, err := pathmatch.Compile(patterns); err != nil {
			return fmt.Errorf("%s: %w", field, err)
		}
	}
	if p.Snapshot.MaxFileSizeMB < 0 {
		return fmt.Errorf("snapshot.max_file_size_mb must be >= 0, got %d", p.Snapshot.MaxFileSizeMB)
	}
	seen := map[string]bool{}
	for i, db := range p.Databases {
		if err := db.validate(); err != nil {
			return fmt.Errorf("databases[%d]: %w", i, err)
		}
		if seen[db.Name] {
			return fmt.Errorf("databases[%d]: duplicate name %q", i, db.Name)
		}
		seen[db.Name] = true
	}
	return nil
}

// Identifiers are restricted to a safe character set. They end up in SQL
// statements and command lines, so this rules out injection entirely
// rather than relying on quoting alone.
var (
	identRE = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_-]{0,62}$`)
	nameRE  = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}$`)
)

func (d Database) validate() error {
	switch {
	case !nameRE.MatchString(d.Name):
		return fmt.Errorf("name %q must be 1-32 lowercase letters, digits, '_' or '-'", d.Name)
	case d.Type != "postgres":
		return fmt.Errorf("%s: type %q is not supported (supported: postgres)", d.Name, d.Type)
	case !identRE.MatchString(d.Database):
		return fmt.Errorf("%s: database %q must be a plain identifier (letters, digits, '_', '-')", d.Name, d.Database)
	case !identRE.MatchString(d.User):
		return fmt.Errorf("%s: user %q must be a plain identifier", d.Name, d.User)
	case d.Port < 0 || d.Port > 65535:
		return fmt.Errorf("%s: invalid port %d", d.Name, d.Port)
	case (d.ComposeService == "") == (d.Host == ""):
		return fmt.Errorf("%s: set exactly one of compose_service or host", d.Name)
	case d.ComposeService != "" && !identRE.MatchString(d.ComposeService):
		return fmt.Errorf("%s: invalid compose_service %q", d.Name, d.ComposeService)
	case d.Host != "" && !IsLocalHost(d.Host):
		return fmt.Errorf("%s: host %q is not local; rewind only connects to localhost, 127.0.0.1, ::1, or a Unix socket directory", d.Name, d.Host)
	case d.Database == "postgres" || d.Database == "template0" || d.Database == "template1":
		return fmt.Errorf("%s: refusing to snapshot the %q system database", d.Name, d.Database)
	}
	return nil
}

// IsLocalHost reports whether host is a loopback address or an absolute
// Unix socket directory. Hostnames other than "localhost" are rejected
// without DNS resolution, so a misconfigured /etc/hosts or DNS entry cannot
// redirect rewind to a remote server.
func IsLocalHost(host string) bool {
	switch host {
	case "localhost", "127.0.0.1", "::1":
		return true
	}
	return strings.HasPrefix(host, "/") && !strings.Contains(host, "..")
}
