package cli

import (
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"github.com/seyhachhorn-dev/rewind/internal/diff"
	"github.com/seyhachhorn-dev/rewind/internal/provider"
	"github.com/seyhachhorn-dev/rewind/internal/provider/docker"
	"github.com/seyhachhorn-dev/rewind/internal/provider/postgres"
	"github.com/seyhachhorn-dev/rewind/internal/restore"
)

// errRestoreIncomplete makes the process exit non-zero when some changes
// could not be applied or verified; details are already printed.
var errRestoreIncomplete = errors.New("restore incomplete; see the report above")

func newRestoreCommand(g *globals) *cobra.Command {
	var dryRun, yes, keepNew, services, databases bool
	cmd := &cobra.Command{
		Use:   "restore <snapshot>",
		Short: "Restore workspace files to a snapshot",
		Long: `Restore the workspace's files to the state recorded in a snapshot.

Before changing anything, rewind verifies the snapshot's content and
saves a recovery snapshot of the current state, so every restore can be
undone with: rewind restore <recovery-snapshot>

What restore changes:
  - files modified or deleted since the snapshot are rewritten
  - files created since the snapshot are deleted (unless --keep-new)
  - permission changes are reverted

With --services, Docker Compose services are also returned to their
snapshot state: services that were running are started (or recreated if
their configuration changed), and services that were not running are
stopped. Only "docker compose up" and "docker stop" are used; containers,
volumes, and images are never removed, and images are never pulled.

With --databases, PostgreSQL databases listed in .rewind/config.yaml with
allow_restore: true are replaced by the snapshot's dump. The dump is first
restored into a temporary database and swapped in only if that succeeds;
the current contents are saved in the recovery snapshot beforehand.

What restore never touches:
  - ignored, excluded, and sensitive files (e.g. node_modules/, .env)
  - files the snapshot could not capture
  - Git branches, HEAD, and the staging area

Always preview first with --dry-run.`,
		Example: `  rewind restore before-ai-agent --dry-run
  rewind restore before-ai-agent
  rewind restore before-ai-agent --keep-new --yes
  rewind restore before-ai-agent --services
  rewind restore before-migration --databases`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := refuseRoot(); err != nil {
				return err
			}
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
			eng := &restore.Engine{Snap: e.engine, Logger: g.logger}
			plan, err := eng.Plan(ctx, e.ws, e.cfg, snap, restore.Options{KeepNew: keepNew, Providers: providerFlags(services, databases)})
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if _, err := io.WriteString(out, formatPlan(plan)); err != nil {
				return err
			}
			if !plan.HasChanges() {
				fmt.Fprintln(out, "Nothing to restore: the workspace files already match this snapshot.")
				if len(plan.Services) > 0 {
					fmt.Fprintf(out, "To also restore services, run: rewind restore %s --services\n", args[0])
				}
				return nil
			}
			if dryRun {
				apply := "rewind restore " + args[0]
				if keepNew {
					apply += " --keep-new"
				}
				if services {
					apply += " --services"
				}
				if databases {
					apply += " --databases"
				}
				fmt.Fprintf(out, "DRY RUN — nothing was changed.\nTo apply this plan, run:\n\n  %s\n", apply)
				return nil
			}
			if !yes {
				n := len(plan.Actions) + len(plan.AppliedServices())
				ok, err := confirm(cmd, fmt.Sprintf("Apply %d change(s) to %s? A recovery snapshot is saved first. [y/N] ", n, e.ws.Root))
				if err != nil {
					return err
				}
				if !ok {
					fmt.Fprintln(out, "Aborted. Nothing was changed.")
					return nil
				}
			}

			res, err := eng.Apply(ctx, e.ws, e.cfg, plan)
			if res != nil && res.Recovery != nil {
				fmt.Fprintf(out, "Saved recovery snapshot %q (%s)\n", res.Recovery.Name, res.Recovery.ShortID())
			}
			if err != nil {
				return err
			}
			return reportRestore(out, snap.Name, res)
		},
	}
	cmd.Flags().BoolVarP(&dryRun, "dry-run", "n", false, "show what would change without changing anything")
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "do not ask for confirmation")
	cmd.Flags().BoolVar(&keepNew, "keep-new", false, "keep files created since the snapshot instead of deleting them")
	cmd.Flags().BoolVar(&services, "services", false, "also start/stop Docker Compose services to match the snapshot")
	cmd.Flags().BoolVar(&databases, "databases", false, "also restore databases that have allow_restore: true (replaces their contents)")
	return cmd
}

func formatPlan(p *restore.Plan) string {
	var b strings.Builder
	fmt.Fprintf(&b, "RESTORE PLAN  %s (%s, %s)\n\n", p.Snapshot.Name, p.Snapshot.ShortID(), formatTime(p.Snapshot.CreatedAt))

	if len(p.Actions) > 0 {
		var restoreN, deleteN, chmodN int
		for _, a := range p.Actions {
			switch a.Op {
			case restore.OpWrite:
				restoreN++
			case restore.OpDelete:
				deleteN++
			case restore.OpChmod:
				chmodN++
			}
		}
		if restoreN > 0 {
			fmt.Fprintf(&b, "  Restore  %d %s (modified or deleted since the snapshot)\n", restoreN, plural(restoreN, "file", "files"))
		}
		if deleteN > 0 {
			fmt.Fprintf(&b, "  Delete   %d %s (created since the snapshot)\n", deleteN, plural(deleteN, "file", "files"))
		}
		if chmodN > 0 {
			fmt.Fprintf(&b, "  Chmod    %d %s\n", chmodN, plural(chmodN, "file", "files"))
		}
		b.WriteString("\n")
		for _, a := range p.Actions {
			switch a.Op {
			case restore.OpWrite:
				label := "restore"
				if a.Kind == diff.Type {
					label = fmt.Sprintf("restore (%s → %s)", a.Have.Type, a.Want.Type)
				} else if a.Kind == diff.Deleted {
					label = "recreate"
				}
				fmt.Fprintf(&b, "  %-9s %s\n", label, a.Path)
			case restore.OpDelete:
				fmt.Fprintf(&b, "  %-9s %s\n", "delete", a.Path)
			case restore.OpChmod:
				fmt.Fprintf(&b, "  %-9s %s (%o → %o)\n", "chmod", a.Path, a.Have.Mode, a.Want.Mode)
			}
		}
		b.WriteString("\n")
	}
	for _, name := range providerOrder(p.Services) {
		fmt.Fprintf(&b, "%s:\n", providerTitle(name))
		for _, st := range p.Services {
			if st.Provider == name {
				fmt.Fprintf(&b, "  %-9s %s (%s)\n", st.Action, st.Subject, st.Detail)
			}
		}
		if !p.ApplyProviders[name] {
			fmt.Fprintf(&b, "  Not applied: %s\n", providerFlagHint(name))
		}
		b.WriteString("\n")
	}
	for _, n := range p.ServiceNotes {
		fmt.Fprintf(&b, "Note: %s\n", n)
	}
	if len(p.ServiceNotes) > 0 {
		b.WriteString("\n")
	}
	if len(p.Conflicts) > 0 {
		b.WriteString("Will NOT change (resolve manually):\n")
		for _, c := range p.Conflicts {
			fmt.Fprintf(&b, "  %s: %s\n", c.Path, c.Reason)
		}
		b.WriteString("\n")
	}
	if len(p.NotComparable) > 0 {
		fmt.Fprintf(&b, "Left untouched (not captured by the snapshot): %s\n\n", joinLimited(p.NotComparable, 5))
	}
	if len(p.GitDrift) > 0 {
		b.WriteString("Git has moved since the snapshot:\n")
		for _, d := range p.GitDrift {
			fmt.Fprintf(&b, "  %s\n", d)
		}
		b.WriteString("Restore changes files only; branches and HEAD stay as they are.\n\n")
	}
	if p.StagedInSnapshot > 0 {
		fmt.Fprintf(&b, "Note: %d %s staged in the snapshot. Files get the snapshot's working-tree\ncontent; the staging area is not changed.\n\n",
			p.StagedInSnapshot, plural(p.StagedInSnapshot, "file was", "files were"))
	}
	if len(p.StagedNow) > 0 {
		fmt.Fprintf(&b, "Note: %d %s currently staged (%s). The staging area is not changed;\nto unstage after restoring: git restore --staged <path>\n\n",
			len(p.StagedNow), plural(len(p.StagedNow), "file is", "files are"), joinLimited(p.StagedNow, 3))
	}
	for _, w := range p.Warnings {
		fmt.Fprintf(&b, "Warning: %s\n", w)
	}
	if len(p.Warnings) > 0 {
		b.WriteString("\n")
	}
	return b.String()
}

func reportRestore(w io.Writer, name string, res *restore.Result) error {
	var b strings.Builder
	switch {
	case len(res.Applied) > 0:
		fmt.Fprintf(&b, "Restored %d %s from %q.\n", len(res.Applied), plural(len(res.Applied), "file change", "file changes"), name)
	case len(res.Services) > 0:
		fmt.Fprintf(&b, "Files already matched %q.\n", name)
	}
	if len(res.Conflicts) > 0 {
		b.WriteString("\nSkipped:\n")
		for _, c := range res.Conflicts {
			fmt.Fprintf(&b, "  %s: %s\n", c.Path, c.Reason)
		}
	}
	if len(res.Failed) > 0 {
		b.WriteString("\nFailed:\n")
		for _, c := range res.Failed {
			fmt.Fprintf(&b, "  %s: %s\n", c.Path, c.Reason)
		}
	}
	if len(res.VerifyFailures) > 0 {
		b.WriteString("\nVerification FAILED:\n")
		for _, v := range res.VerifyFailures {
			fmt.Fprintf(&b, "  %s\n", v)
		}
	} else if len(res.Applied) > 0 {
		b.WriteString("Verified: every changed file matches the snapshot.\n")
	}
	serviceFailed := false
	var steps []provider.Step
	for _, r := range res.Services {
		steps = append(steps, r.Step)
	}
	for _, name := range providerOrder(steps) {
		fmt.Fprintf(&b, "\n%s:\n", providerTitle(name))
		for _, r := range res.Services {
			if r.Step.Provider != name {
				continue
			}
			status := "ok"
			if r.Err != nil {
				status = "FAILED: " + r.Err.Error()
				serviceFailed = true
			}
			fmt.Fprintf(&b, "  %-9s %s: %s\n", r.Step.Action, r.Step.Subject, status)
		}
	}
	if res.Recovery != nil {
		undo := "rewind restore " + res.Recovery.Name
		used := map[string]bool{}
		for _, r := range res.Services {
			used[r.Step.Provider] = true
		}
		if used[docker.Name] {
			undo += " --services"
		}
		if used[postgres.Name] {
			undo += " --databases"
		}
		fmt.Fprintf(&b, "\nTo undo: %s\n", undo)
	}
	if _, err := io.WriteString(w, b.String()); err != nil {
		return err
	}
	if len(res.Failed) > 0 || len(res.VerifyFailures) > 0 || serviceFailed {
		return errRestoreIncomplete
	}
	return nil
}

// providerFlags maps command-line opt-ins to provider names.
func providerFlags(services, databases bool) []string {
	var out []string
	if services {
		out = append(out, docker.Name)
	}
	if databases {
		out = append(out, postgres.Name)
	}
	return out
}

func providerFlagHint(name string) string {
	switch name {
	case docker.Name:
		return "add --services to start/stop services."
	case postgres.Name:
		return "add --databases to restore databases."
	}
	return name + " steps are not applied."
}

// providerOrder returns the providers that have steps, in first-seen order.
func providerOrder(steps []provider.Step) []string {
	var out []string
	for _, s := range steps {
		if !slices.Contains(out, s.Provider) {
			out = append(out, s.Provider)
		}
	}
	return out
}
