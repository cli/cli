package identity

import (
	"context"
	"fmt"
	"strings"

	"github.com/MakeNowJust/heredoc"
	idstore "github.com/cli/cli/v2/internal/identity"
	"github.com/cli/cli/v2/pkg/cmdutil"
	"github.com/cli/cli/v2/pkg/iostreams"
	"github.com/spf13/cobra"
)

// EditOptions holds flags and dependencies for `gh auth identity edit`.
type EditOptions struct {
	IO      *iostreams.IOStreams
	Store   func() *idstore.Store
	Context context.Context

	Name            string
	GitName         string
	GitNameChanged  bool
	GitEmail        string
	GitEmailChanged bool
	ClearGit        bool
}

// NewCmdEdit returns the `gh auth identity edit` command.
func NewCmdEdit(f *cmdutil.Factory, runF func(*EditOptions) error) *cobra.Command {
	opts := &EditOptions{
		IO:    f.IOStreams,
		Store: defaultStoreFunc(f),
	}

	cmd := &cobra.Command{
		Use:   "edit <name>",
		Short: "Edit optional settings on a saved GitHub account identity",
		Long: heredoc.Docf(`
			Edit optional settings on a reusable GitHub account identity saved by %[1]sgh%[1]s.

			Each identity's host and account are immutable after creation. To use a
			different host or account, create a new identity with %[1]sgh auth identity create%[1]s.

			Optional Git commit attribution (%[1]s--git-name%[1]s and %[1]s--git-email%[1]s) is written
			to the identity's managed Git config file and applies only inside repositories
			and directory trees bound to that identity. Unbound repositories and global
			Git configuration are not modified.
		`, "`"),
		Example: heredoc.Doc(`
			# Set Git commit author name and email for an identity
			$ gh auth identity edit work --git-name "Ada Lovelace" --git-email ada@corp.example

			# Update only the Git email while keeping the existing Git name
			$ gh auth identity edit work --git-email ada.lovelace@corp.example

			# Remove Git commit attribution from an identity
			$ gh auth identity edit work --clear-git
		`),
		Args: cmdutil.ExactArgs(1, "cannot edit identity: name argument required"),
		RunE: func(cmd *cobra.Command, args []string) error {
			opts.Context = cmd.Context()
			opts.Name = args[0]
			opts.GitNameChanged = cmd.Flags().Changed("git-name")
			opts.GitEmailChanged = cmd.Flags().Changed("git-email")

			if err := validateEditFlags(opts); err != nil {
				return err
			}

			if runF != nil {
				return runF(opts)
			}
			return editRun(opts)
		},
	}

	cmd.Flags().StringVar(&opts.GitName, "git-name", "", "Git user.name to set inside scopes bound to this identity")
	cmd.Flags().StringVar(&opts.GitEmail, "git-email", "", "Git user.email to set inside scopes bound to this identity")
	cmd.Flags().BoolVar(&opts.ClearGit, "clear-git", false, "Remove Git user.name and user.email attribution from this identity")

	return cmd
}

func validateEditFlags(opts *EditOptions) error {
	if opts.ClearGit && (opts.GitNameChanged || opts.GitEmailChanged) {
		return cmdutil.FlagErrorf("cannot use `--clear-git` with `--git-name` or `--git-email`")
	}
	if !opts.ClearGit && !opts.GitNameChanged && !opts.GitEmailChanged {
		return cmdutil.FlagErrorf("specify at least one of `--git-name`, `--git-email`, or `--clear-git`")
	}
	if opts.GitNameChanged {
		if strings.TrimSpace(opts.GitName) == "" {
			return cmdutil.FlagErrorf("`--git-name` cannot be empty; use `--clear-git` to remove Git attribution")
		}
		norm, err := idstore.NormalizeGitName(opts.GitName)
		if err != nil {
			return cmdutil.FlagErrorWrap(err)
		}
		opts.GitName = norm
	}
	if opts.GitEmailChanged {
		if strings.TrimSpace(opts.GitEmail) == "" {
			return cmdutil.FlagErrorf("`--git-email` cannot be empty; use `--clear-git` to remove Git attribution")
		}
		norm, err := idstore.NormalizeGitEmail(opts.GitEmail)
		if err != nil {
			return cmdutil.FlagErrorWrap(err)
		}
		opts.GitEmail = norm
	}
	return nil
}

func editRun(opts *EditOptions) error {
	if err := idstore.ValidateName(opts.Name); err != nil {
		return cmdutil.FlagErrorWrap(err)
	}
	if err := validateEditFlags(opts); err != nil {
		return err
	}

	ctx := opts.Context
	if ctx == nil {
		ctx = context.Background()
	}

	store := opts.Store()
	updated, err := store.UpdateIdentity(ctx, opts.Name, func(id *idstore.Identity) error {
		if opts.ClearGit {
			id.GitName = ""
			id.GitEmail = ""
			return nil
		}
		if opts.GitNameChanged {
			id.GitName = opts.GitName
		}
		if opts.GitEmailChanged {
			id.GitEmail = opts.GitEmail
		}
		return nil
	})
	if err != nil {
		return err
	}

	bindings, bindErr := store.BindingsForIdentity(updated.Name)
	cs := opts.IO.ColorScheme()

	if opts.ClearGit {
		fmt.Fprintf(opts.IO.ErrOut, "%s Cleared Git attribution on identity %s\n",
			cs.SuccessIcon(), cs.Bold(updated.Name))
	} else {
		fmt.Fprintf(opts.IO.ErrOut, "%s Updated identity %s\n",
			cs.SuccessIcon(), cs.Bold(updated.Name))
		if updated.GitName != "" {
			fmt.Fprintf(opts.IO.ErrOut, "  Git name:  %s\n", updated.GitName)
		}
		if updated.GitEmail != "" {
			fmt.Fprintf(opts.IO.ErrOut, "  Git email: %s\n", updated.GitEmail)
		}
	}

	if bindErr == nil {
		if len(bindings) > 0 {
			fmt.Fprintf(opts.IO.ErrOut, "  Applies to %d bound %s.\n",
				len(bindings), pluralize(len(bindings), "scope", "scopes"))
			for _, warn := range store.NestedAttributionWarnings(updated, bindings) {
				fmt.Fprintf(opts.IO.ErrOut, "%s %s\n", cs.WarningIcon(), warn)
			}
		} else {
			fmt.Fprintf(opts.IO.ErrOut, "  No active bindings yet. Run %s to bind a repository or directory.\n",
				cs.Bold(fmt.Sprintf("gh auth use %s", updated.Name)))
		}
	}

	return nil
}
