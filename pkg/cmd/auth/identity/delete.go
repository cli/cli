package identity

import (
	"context"
	"fmt"

	"github.com/MakeNowJust/heredoc"
	idstore "github.com/cli/cli/v2/internal/identity"
	"github.com/cli/cli/v2/pkg/cmdutil"
	"github.com/cli/cli/v2/pkg/iostreams"
	"github.com/spf13/cobra"
)

type deletePrompter interface {
	Confirm(string, bool) (bool, error)
}

// DeleteOptions holds flags and dependencies for `gh auth identity delete`.
type DeleteOptions struct {
	IO       *iostreams.IOStreams
	Store    func() *idstore.Store
	Prompter deletePrompter
	Context  context.Context

	Name      string
	Confirmed bool
}

// NewCmdDelete returns the `gh auth identity delete` command.
func NewCmdDelete(f *cmdutil.Factory, runF func(*DeleteOptions) error) *cobra.Command {
	opts := &DeleteOptions{
		IO:       f.IOStreams,
		Store:    defaultStoreFunc(f),
		Prompter: f.Prompter,
	}

	cmd := &cobra.Command{
		Use:   "delete <name>",
		Short: "Delete a saved GitHub account identity",
		Long: heredoc.Docf(`
			Delete a reusable GitHub account identity and remove any repository or
			directory bindings referencing it.

			Deleting an identity removes its managed Git config file and cleans up
			unused %[1]sgh%[1]s Git credential config. Saved GitHub accounts and credentials are
			never logged out or modified.

			In a terminal, deletion prompts for confirmation. %[1]s--yes%[1]s skips the prompt
			and is required when not running interactively.
		`, "`"),
		Example: heredoc.Doc(`
			# Delete an identity with interactive confirmation
			$ gh auth identity delete work

			# Delete an identity without prompting
			$ gh auth identity delete work --yes
		`),
		Args: cmdutil.ExactArgs(1, "cannot delete identity: name argument required"),
		RunE: func(cmd *cobra.Command, args []string) error {
			opts.Context = cmd.Context()
			opts.Name = args[0]

			if !opts.IO.CanPrompt() && !opts.Confirmed {
				return cmdutil.FlagErrorf("`--yes` required when not running interactively")
			}

			if runF != nil {
				return runF(opts)
			}
			return deleteRun(opts)
		},
	}

	cmd.Flags().BoolVarP(&opts.Confirmed, "yes", "y", false, "Confirm deletion without prompting")

	return cmd
}

func deleteRun(opts *DeleteOptions) error {
	store := opts.Store()
	ctx := opts.Context
	if ctx == nil {
		ctx = context.Background()
	}

	cs := opts.IO.ColorScheme()
	var (
		deleted idstore.Identity
		removed []idstore.Binding
		err     error
	)

	if opts.Confirmed {
		deleted, removed, err = store.DeleteIdentity(ctx, opts.Name)
		if err != nil {
			return err
		}
	} else {
		if !opts.IO.CanPrompt() {
			return cmdutil.FlagErrorf("`--yes` required when not running interactively")
		}
		id, err := store.GetIdentity(opts.Name)
		if err != nil {
			return err
		}
		bindings, err := store.BindingsForIdentity(id.Name)
		if err != nil {
			return err
		}

		if len(bindings) > 0 {
			fmt.Fprintf(opts.IO.ErrOut, "%s Deleting identity %s will also remove %d %s:\n",
				cs.WarningIcon(), cs.Bold(id.Name), len(bindings), pluralize(len(bindings), "binding", "bindings"))
			for _, b := range bindings {
				fmt.Fprintf(opts.IO.ErrOut, "  - %s: %s\n", b.Kind, b.Path)
			}
		}

		prompt := fmt.Sprintf("Delete identity %q (%s account %s)?", id.Name, id.Host, id.Account)
		if len(bindings) > 0 {
			prompt = fmt.Sprintf("Delete identity %q (%s account %s) and remove %d %s?",
				id.Name, id.Host, id.Account, len(bindings), pluralize(len(bindings), "binding", "bindings"))
		}

		confirmed, err := opts.Prompter.Confirm(prompt, false)
		if err != nil {
			return fmt.Errorf("could not prompt: %w", err)
		}
		if !confirmed {
			return cmdutil.CancelError
		}

		deleted, removed, err = store.DeleteIdentityIfUnchanged(ctx, id.Name, id, bindings)
		if err != nil {
			return err
		}
	}

	if len(removed) > 0 {
		fmt.Fprintf(opts.IO.ErrOut, "%s Deleted identity %s and removed %d %s\n",
			cs.SuccessIcon(), cs.Bold(deleted.Name), len(removed), pluralize(len(removed), "binding", "bindings"))
		for _, b := range removed {
			fmt.Fprintf(opts.IO.ErrOut, "  - %s: %s\n", b.Kind, b.Path)
		}
	} else {
		fmt.Fprintf(opts.IO.ErrOut, "%s Deleted identity %s\n", cs.SuccessIcon(), cs.Bold(deleted.Name))
	}
	fmt.Fprintf(opts.IO.ErrOut, "  Saved account %s on %s and its credentials were not modified.\n",
		cs.Bold(deleted.Account), deleted.Host)

	return nil
}
