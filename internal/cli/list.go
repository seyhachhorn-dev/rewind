package cli

import (
	"fmt"
	"text/tabwriter"

	"github.com/spf13/cobra"
)

func newListCommand(g *globals) *cobra.Command {
	return &cobra.Command{
		Use:     "list",
		Aliases: []string{"ls"},
		Short:   "List snapshots of the current workspace",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			e, err := openWorkspace(cmd.Context(), g)
			if err != nil {
				return err
			}
			defer e.close()

			snaps, err := e.db.ListSnapshots(cmd.Context(), e.ws.ID)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if len(snaps) == 0 {
				fmt.Fprintln(out, "No snapshots yet. Create one with: rewind save <name>")
				return nil
			}
			tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
			fmt.Fprintln(tw, "ID\tNAME\tCREATED\tFILES\tSIZE\tGIT\tSTATUS\tKIND")
			for _, s := range snaps {
				git := "-"
				if s.GitHead != "" || s.GitBranch != "" {
					git = gitSummary(s.GitBranch, s.GitHead)
				}
				fmt.Fprintf(tw, "%s\t%s\t%s\t%d\t%s\t%s\t%s\t%s\n",
					s.ShortID(), s.Name, formatTime(s.CreatedAt), s.FileCount, formatBytes(s.TotalBytes), git, s.Status, s.Kind)
			}
			return tw.Flush()
		},
	}
}
