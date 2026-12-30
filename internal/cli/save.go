package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/seyhachhorn-dev/rewind/internal/manifest"
	"github.com/seyhachhorn-dev/rewind/internal/provider/docker"
	"github.com/seyhachhorn-dev/rewind/internal/provider/postgres"
	"github.com/seyhachhorn-dev/rewind/internal/snapshot"
)

func newSaveCommand(g *globals) *cobra.Command {
	return &cobra.Command{
		Use:   "save <name>",
		Short: "Save a snapshot of the current workspace",
		Long: `Save a snapshot of the workspace's files and Git state.

Captured: tracked and untracked files, except those excluded by
.rewind/config.yaml or .gitignore; Git branch, HEAD, and staged content.
Never captured by default: files matching snapshot.sensitive (.env, keys).

Files are captured one after another, not atomically. If a file changes
while it is being captured, the snapshot is marked partial.`,
		Example: `  rewind save before-ai-agent
  rewind save pre-migration`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := refuseRoot(); err != nil {
				return err
			}
			e, err := openWorkspace(cmd.Context(), g)
			if err != nil {
				return err
			}
			defer e.close()

			start := time.Now()
			res, err := e.engine.Save(cmd.Context(), e.ws, e.cfg, args[0])
			if err != nil {
				return err
			}
			return printSaveResult(cmd.OutOrStdout(), res, time.Since(start))
		},
	}
}

func printSaveResult(w io.Writer, res snapshot.SaveResult, took time.Duration) error {
	var b strings.Builder
	s, m := res.Snapshot, res.Manifest

	verb := "Saved"
	if s.Status == manifest.StatusPartial {
		verb = "Saved PARTIAL"
	}
	fmt.Fprintf(&b, "%s snapshot %q (%s)\n\n", verb, s.Name, s.ShortID())
	fmt.Fprintf(&b, "  Files:    %d (%s, %s new)\n", s.FileCount, formatBytes(s.TotalBytes), formatBytes(res.NewBytes))
	if m.Git != nil {
		fmt.Fprintf(&b, "  Git:      %s\n", gitLine(m.Git))
	}

	if state, ok := m.Providers[docker.Name]; ok {
		var st docker.State
		if json.Unmarshal(state, &st) == nil {
			fmt.Fprintf(&b, "  Services: %s\n", dockerSummary(st))
		}
	}
	if state, ok := m.Providers[postgres.Name]; ok {
		var st postgres.State
		if json.Unmarshal(state, &st) == nil {
			for _, d := range st.Databases {
				if d.Error != "" {
					fmt.Fprintf(&b, "  Database: %s NOT CAPTURED (see warnings)\n", d.Name)
					continue
				}
				var rows int64
				for _, t := range d.Tables {
					rows += t.Rows
				}
				fmt.Fprintf(&b, "  Database: %s (%d tables, %d rows, %s dump)\n", d.Name, len(d.Tables), rows, formatBytes(d.DumpSize))
			}
		}
	}

	bySkip := map[string][]string{}
	for _, sk := range m.Skipped {
		bySkip[sk.Reason] = append(bySkip[sk.Reason], sk.Path)
	}
	for _, r := range []struct{ reason, label string }{
		{manifest.SkipSensitive, "sensitive"},
		{manifest.SkipTooLarge, "too large"},
		{manifest.SkipSpecial, "special files"},
		{manifest.SkipUnreadable, "unreadable"},
	} {
		if p := bySkip[r.reason]; len(p) > 0 {
			fmt.Fprintf(&b, "  Skipped:  %d %s (%s)\n", len(p), r.label, joinLimited(p, 3))
		}
	}
	var sensitive []string
	for _, f := range m.Files {
		if f.Sensitive {
			sensitive = append(sensitive, f.Path)
		}
	}
	fmt.Fprintf(&b, "  Took:     %s\n", took.Round(time.Millisecond))

	if len(sensitive) > 0 {
		fmt.Fprintf(&b, "\nNote: %d sensitive file(s) were captured because snapshot.include opts them in\n", len(sensitive))
		fmt.Fprintf(&b, "(%s). They are stored UNENCRYPTED in your private data directory;\n", joinLimited(sensitive, 3))
		b.WriteString("encryption arrives in a later release.\n")
	}
	if len(m.Warnings) > 0 {
		b.WriteString("\nWarnings:\n")
		for _, warn := range m.Warnings {
			fmt.Fprintf(&b, "  - %s\n", warn)
		}
	}
	_, err := io.WriteString(w, b.String())
	return err
}

// dockerSummary renders "2 of 3 running (db, cache)".
func dockerSummary(st docker.State) string {
	if !st.DaemonAvailable {
		return fmt.Sprintf("%d in compose file; state unknown (Docker not reachable)", len(st.Services))
	}
	var running []string
	for _, s := range st.Services {
		if s.Running() {
			running = append(running, s.Name)
		}
	}
	out := fmt.Sprintf("%d of %d running", len(running), len(st.Services))
	if len(running) > 0 {
		out += " (" + joinLimited(running, 4) + ")"
	}
	return out
}

func countChanges(g *manifest.Git) (staged, unstaged int) {
	for _, c := range g.Changes {
		if c.Staged != "." {
			staged++
		}
		if c.Unstaged != "." {
			unstaged++
		}
	}
	return staged, unstaged
}
