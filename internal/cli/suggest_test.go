package cli

import (
	"errors"
	"strings"
	"testing"

	"github.com/seyhachhorn-dev/rewind/internal/storage/metadata"
)

func TestLevenshtein(t *testing.T) {
	tests := []struct {
		a, b string
		want int
	}{
		{"", "", 0}, {"abc", "", 3}, {"kitten", "sitting", 3},
		{"before-bassic-traning", "before-basic-traning", 1},
	}
	for _, tt := range tests {
		if got := levenshtein(tt.a, tt.b); got != tt.want {
			t.Errorf("levenshtein(%q, %q) = %d, want %d", tt.a, tt.b, got, tt.want)
		}
	}
}

func TestSuggestSnapshots(t *testing.T) {
	snaps := []metadata.Snapshot{
		{ID: "fb2352b536f7aaaa", Name: "traning-basic"},
		{ID: "4883faf56f49aaaa", Name: "before-basic-traning"},
		{ID: "1111111111111111", Name: "unrelated"},
	}
	names := func(s []metadata.Snapshot) string {
		var out []string
		for _, x := range s {
			out = append(out, x.Name)
		}
		return strings.Join(out, ",")
	}
	tests := map[string]string{
		"before-bassic-traning": "before-basic-traning", // typo
		"BEFORE-BASIC-TRANING":  "before-basic-traning", // case
		"traning":               "traning-basic,before-basic-traning",
		"zzzzzzzz":              "",
	}
	for ref, want := range tests {
		if got := names(suggestSnapshots(ref, snaps)); got != want {
			t.Errorf("suggest(%q) = %q, want %q", ref, got, want)
		}
	}
}

func TestNotFoundSuggestsName(t *testing.T) {
	initWorkspace(t)
	if _, _, err := run(t, "save", "before-basic-traning"); err != nil {
		t.Fatal(err)
	}
	for _, cmd := range []string{"diff", "inspect", "restore"} {
		_, _, err := run(t, cmd, "before-bassic-traning")
		if !errors.Is(err, metadata.ErrNotFound) {
			t.Fatalf("%s: err = %v, want ErrNotFound", cmd, err)
		}
		if !strings.Contains(err.Error(), `Did you mean "before-basic-traning"`) {
			t.Errorf("%s: no suggestion in %q", cmd, err)
		}
	}
}
