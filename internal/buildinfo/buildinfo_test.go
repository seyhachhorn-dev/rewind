package buildinfo

import (
	"strings"
	"testing"
)

func TestInfoString(t *testing.T) {
	tests := []struct {
		name string
		info Info
		want string
	}{
		{
			name: "full",
			info: Info{Version: "v0.1.0", Commit: "0123456789abcdef", Date: "2026-12-30T00:00:00Z", GoVersion: "go1.26", Platform: "linux/amd64"},
			want: "rewind v0.1.0 (commit 0123456789ab, built 2026-12-30T00:00:00Z, go1.26, linux/amd64)",
		},
		{
			name: "dirty",
			info: Info{Version: "v0.1.0", Commit: "abc", Modified: true, GoVersion: "go1.26", Platform: "linux/amd64"},
			want: "rewind v0.1.0 (commit abc-dirty, built unknown, go1.26, linux/amd64)",
		},
		{
			name: "no vcs",
			info: Info{Version: "v0.1.0-dev", GoVersion: "go1.26", Platform: "linux/amd64"},
			want: "rewind v0.1.0-dev (commit unknown, built unknown, go1.26, linux/amd64)",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.info.String(); got != tt.want {
				t.Errorf("String() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestGetUsesLinkerVersion(t *testing.T) {
	old := Version
	t.Cleanup(func() { Version = old })
	Version = "v9.9.9"

	if got := Get(); got.Version != "v9.9.9" || !strings.Contains(got.Platform, "/") {
		t.Errorf("Get() = %+v", got)
	}
}
