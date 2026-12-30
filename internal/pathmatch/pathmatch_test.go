package pathmatch

import "testing"

func TestMatch(t *testing.T) {
	tests := []struct {
		pattern string
		path    string
		isDir   bool
		want    bool
	}{
		// unanchored names match at any depth
		{".env", ".env", false, true},
		{".env", "services/api/.env", false, true},
		{".env.*", ".env.local", false, true},
		{".env.*", ".env", false, false},
		{"*.pem", "certs/server.pem", false, true},
		{"id_rsa*", "keys/id_rsa.pub", false, true},
		// directory-only patterns
		{"node_modules/", "node_modules", true, true},
		{"node_modules/", "web/node_modules", true, true},
		{"node_modules/", "node_modules", false, false},
		// anchored patterns
		{"config/local.yaml", "config/local.yaml", false, true},
		{"config/local.yaml", "x/config/local.yaml", false, false},
		{"/build/", "build", true, true},
		{"/build/", "src/build", true, false},
		{"src/*.go", "src/main.go", false, true},
		{"src/*.go", "src/pkg/main.go", false, false},
		// double star
		{"**/secrets/*.json", "secrets/a.json", false, true},
		{"**/secrets/*.json", "deep/er/secrets/a.json", false, true},
		{"docs/**", "docs/a/b.md", false, true},
		{"a/**/z", "a/z", false, true},
		{"a/**/z", "a/b/c/z", false, true},
		{"a/**/z", "a/b/c/y", false, false},
	}
	for _, tt := range tests {
		s := MustCompile([]string{tt.pattern})
		if got := s.Match(tt.path, tt.isDir); got != tt.want {
			t.Errorf("%q.Match(%q, dir=%v) = %v, want %v", tt.pattern, tt.path, tt.isDir, got, tt.want)
		}
	}
}

func TestCouldMatchBelow(t *testing.T) {
	tests := []struct {
		pattern string
		dir     string
		want    bool
	}{
		{"node_modules/my-patched-pkg/index.js", "node_modules", true},
		{"node_modules/my-patched-pkg/index.js", "node_modules/my-patched-pkg", true},
		{"node_modules/my-patched-pkg/index.js", "node_modules/other", false},
		{"build/**", "build", true},
		{"**/x", "anything", true},
		{".env", "node_modules", false}, // unanchored never forces a walk
		{"build", "build", false},       // matches the dir itself, nothing below
	}
	for _, tt := range tests {
		s := MustCompile([]string{tt.pattern})
		if got := s.CouldMatchBelow(tt.dir); got != tt.want {
			t.Errorf("%q.CouldMatchBelow(%q) = %v, want %v", tt.pattern, tt.dir, got, tt.want)
		}
	}
}

func TestCompileErrors(t *testing.T) {
	for _, p := range []string{"!keep.txt", "[unclosed", "/", "  "} {
		if _, err := Compile([]string{p}); err == nil {
			t.Errorf("Compile(%q) succeeded, want error", p)
		}
	}
}

func TestLiteral(t *testing.T) {
	for _, p := range []string{"a.txt", "dir/[draft] *notes?.md", `back\slash`, "top"} {
		s := MustCompile([]string{Literal(p)})
		if !s.Match(p, false) {
			t.Errorf("Literal(%q) does not match itself", p)
		}
		if s.Match("x/"+p, false) {
			t.Errorf("Literal(%q) is not anchored", p)
		}
	}
	if MustCompile([]string{Literal("*.go")}).Match("main.go", false) {
		t.Error("metacharacters were not escaped")
	}
}
