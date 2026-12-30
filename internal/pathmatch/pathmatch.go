// Package pathmatch implements the gitignore-like patterns used in
// .rewind/config.yaml.
//
// Supported syntax (a deliberate subset of gitignore):
//
//	name        matches a file or directory with this name at any depth
//	dir/        trailing slash: matches directories only
//	a/b, /a     a slash anywhere but the end anchors the pattern to the
//	            workspace root (a leading slash is optional)
//	*, ?, [..]  wildcards within one path segment (path.Match syntax)
//	**          matches zero or more whole segments, e.g. **/secrets/*.json
//
// Negation ("!pattern") is not supported; use snapshot.include instead.
package pathmatch

import (
	"fmt"
	"path"
	"strings"
)

type pattern struct {
	raw      string
	segs     []string // anchored patterns: split on "/"
	base     string   // unanchored patterns: matched against the last segment
	anchored bool
	dirOnly  bool
}

// Set is a compiled list of patterns.
type Set struct {
	patterns []pattern
}

// Compile parses patterns, returning an error for malformed globs.
func Compile(patterns []string) (*Set, error) {
	s := &Set{}
	for _, raw := range patterns {
		p := pattern{raw: raw}
		body := strings.TrimSpace(raw)
		if strings.HasPrefix(body, "!") {
			return nil, fmt.Errorf("pattern %q: negation is not supported; use snapshot.include", raw)
		}
		if strings.HasSuffix(body, "/") {
			p.dirOnly = true
			body = strings.TrimRight(body, "/")
		}
		if strings.Contains(body, "/") {
			p.anchored = true
			body = strings.TrimPrefix(body, "/")
			p.segs = strings.Split(body, "/")
		} else {
			p.base = body
		}
		if body == "" {
			return nil, fmt.Errorf("pattern %q is empty", raw)
		}
		// path.Match reports malformed patterns only when it reaches them;
		// matching against each segment forces a full parse.
		for _, seg := range append(p.segs, p.base) {
			if seg == "" || seg == "**" {
				continue
			}
			if _, err := path.Match(seg, ""); err != nil {
				return nil, fmt.Errorf("pattern %q: %w", raw, err)
			}
		}
		s.patterns = append(s.patterns, p)
	}
	return s, nil
}

// MustCompile is Compile for patterns known to be valid.
func MustCompile(patterns []string) *Set {
	s, err := Compile(patterns)
	if err != nil {
		panic(err)
	}
	return s
}

// Match reports whether rel (a clean, slash-separated path relative to the
// workspace root) matches any pattern. isDir says whether rel is a directory.
func (s *Set) Match(rel string, isDir bool) bool {
	for _, p := range s.patterns {
		if p.dirOnly && !isDir {
			continue
		}
		if p.anchored {
			if matchSegs(p.segs, strings.Split(rel, "/")) {
				return true
			}
		} else if ok, _ := path.Match(p.base, path.Base(rel)); ok {
			return true
		}
	}
	return false
}

// CouldMatchBelow reports whether an anchored pattern might match something
// inside directory rel. Scanners use it to decide whether an excluded
// directory must still be walked to find explicitly included paths.
// Unanchored patterns return false: an include like ".env" does not force
// walking every excluded directory looking for one.
func (s *Set) CouldMatchBelow(rel string) bool {
	dir := strings.Split(rel, "/")
	for _, p := range s.patterns {
		if !p.anchored {
			continue
		}
		if prefixCouldMatch(p.segs, dir) {
			return true
		}
	}
	return false
}

func prefixCouldMatch(pat, dir []string) bool {
	for i, d := range dir {
		if i >= len(pat) {
			return false
		}
		if pat[i] == "**" {
			return true
		}
		if ok, _ := path.Match(pat[i], d); !ok {
			return false
		}
	}
	return len(pat) > len(dir)
}

func matchSegs(pat, name []string) bool {
	for len(pat) > 0 {
		if pat[0] == "**" {
			pat = pat[1:]
			if len(pat) == 0 {
				return true
			}
			for i := 0; i <= len(name); i++ {
				if matchSegs(pat, name[i:]) {
					return true
				}
			}
			return false
		}
		if len(name) == 0 {
			return false
		}
		if ok, _ := path.Match(pat[0], name[0]); !ok {
			return false
		}
		pat, name = pat[1:], name[1:]
	}
	return len(name) == 0
}

// Literal returns an anchored pattern that matches exactly the path rel,
// escaping any glob metacharacters in it.
func Literal(rel string) string {
	var b strings.Builder
	b.WriteByte('/')
	for _, c := range rel {
		switch c {
		case '*', '?', '[', '\\':
			b.WriteByte('\\')
		}
		b.WriteRune(c)
	}
	return b.String()
}
