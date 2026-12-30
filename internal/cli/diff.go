package cli

import (
	"fmt"
	"io"
	"strings"

	"github.com/spf13/cobra"

	"github.com/seyhachhorn-dev/rewind/internal/diff"
	"github.com/seyhachhorn-dev/rewind/internal/manifest"
	"github.com/seyhachhorn-dev/rewind/internal/provider"
	"github.com/seyhachhorn-dev/rewind/internal/provider/docker"
	"github.com/seyhachhorn-dev/rewind/internal/provider/postgres"
	"github.com/seyhachhorn-dev/rewind/internal/snapshot"
)

func newDiffCommand(g *globals) *cobra.Command {
	var summaryOnly bool
	cmd := &cobra.Command{
		Use:   "diff <snapshot>",
		Short: "Compare the workspace with a snapshot",
		Long: `Show how the current workspace differs from a snapshot: created,
modified, and deleted files, permission changes, and Git branch/HEAD drift.

Only paths are shown, never file contents, so secrets are not displayed.`,
		Example: `  rewind diff before-ai-agent
  rewind diff before-ai-agent --summary`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			e, err := openWorkspace(ctx, g)
			if err != nil {
				return err
			}
			defer e.close()

			snap, err := e.findSnapshot(ctx, args[0])
			if err != nil {
				return err
			}
			m, err := e.engine.Load(snap)
			if err != nil {
				return err
			}
			rules, repo, warnings, err := snapshot.Rules(ctx, e.ws.Root, e.cfg)
			if err != nil {
				return err
			}
			res, err := diff.Compare(ctx, e.ws.Root, rules, m)
			if err != nil {
				return err
			}
			type section struct {
				title   string
				changes []provider.Change
			}
			var sections []section
			for name, state := range m.Providers {
				prov := e.providerByName(name)
				if prov == nil {
					continue
				}
				changes, err := prov.Diff(ctx, e.providerEnv(), state)
				if err != nil {
					warnings = append(warnings, fmt.Sprintf("%s: could not compare: %v", name, err))
					continue
				}
				if len(changes) > 0 {
					sections = append(sections, section{providerTitle(name), changes})
				}
			}

			var drift []string
			if repo != nil && m.Git != nil {
				if cur, err := repo.Status(ctx); err == nil {
					drift = diff.GitDrift(m.Git, cur)
				}
			}

			var b strings.Builder
			fmt.Fprintf(&b, "WORKSPACE DIFF  %s (%s) → current\n\n", snap.Name, snap.ShortID())
			if len(res.Changes) == 0 && len(drift) == 0 && len(sections) == 0 {
				b.WriteString("No differences.\n")
			} else {
				writeSummary(&b, res.Changes)
				for _, sec := range sections {
					fmt.Fprintf(&b, "%s:\n", sec.title)
					for _, c := range sec.changes {
						fmt.Fprintf(&b, "  %s: %s\n", c.Subject, c.Detail)
					}
					b.WriteString("\n")
				}
				if len(drift) > 0 {
					b.WriteString("Git:\n")
					for _, d := range drift {
						fmt.Fprintf(&b, "  %s\n", d)
					}
					b.WriteString("\n")
				}
				if !summaryOnly && len(res.Changes) > 0 {
					b.WriteString("Changes:\n")
					for _, c := range res.Changes {
						fmt.Fprintf(&b, "  %s\n", describeChange(c))
					}
				}
			}
			writeDiffNotes(&b, res, warnings)
			_, err = io.WriteString(cmd.OutOrStdout(), b.String())
			return err
		},
	}
	cmd.Flags().BoolVar(&summaryOnly, "summary", false, "show only the per-category summary")
	return cmd
}

func writeSummary(b *strings.Builder, changes []diff.Change) {
	type counts struct{ created, modified, deleted, other int }
	by := map[diff.Category]*counts{}
	for _, c := range changes {
		cat := diff.Classify(c.Path)
		if by[cat] == nil {
			by[cat] = &counts{}
		}
		switch c.Kind {
		case diff.Created:
			by[cat].created++
		case diff.Modified:
			by[cat].modified++
		case diff.Deleted:
			by[cat].deleted++
		default:
			by[cat].other++
		}
	}
	for _, cat := range diff.Categories {
		n := by[cat]
		if n == nil {
			continue
		}
		var parts []string
		for _, p := range []struct {
			n     int
			label string
		}{{n.modified, "modified"}, {n.created, "created"}, {n.deleted, "deleted"}, {n.other, "mode/type changed"}} {
			if p.n > 0 {
				parts = append(parts, fmt.Sprintf("%d %s %s", p.n, plural(p.n, "file", "files"), p.label))
			}
		}
		fmt.Fprintf(b, "%s:\n  %s\n\n", cat, strings.Join(parts, ", "))
	}
}

func describeChange(c diff.Change) string {
	switch c.Kind {
	case diff.Created:
		return "A  " + c.Path
	case diff.Deleted:
		return "D  " + c.Path
	case diff.Modified:
		if c.Snapshot.Type == manifest.TypeSymlink {
			return fmt.Sprintf("M  %s (link %s → %s)", c.Path, c.Snapshot.Target, c.Current.Target)
		}
		return "M  " + c.Path
	case diff.Mode:
		return fmt.Sprintf("m  %s (mode %o → %o)", c.Path, c.Snapshot.Mode, c.Current.Mode)
	case diff.Type:
		return fmt.Sprintf("T  %s (%s → %s)", c.Path, c.Snapshot.Type, c.Current.Type)
	}
	return "?  " + c.Path
}

func writeDiffNotes(b *strings.Builder, res diff.Result, warnings []string) {
	if len(res.NotComparable) > 0 {
		fmt.Fprintf(b, "\nNot comparable (skipped when the snapshot was taken): %s\n", joinLimited(res.NotComparable, 5))
	}
	if len(res.Unreadable) > 0 {
		var p []string
		for _, s := range res.Unreadable {
			p = append(p, s.Path)
		}
		fmt.Fprintf(b, "\nUnreadable now: %s\n", joinLimited(p, 5))
	}
	for _, w := range warnings {
		fmt.Fprintf(b, "\nWarning: %s\n", w)
	}
}

func providerTitle(name string) string {
	switch name {
	case docker.Name:
		return "Docker services"
	case postgres.Name:
		return "Databases"
	}
	return name
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}
