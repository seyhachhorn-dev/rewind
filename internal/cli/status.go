package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/seyhachhorn-dev/rewind/internal/provider/docker"
	"github.com/seyhachhorn-dev/rewind/internal/provider/git"
)

func newStatusCommand(g *globals) *cobra.Command {
	return &cobra.Command{
		Use:   "status",
		Short: "Show the current workspace and its latest snapshot",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			e, err := openWorkspace(ctx, g)
			if err != nil {
				return err
			}
			defer e.close()

			var b strings.Builder
			fmt.Fprintf(&b, "Workspace: %s\n", e.ws.Root)

			repo, err := git.Open(ctx, e.ws.Root)
			switch {
			case errors.Is(err, git.ErrNotRepo):
				b.WriteString("Git:       not a Git repository\n")
			case err != nil:
				fmt.Fprintf(&b, "Git:       unavailable (%v)\n", err)
			default:
				st, err := repo.Status(ctx)
				if err != nil {
					fmt.Fprintf(&b, "Git:       unavailable (%v)\n", err)
				} else {
					fmt.Fprintf(&b, "Git:       %s\n", gitLine(st))
				}
			}

			if ok, _ := docker.New().Detect(ctx, e.providerEnv()); ok {
				if data, _, err := docker.New().Capture(ctx, e.providerEnv()); err != nil {
					fmt.Fprintf(&b, "Services:  unavailable (%v)\n", err)
				} else {
					var st docker.State
					json.Unmarshal(data, &st)
					fmt.Fprintf(&b, "Services:  %s\n", dockerSummary(st))
				}
			}

			snaps, err := e.db.ListSnapshots(ctx, e.ws.ID)
			if err != nil {
				return err
			}
			if len(snaps) == 0 {
				b.WriteString("Snapshots: none (create one with: rewind save <name>)\n")
			} else {
				latest := snaps[0]
				fmt.Fprintf(&b, "Snapshots: %d\n", len(snaps))
				fmt.Fprintf(&b, "Latest:    %s (%s, %s, %s)\n", latest.Name, latest.ShortID(), formatTime(latest.CreatedAt), latest.Status)
			}
			fmt.Fprintf(&b, "Storage:   %s\n", e.dirs.Data)
			_, err = fmt.Fprint(cmd.OutOrStdout(), b.String())
			return err
		},
	}
}
