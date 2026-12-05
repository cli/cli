package identity

import (
	"github.com/MakeNowJust/heredoc"
	"github.com/cli/cli/v2/pkg/cmdutil"
	"github.com/spf13/cobra"
)

// NewCmdIdentity returns the parent command for managing reusable Core HTTPS
// GitHub account identities.
func NewCmdIdentity(f *cmdutil.Factory) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "identity <command>",
		Short: "Manage reusable GitHub account identities",
		Long: heredoc.Docf(`
			Manage reusable GitHub account identities.

			An identity gives a short name to a saved GitHub host and account, with
			optional Git commit attribution (%[1]s--git-name%[1]s and %[1]s--git-email%[1]s).
			It does not store tokens and does not apply automatically when created.

			Each identity's host and account are immutable after creation; optional Git
			attribution can be updated with %[1]sgh auth identity edit <name>%[1]s. To bind an
			identity to a repository or directory tree, run %[1]sgh auth use <name>%[1]s. To
			remove all managed identities, bindings, and global Git config includes, run
			%[1]sgh auth identity reset%[1]s.
		`, "`"),
	}

	cmd.AddCommand(NewCmdCreate(f, nil))
	cmd.AddCommand(NewCmdEdit(f, nil))
	cmd.AddCommand(NewCmdList(f, nil))
	cmd.AddCommand(NewCmdView(f, nil))
	cmd.AddCommand(NewCmdDelete(f, nil))
	cmd.AddCommand(NewCmdReset(f, nil))

	return cmd
}
