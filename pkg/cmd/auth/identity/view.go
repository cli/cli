package identity

import (
	"fmt"

	"github.com/MakeNowJust/heredoc"
	"github.com/cli/cli/v2/internal/authresolve"
	"github.com/cli/cli/v2/internal/gh"
	idstore "github.com/cli/cli/v2/internal/identity"
	"github.com/cli/cli/v2/pkg/cmdutil"
	"github.com/cli/cli/v2/pkg/iostreams"
	"github.com/spf13/cobra"
)

// ViewOptions holds flags and dependencies for `gh auth identity view`.
type ViewOptions struct {
	IO       *iostreams.IOStreams
	Config   func() (gh.Config, error)
	Store    *idstore.Store
	Exporter cmdutil.Exporter

	Name string
}

// NewCmdView returns the `gh auth identity view` command.
func NewCmdView(f *cmdutil.Factory, runF func(*ViewOptions) error) *cobra.Command {
	opts := &ViewOptions{
		IO:     f.IOStreams,
		Config: f.Config,
		Store:  f.IdentityStore,
	}

	cmd := &cobra.Command{
		Use:   "view <name>",
		Short: "View a saved GitHub account identity",
		Long: heredoc.Docf(`
			Display details for a reusable GitHub account identity saved by %[1]sgh%[1]s.

			Shows the identity's host, account, login status, managed Git config file
			path, and active repository or directory bindings.
		`, "`"),
		Example: heredoc.Doc(`
			# View details for an identity
			$ gh auth identity view work

			# View an identity as JSON
			$ gh auth identity view work --json name,host,account,bindings
		`),
		Args: cmdutil.ExactArgs(1, "cannot view identity: name argument required"),
		RunE: func(cmd *cobra.Command, args []string) error {
			opts.Name = args[0]

			if runF != nil {
				return runF(opts)
			}
			return viewRun(opts)
		},
	}

	cmdutil.AddJSONFlags(cmd, &opts.Exporter, identityJSONFields)

	return cmd
}

func viewRun(opts *ViewOptions) error {
	store := opts.Store
	id, err := store.GetIdentity(opts.Name)
	if err != nil {
		return err
	}
	bindings, err := store.BindingsForIdentity(id.Name)
	if err != nil {
		return err
	}

	cfg, err := opts.Config()
	if err != nil {
		return err
	}
	loggedIn := authresolve.IsAccountLoggedIn(cfg.Authentication(), id.Host, id.Account)
	export := buildIdentityExport(store, id, bindings, loggedIn)

	if opts.Exporter != nil {
		return opts.Exporter.Write(opts.IO, export)
	}

	cs := opts.IO.ColorScheme()
	statusText := cs.Green(statusLoggedIn)
	if !export.LoggedIn {
		statusText = cs.Yellow(statusLoggedOut)
	}

	fmt.Fprintf(opts.IO.Out, "Name:     %s\n", cs.Bold(export.Name))
	fmt.Fprintf(opts.IO.Out, "Host:     %s\n", export.Host)
	fmt.Fprintf(opts.IO.Out, "Account:  %s\n", export.Account)
	fmt.Fprintf(opts.IO.Out, "Status:   %s\n", statusText)
	if export.GitName != "" {
		fmt.Fprintf(opts.IO.Out, "Git name:  %s\n", export.GitName)
	}
	if export.GitEmail != "" {
		fmt.Fprintf(opts.IO.Out, "Git email: %s\n", export.GitEmail)
	}
	if export.SSHHost != "" {
		fmt.Fprintf(opts.IO.Out, "SSH host:  %s\n", export.SSHHost)
	}
	fmt.Fprintf(opts.IO.Out, "Config:   %s\n", export.ConfigPath)
	if len(export.Bindings) == 0 {
		fmt.Fprintln(opts.IO.Out, "Bindings: none")
	} else {
		fmt.Fprintln(opts.IO.Out, "Bindings:")
		for _, b := range export.Bindings {
			fmt.Fprintf(opts.IO.Out, "  %-10s  %s\n", b.Kind, b.Path)
		}
	}

	if !export.LoggedIn {
		fmt.Fprintf(opts.IO.ErrOut, "%s Account %s is not logged in on %[3]s; run `gh auth login --hostname %[3]s` to re-authenticate.\n",
			cs.WarningIcon(), cs.Bold(export.Account), export.Host)
	}

	return nil
}
