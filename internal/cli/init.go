package cli

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	"github.com/seyhachhorn-dev/rewind/internal/workspace"
	"github.com/seyhachhorn-dev/rewind/internal/xdg"
)

func newInitCommand(g *globals) *cobra.Command {
	return &cobra.Command{
		Use:   "init [path]",
		Short: "Initialize a Rewind workspace",
		Long: `Initialize a Rewind workspace in the given directory (default: the
current directory) by creating .rewind/config.yaml.

The config contains no secrets and is safe to commit. Snapshot data is
stored outside the project, in $XDG_DATA_HOME/rewind.

Running init on an existing workspace is safe: it validates the config
and changes nothing.`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := refuseRoot(); err != nil {
				return err
			}
			dir := "."
			if len(args) == 1 {
				dir = args[0]
			}

			home, err := os.UserHomeDir()
			if err != nil {
				return err
			}
			dirs, db, err := openStorage(cmd.Context())
			if err != nil {
				return err
			}
			defer db.Close()
			g.logger.Debug("storage ready", "data", dirs.Data)

			res, err := workspace.Init(dir, workspace.Options{HomeDir: home, DataDir: dirs.Data})
			if err != nil {
				return err
			}
			ws, registered, err := db.EnsureWorkspace(cmd.Context(), res.Root)
			if err != nil {
				return err
			}
			g.logger.Debug("workspace init finished", "root", res.Root, "created", res.Created, "id", ws.ID, "registered", registered)

			return printInitResult(cmd.OutOrStdout(), res, dirs)
		},
	}
}

func printInitResult(w io.Writer, res workspace.InitResult, dirs xdg.Dirs) error {
	var b strings.Builder
	if res.Created {
		fmt.Fprintf(&b, "Initialized Rewind workspace in %s\n\n", res.Root)
	} else {
		fmt.Fprintf(&b, "Rewind workspace already initialized in %s (no changes made)\n\n", res.Root)
	}

	rel, err := filepath.Rel(res.Root, res.ConfigPath)
	if err != nil {
		rel = res.ConfigPath
	}
	fmt.Fprintf(&b, "  Config:   %s\n", rel)
	fmt.Fprintf(&b, "  Storage:  %s\n", dirs.Data)

	det := res.Detection
	switch {
	case det.GitRoot == "":
		b.WriteString("  Git:      not a Git repository\n")
	case det.GitRoot == res.Root:
		b.WriteString("  Git:      repository detected\n")
	default:
		fmt.Fprintf(&b, "  Git:      inside repository at %s\n", det.GitRoot)
	}
	if len(det.ComposeFiles) > 0 {
		fmt.Fprintf(&b, "  Compose:  %s\n", strings.Join(det.ComposeFiles, ", "))
	}
	if len(det.Ecosystems) > 0 {
		parts := make([]string, len(det.Ecosystems))
		for i, e := range det.Ecosystems {
			parts[i] = fmt.Sprintf("%s (%s)", e.Name, e.Marker)
		}
		fmt.Fprintf(&b, "  Detected: %s\n", strings.Join(parts, ", "))
	}

	if res.Created {
		b.WriteString("\nFiles matching snapshot.sensitive (such as .env) are never captured\n")
		b.WriteString("unless you opt in via snapshot.include. Review the config, then run:\n")
		b.WriteString("  rewind save <name>\n")
	}
	_, err = io.WriteString(w, b.String())
	return err
}
