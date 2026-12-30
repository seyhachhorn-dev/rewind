package cli

import (
	"errors"
	"fmt"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"github.com/seyhachhorn-dev/rewind/internal/manifest"
)

// errVerifyFailed makes `inspect --verify` exit non-zero without printing a
// second error message; the details are already on stdout.
var errVerifyFailed = errors.New("snapshot integrity check failed")

func newInspectCommand(g *globals) *cobra.Command {
	var showFiles, verify bool
	cmd := &cobra.Command{
		Use:   "inspect <snapshot>",
		Short: "Show details of a snapshot",
		Long: `Show details of a snapshot, identified by name or by an ID prefix of
at least 4 characters.`,
		Example: `  rewind inspect before-ai-agent
  rewind inspect a1b2c3 --files
  rewind inspect before-ai-agent --verify`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			e, err := openWorkspace(cmd.Context(), g)
			if err != nil {
				return err
			}
			defer e.close()

			snap, err := e.findSnapshot(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			m, err := e.engine.Load(snap)
			if err != nil {
				return err
			}

			var b strings.Builder
			fmt.Fprintf(&b, "Snapshot %s\n\n", m.Name)
			fmt.Fprintf(&b, "  ID:       %s\n", m.ID)
			fmt.Fprintf(&b, "  Created:  %s (rewind %s)\n", formatTime(m.CreatedAt), m.Tool)
			fmt.Fprintf(&b, "  Status:   %s\n", m.Status)
			fmt.Fprintf(&b, "  Files:    %d (%s)\n", len(m.Files), formatBytes(m.TotalBytes()))

			if gs := m.Git; gs != nil {
				fmt.Fprintf(&b, "  Git:      %s\n", gitLine(gs))
				if gs.Upstream != "" {
					fmt.Fprintf(&b, "  Upstream: %s (ahead %d, behind %d)\n", gs.Upstream, gs.Ahead, gs.Behind)
				}
				if len(gs.Changes) > 0 {
					b.WriteString("\nGit changes (staged/unstaged):\n")
					for _, c := range gs.Changes {
						line := fmt.Sprintf("  %s%s  %s", c.Staged, c.Unstaged, c.Path)
						if c.OrigRepoPath != "" {
							line += " (from " + c.OrigRepoPath + ")"
						}
						if c.Conflict {
							line += " [conflict]"
						}
						b.WriteString(line + "\n")
					}
				}
			} else {
				b.WriteString("  Git:      not captured\n")
			}

			for name, state := range m.Providers {
				lines := []string{"(captured by a provider this rewind version does not know)"}
				if prov := e.providerByName(name); prov != nil {
					if l, err := prov.Describe(state); err == nil {
						lines = l
					}
				}
				fmt.Fprintf(&b, "\n%s:\n", providerTitle(name))
				for _, l := range lines {
					fmt.Fprintf(&b, "  %s\n", l)
				}
			}

			if len(m.Skipped) > 0 {
				b.WriteString("\nSkipped:\n")
				for _, s := range m.Skipped {
					line := fmt.Sprintf("  %-10s %s", s.Reason, s.Path)
					if s.Detail != "" {
						line += " (" + s.Detail + ")"
					}
					b.WriteString(line + "\n")
				}
			}
			if len(m.Warnings) > 0 {
				b.WriteString("\nWarnings:\n")
				for _, w := range m.Warnings {
					fmt.Fprintf(&b, "  - %s\n", w)
				}
			}
			out := cmd.OutOrStdout()
			fmt.Fprint(out, b.String())

			if showFiles {
				fmt.Fprintln(out, "\nFiles:")
				tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
				for _, f := range m.Files {
					detail := shortHash(f.Hash)
					if f.Type == manifest.TypeSymlink {
						detail = "-> " + f.Target
					}
					flag := ""
					if f.Sensitive {
						flag = "sensitive"
					}
					fmt.Fprintf(tw, "  %s\t%s\t%s\t%s\t%s\n", f.Mode, formatBytes(f.Size), detail, f.Path, flag)
				}
				tw.Flush()
			}

			if verify {
				problems, err := e.engine.Verify(cmd.Context(), m)
				if err != nil {
					return err
				}
				if len(problems) == 0 {
					fmt.Fprintf(out, "\nIntegrity: OK (%d blobs verified)\n", len(m.Blobs()))
					return nil
				}
				fmt.Fprintf(out, "\nIntegrity: FAILED (%d of %d blobs)\n", len(problems), len(m.Blobs()))
				for _, p := range problems {
					fmt.Fprintf(out, "  %s: %v\n", shortHash(p.Hash), p.Err)
				}
				return errVerifyFailed
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&showFiles, "files", false, "list every captured file")
	cmd.Flags().BoolVar(&verify, "verify", false, "re-hash all content to check integrity")
	return cmd
}
