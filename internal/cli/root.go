// Package cli wires rewind's commands together. It parses flags, calls into
// the internal packages, and formats results; it holds no business logic.
package cli

import (
	"errors"
	"fmt"
	"log/slog"
	"os"

	"github.com/spf13/cobra"

	"github.com/seyhachhorn-dev/rewind/internal/buildinfo"
	"github.com/seyhachhorn-dev/rewind/internal/logging"
)

// EnvAllowRoot permits running state-changing commands as root.
const EnvAllowRoot = "REWIND_ALLOW_ROOT"

// globals holds state shared by all subcommands for one invocation.
type globals struct {
	logLevel string
	logger   *slog.Logger
}

// Execute runs the CLI and returns the process exit code.
func Execute() int {
	cmd := NewRootCommand()
	if err := cmd.Execute(); err != nil {
		fmt.Fprintf(cmd.ErrOrStderr(), "rewind: %v\n", err)
		return 1
	}
	return 0
}

// NewRootCommand builds a fresh command tree. Building it in a function
// rather than package-level variables keeps tests independent of each other.
func NewRootCommand() *cobra.Command {
	g := &globals{logger: slog.New(slog.DiscardHandler)}

	root := &cobra.Command{
		Use:   "rewind",
		Short: "Git saves your code. Rewind saves your workspace.",
		Long: `Rewind is a local-first tool for capturing, comparing, and restoring
development workspace state: source files, Git state, configuration,
and (in later releases) Docker services and local databases.`,
		Version: buildinfo.Get().String(),
		// Errors are printed once by Execute; usage is shown only for
		// argument errors, not for every runtime failure.
		SilenceErrors: true,
		SilenceUsage:  true,
		PersistentPreRunE: func(cmd *cobra.Command, _ []string) error {
			level, err := logging.ParseLevel(g.logLevel)
			if err != nil {
				return err
			}
			g.logger = logging.New(cmd.ErrOrStderr(), level)
			return nil
		},
	}
	root.SetVersionTemplate("{{.Version}}\n")
	root.PersistentFlags().StringVar(&g.logLevel, "log-level", os.Getenv(logging.EnvLevel),
		"diagnostic log level: debug, info, warn, error (env "+logging.EnvLevel+")")

	root.AddCommand(
		newVersionCommand(),
		newInitCommand(g),
		newStatusCommand(g),
		newSaveCommand(g),
		newListCommand(g),
		newInspectCommand(g),
		newDiffCommand(g),
		newRestoreCommand(g),
		newDeleteCommand(g),
	)
	return root
}

// geteuid is a variable so tests can simulate running as root.
var geteuid = os.Geteuid

var errRunningAsRoot = errors.New("refusing to run as root: rewind manages files in your home directory and should run as your normal user (set " + EnvAllowRoot + "=1 to override)")

// refuseRoot prevents state-changing commands from creating root-owned
// files in a user's workspace or data directory.
func refuseRoot() error {
	if geteuid() == 0 && os.Getenv(EnvAllowRoot) != "1" {
		return errRunningAsRoot
	}
	return nil
}
