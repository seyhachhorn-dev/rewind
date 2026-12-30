package cli

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/spf13/cobra"
)

var errNotConfirmed = errors.New("deletion requires confirmation: run interactively or pass --yes")

func newDeleteCommand(g *globals) *cobra.Command {
	var yes bool
	cmd := &cobra.Command{
		Use:     "delete <snapshot>",
		Aliases: []string{"rm"},
		Short:   "Delete a snapshot",
		Long: `Delete a snapshot from the index. Content shared with other snapshots is
kept. Disk space used only by this snapshot is reclaimed by garbage
collection, which arrives in a later release.`,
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

			snap, err := e.db.FindSnapshot(cmd.Context(), e.ws.ID, args[0])
			if err != nil {
				return err
			}
			if !yes {
				ok, err := confirm(cmd, fmt.Sprintf("Delete snapshot %q (%s, %s)? [y/N] ", snap.Name, snap.ShortID(), formatTime(snap.CreatedAt)))
				if err != nil {
					return err
				}
				if !ok {
					fmt.Fprintln(cmd.OutOrStdout(), "Aborted.")
					return nil
				}
			}
			l, err := e.engine.Lock(e.ws)
			if err != nil {
				return err
			}
			defer l.Release()
			if err := e.db.DeleteSnapshot(cmd.Context(), snap.ID); err != nil {
				return err
			}
			g.logger.Info("snapshot deleted", "id", snap.ID, "name", snap.Name)
			fmt.Fprintf(cmd.OutOrStdout(), "Deleted snapshot %q (%s)\n", snap.Name, snap.ShortID())
			return nil
		},
	}
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "do not ask for confirmation")
	return cmd
}

// confirm asks a yes/no question. It refuses to guess when stdin is not an
// interactive terminal, so scripts must opt in explicitly with --yes.
func confirm(cmd *cobra.Command, prompt string) (bool, error) {
	in := cmd.InOrStdin()
	if f, ok := in.(*os.File); ok {
		fi, err := f.Stat()
		if err != nil || fi.Mode()&os.ModeCharDevice == 0 {
			return false, errNotConfirmed
		}
	}
	fmt.Fprint(cmd.ErrOrStderr(), prompt)
	line, err := bufio.NewReader(in).ReadString('\n')
	if err != nil && line == "" {
		return false, errNotConfirmed
	}
	answer := strings.ToLower(strings.TrimSpace(line))
	return answer == "y" || answer == "yes", nil
}
