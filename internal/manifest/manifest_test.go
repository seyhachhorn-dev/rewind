package manifest

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

var (
	hashA = strings.Repeat("a", 64)
	hashB = strings.Repeat("b", 64)
)

func validManifest() *Manifest {
	return &Manifest{
		Format: Format, ID: "id", Name: "n", Status: StatusComplete,
		CreatedAt: time.Date(2026, 12, 30, 0, 0, 0, 0, time.UTC),
		Files: []File{
			{Path: "b.txt", Type: TypeFile, Mode: 0o644, Size: 1, Hash: hashA},
			{Path: "a/link", Type: TypeSymlink, Mode: 0o777, Target: "../b.txt"},
		},
		Git: &Git{Changes: []GitChange{{Path: "b.txt", Staged: "M", Unstaged: ".", IndexHash: hashB}}},
	}
}

func TestRoundTrip(t *testing.T) {
	m := validManifest()
	m.Sort()
	data, err := Encode(m)
	if err != nil {
		t.Fatal(err)
	}
	got, err := Decode(data)
	if err != nil {
		t.Fatal(err)
	}
	if got.Files[0].Path != "a/link" || got.Git.Changes[0].IndexHash != hashB {
		t.Errorf("round trip mismatch: %+v", got)
	}
	if b := got.Blobs(); len(b) != 2 || b[0] != hashA || b[1] != hashB {
		t.Errorf("Blobs() = %v", b)
	}
}

func TestValidateRejects(t *testing.T) {
	tests := map[string]func(m *Manifest){
		"newer format":          func(m *Manifest) { m.Format = Format + 1 },
		"bad status":            func(m *Manifest) { m.Status = "done" },
		"traversal":             func(m *Manifest) { m.Files[1].Path = "../etc/passwd" },
		"absolute":              func(m *Manifest) { m.Files[1].Path = "/etc/passwd" },
		"unclean":               func(m *Manifest) { m.Files[1].Path = "a/./b" },
		"unsorted":              func(m *Manifest) { m.Files[0], m.Files[1] = m.Files[1], m.Files[0] },
		"bad hash":              func(m *Manifest) { m.Files[1].Hash = "../x" },
		"setuid mode":           func(m *Manifest) { m.Files[1].Mode |= 1 << 23 },
		"symlink no tgt":        func(m *Manifest) { m.Files[0].Target = "" },
		"unknown type":          func(m *Manifest) { m.Files[1].Type = "device" },
		"git traversal":         func(m *Manifest) { m.Git.Changes[0].Path = "../x" },
		"git bad hash":          func(m *Manifest) { m.Git.Changes[0].IndexHash = "zz" },
		"skipped absolute":      func(m *Manifest) { m.Skipped = []Skipped{{Path: "/x", Reason: SkipSensitive}} },
		"bad provider":          func(m *Manifest) { m.Providers = map[string]json.RawMessage{"../x": []byte("{}")} },
		"bad provider json":     func(m *Manifest) { m.Providers = map[string]json.RawMessage{"docker": []byte("{")} },
		"orphan provider blobs": func(m *Manifest) { m.ProviderBlobs = map[string][]string{"pg": {hashA}} },
		"bad provider blob": func(m *Manifest) {
			m.Providers = map[string]json.RawMessage{"pg": []byte("{}")}
			m.ProviderBlobs = map[string][]string{"pg": {"../x"}}
		},
	}
	for name, mutate := range tests {
		t.Run(name, func(t *testing.T) {
			m := validManifest()
			m.Sort()
			mutate(m)
			if err := m.Validate(); err == nil {
				t.Error("Validate() succeeded, want error")
			}
		})
	}
}

func TestValidPath(t *testing.T) {
	for _, p := range []string{"a", "a/b", "..a", "a/..b", ".env"} {
		if err := ValidPath(p); err != nil {
			t.Errorf("ValidPath(%q) = %v", p, err)
		}
	}
	for _, p := range []string{"", ".", "..", "../a", "a/../../b", "/a", "a//b", "a/", "a\x00b"} {
		if err := ValidPath(p); err == nil {
			t.Errorf("ValidPath(%q) succeeded", p)
		}
	}
}
