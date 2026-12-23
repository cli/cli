package identity

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/MakeNowJust/heredoc"
	"github.com/cli/cli/v2/internal/authresolve"
	"github.com/cli/cli/v2/internal/gh"
	idstore "github.com/cli/cli/v2/internal/identity"
	"github.com/cli/cli/v2/internal/tableprinter"
	"github.com/cli/cli/v2/pkg/cmdutil"
	"github.com/cli/cli/v2/pkg/iostreams"
	"github.com/spf13/cobra"
)

// ListOptions holds flags and dependencies for `gh auth identity list`.
type ListOptions struct {
	IO       *iostreams.IOStreams
	Config   func() (gh.Config, error)
	Store    *idstore.Store
	Exporter cmdutil.Exporter

	Hostname string
}

// NewCmdList returns the `gh auth identity list` command.
func NewCmdList(f *cmdutil.Factory, runF func(*ListOptions) error) *cobra.Command {
	opts := &ListOptions{
		IO:     f.IOStreams,
		Config: f.Config,
		Store:  f.IdentityStore,
	}

	cmd := &cobra.Command{
		Use:     "list",
		Short:   "List saved GitHub account identities",
		Aliases: []string{"ls"},
		Long: heredoc.Docf(`
			List reusable GitHub account identities saved by %[1]sgh%[1]s.

			Shows each identity's name, host, account, number of active bindings, and
			whether the referenced account is currently logged in.
		`, "`"),
		Example: heredoc.Doc(`
			# List all saved identities
			$ gh auth identity list

			# List identities for a specific host
			$ gh auth identity list --hostname enterprise.internal

			# Output identities as JSON
			$ gh auth identity list --json name,host,account,loggedIn
		`),
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if cmd.Flags().Changed("hostname") && strings.TrimSpace(opts.Hostname) == "" {
				return cmdutil.FlagErrorf("`--hostname` cannot be empty")
			}
			if runF != nil {
				return runF(opts)
			}
			return listRun(opts)
		},
	}

	cmd.Flags().StringVarP(&opts.Hostname, "hostname", "h", "", "Filter identities by GitHub hostname")
	cmdutil.AddJSONFlags(cmd, &opts.Exporter, identityJSONFields)

	return cmd
}

func listRun(opts *ListOptions) error {
	var filterHost string
	if opts.Hostname != "" {
		var err error
		filterHost, err = idstore.NormalizeHost(opts.Hostname)
		if err != nil {
			return cmdutil.FlagErrorWrap(err)
		}
	}

	cfg, err := opts.Config()
	if err != nil {
		return err
	}
	authCfg := cfg.Authentication()

	store := opts.Store
	identities, err := store.ListIdentities()
	if err != nil {
		return err
	}
	bindings, err := store.ListBindings()
	if err != nil {
		return err
	}

	bindingsByIdentity := make(map[string][]idstore.Binding)
	for _, b := range bindings {
		bindingsByIdentity[b.Identity] = append(bindingsByIdentity[b.Identity], b)
	}

	rows := make([]identityExport, 0, len(identities))
	for _, id := range identities {
		if filterHost != "" && !strings.EqualFold(id.Host, filterHost) {
			continue
		}
		loggedIn := authresolve.IsAccountLoggedIn(authCfg, id.Host, id.Account)
		rows = append(rows, buildIdentityExport(store, id, bindingsByIdentity[id.Name], loggedIn))
	}

	if len(rows) == 0 && opts.Exporter == nil {
		if filterHost != "" {
			return cmdutil.NewNoResultsError(fmt.Sprintf("no identities found for %s", filterHost))
		}
		return cmdutil.NewNoResultsError("no identities configured; run `gh auth identity create <name>` to create one")
	}

	if err := opts.IO.StartPager(); err == nil {
		defer opts.IO.StopPager()
	} else {
		fmt.Fprintf(opts.IO.ErrOut, "failed to start pager: %v\n", err)
	}

	if opts.Exporter != nil {
		return opts.Exporter.Write(opts.IO, rows)
	}

	cs := opts.IO.ColorScheme()
	tp := tableprinter.New(opts.IO, tableprinter.WithHeader("NAME", "HOST", "ACCOUNT", "BINDINGS", "STATUS"))
	for _, row := range rows {
		tp.AddField(row.Name)
		tp.AddField(row.Host)
		tp.AddField(row.Account)
		tp.AddField(strconv.Itoa(len(row.Bindings)))
		if row.LoggedIn {
			tp.AddField(statusLoggedIn, tableprinter.WithColor(cs.Green))
		} else {
			tp.AddField(statusLoggedOut, tableprinter.WithColor(cs.Yellow))
		}
		tp.EndRow()
	}

	return tp.Render()
}
