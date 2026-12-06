package identity

import (
	"context"
	"fmt"
	"strings"

	"github.com/MakeNowJust/heredoc"
	"github.com/cli/cli/v2/internal/gh"
	"github.com/cli/cli/v2/internal/ghinstance"
	idstore "github.com/cli/cli/v2/internal/identity"
	"github.com/cli/cli/v2/pkg/cmdutil"
	"github.com/cli/cli/v2/pkg/iostreams"
	"github.com/spf13/cobra"
)

type createPrompter interface {
	Select(string, string, []string) (int, error)
}

// CreateOptions holds flags and dependencies for `gh auth identity create`.
type CreateOptions struct {
	IO       *iostreams.IOStreams
	Config   func() (gh.Config, error)
	Store    func() *idstore.Store
	Prompter createPrompter
	Context  context.Context

	Name     string
	Hostname string
	Account  string
	GitName  string
	GitEmail string
	SSHHost  string
}

// NewCmdCreate returns the `gh auth identity create` command.
func NewCmdCreate(f *cmdutil.Factory, runF func(*CreateOptions) error) *cobra.Command {
	opts := &CreateOptions{
		IO:       f.IOStreams,
		Config:   f.Config,
		Store:    defaultStoreFunc(f),
		Prompter: f.Prompter,
	}

	cmd := &cobra.Command{
		Use:   "create <name>",
		Short: "Create a reusable GitHub account identity",
		Long: heredoc.Docf(`
			Create a reusable identity referencing a saved GitHub account.

			An identity stores a host and account reference under %[1]sgh%[1]s's configuration
			directory without modifying your global Git configuration or storing tokens.
			Creating an identity does not bind it to a repository or directory.

			Without %[1]s--hostname%[1]s, the default authenticated host is used (or %[1]sgithub.com%[1]s
			if none is configured). Without %[1]s--account%[1]s, an interactive prompt selects
			from saved accounts on that host; %[1]s--account%[1]s is required non-interactively.

			Optionally set %[1]s--git-name%[1]s and/or %[1]s--git-email%[1]s to configure scoped
			Git commit attribution inside repositories and directory trees bound to this
			identity. When omitted, existing Git %[1]suser.name%[1]s and %[1]suser.email%[1]s settings
			are untouched.

			Optionally set %[1]s--ssh-host%[1]s to route SSH remotes inside scopes bound to this
			identity through an SSH host alias configured in %[1]s~/.ssh/config%[1]s.

			Both host and account are immutable after creation. Optional Git attribution
			and SSH host aliases can be updated later with %[1]sgh auth identity edit <name>%[1]s.
			To bind an identity to a repository or directory tree, run %[1]sgh auth use <name>%[1]s.
		`, "`"),
		Example: heredoc.Doc(`
			# Create an identity for a saved account on the default host
			$ gh auth identity create work --account monalisa

			# Create an identity with scoped Git commit attribution
			$ gh auth identity create work --account monalisa --git-name "Mona Lisa" --git-email mona@corp.example

			# Create an identity with an SSH host alias from ~/.ssh/config
			$ gh auth identity create work --account monalisa --ssh-host github-work

			# Create an identity for an enterprise host
			$ gh auth identity create corp --hostname enterprise.internal --account octocat

			# Choose the saved account interactively in a terminal
			$ gh auth identity create personal
		`),
		Args: cmdutil.ExactArgs(1, "cannot create identity: name argument required"),
		RunE: func(cmd *cobra.Command, args []string) error {
			opts.Context = cmd.Context()
			opts.Name = args[0]

			if cmd.Flags().Changed("hostname") && strings.TrimSpace(opts.Hostname) == "" {
				return cmdutil.FlagErrorf("`--hostname` cannot be empty")
			}
			if cmd.Flags().Changed("account") && strings.TrimSpace(opts.Account) == "" {
				return cmdutil.FlagErrorf("`--account` cannot be empty")
			}
			if cmd.Flags().Changed("git-name") {
				if strings.TrimSpace(opts.GitName) == "" {
					return cmdutil.FlagErrorf("`--git-name` cannot be empty")
				}
				norm, err := idstore.NormalizeGitName(opts.GitName)
				if err != nil {
					return cmdutil.FlagErrorWrap(err)
				}
				opts.GitName = norm
			}
			if cmd.Flags().Changed("git-email") {
				if strings.TrimSpace(opts.GitEmail) == "" {
					return cmdutil.FlagErrorf("`--git-email` cannot be empty")
				}
				norm, err := idstore.NormalizeGitEmail(opts.GitEmail)
				if err != nil {
					return cmdutil.FlagErrorWrap(err)
				}
				opts.GitEmail = norm
			}
			if cmd.Flags().Changed("ssh-host") {
				if strings.TrimSpace(opts.SSHHost) == "" {
					return cmdutil.FlagErrorf("`--ssh-host` cannot be empty")
				}
				if err := idstore.ValidateSSHHost(opts.SSHHost); err != nil {
					return cmdutil.FlagErrorWrap(err)
				}
			}
			if !opts.IO.CanPrompt() && strings.TrimSpace(opts.Account) == "" {
				return cmdutil.FlagErrorf("`--account` is required when not running interactively")
			}

			if runF != nil {
				return runF(opts)
			}
			return createRun(opts)
		},
	}

	cmd.Flags().StringVarP(&opts.Hostname, "hostname", "h", "", "The hostname of the GitHub instance")
	cmd.Flags().StringVar(&opts.Account, "account", "", "Saved GitHub account login to associate with the identity")
	cmd.Flags().StringVar(&opts.GitName, "git-name", "", "Git user.name to set inside scopes bound to this identity")
	cmd.Flags().StringVar(&opts.GitEmail, "git-email", "", "Git user.email to set inside scopes bound to this identity")
	cmd.Flags().StringVar(&opts.SSHHost, "ssh-host", "", "SSH host alias from ~/.ssh/config to use inside scopes bound to this identity")

	return cmd
}

func createRun(opts *CreateOptions) error {
	if err := idstore.ValidateName(opts.Name); err != nil {
		return cmdutil.FlagErrorWrap(err)
	}
	var gitName, gitEmail, sshHost string
	if opts.GitName != "" {
		var err error
		gitName, err = idstore.NormalizeGitName(opts.GitName)
		if err != nil {
			return cmdutil.FlagErrorWrap(err)
		}
	}
	if opts.GitEmail != "" {
		var err error
		gitEmail, err = idstore.NormalizeGitEmail(opts.GitEmail)
		if err != nil {
			return cmdutil.FlagErrorWrap(err)
		}
	}
	if opts.SSHHost != "" {
		if err := idstore.ValidateSSHHost(opts.SSHHost); err != nil {
			return cmdutil.FlagErrorWrap(err)
		}
		sshHost = opts.SSHHost
	}

	cfg, err := opts.Config()
	if err != nil {
		return err
	}
	authCfg := cfg.Authentication()

	rawHost := opts.Hostname
	hostFromFlag := rawHost != ""
	if !hostFromFlag {
		rawHost, _ = authCfg.DefaultHost()
		if rawHost == "" {
			rawHost = ghinstance.Default()
		}
	}
	host, err := idstore.NormalizeHost(rawHost)
	if err != nil {
		if hostFromFlag {
			return cmdutil.FlagErrorWrap(err)
		}
		return fmt.Errorf("invalid default hostname %q: %w", rawHost, err)
	}

	users := loggedInUsersForHost(authCfg, host)

	var account string
	if opts.Account != "" {
		if err := idstore.ValidateAccount(opts.Account); err != nil {
			return cmdutil.FlagErrorWrap(err)
		}
		matched, ok := matchLoggedInUser(users, opts.Account)
		if !ok {
			return fmt.Errorf("account %q is not logged in on %s; run `gh auth login --hostname %s` first", opts.Account, host, host)
		}
		account = matched
	} else {
		if !opts.IO.CanPrompt() {
			return cmdutil.FlagErrorf("`--account` is required when not running interactively")
		}
		if len(users) == 0 {
			return fmt.Errorf("not logged in to %s; run `gh auth login --hostname %s` first", host, host)
		}
		defaultUser := ""
		if activeUser := activeUserForHost(authCfg, host); activeUser != "" {
			if matched, ok := matchLoggedInUser(users, activeUser); ok {
				defaultUser = matched
			}
		}
		selected, err := opts.Prompter.Select(
			fmt.Sprintf("Which %s account should identity %q use?", host, opts.Name),
			defaultUser,
			users,
		)
		if err != nil {
			return fmt.Errorf("could not prompt: %w", err)
		}
		account = users[selected]
	}

	ctx := opts.Context
	if ctx == nil {
		ctx = context.Background()
	}

	store := opts.Store()
	created, err := store.CreateIdentity(ctx, idstore.Identity{
		Name:     opts.Name,
		Host:     host,
		Account:  account,
		GitName:  gitName,
		GitEmail: gitEmail,
		SSHHost:  sshHost,
	})
	if err != nil {
		return err
	}

	cs := opts.IO.ColorScheme()
	fmt.Fprintf(opts.IO.ErrOut, "%s Created identity %s for %s account %s\n",
		cs.SuccessIcon(), cs.Bold(created.Name), created.Host, cs.Bold(created.Account))
	if created.GitName != "" {
		fmt.Fprintf(opts.IO.ErrOut, "  Git name:  %s\n", created.GitName)
	}
	if created.GitEmail != "" {
		fmt.Fprintf(opts.IO.ErrOut, "  Git email: %s\n", created.GitEmail)
	}
	if created.SSHHost != "" {
		fmt.Fprintf(opts.IO.ErrOut, "  SSH host:  %s\n", created.SSHHost)
		fmt.Fprintln(opts.IO.ErrOut, "  Note: SSH host aliases are connection names configured in ~/.ssh/config.")
		if collisions, colErr := store.FindSSHHostCollisions(created); colErr == nil && len(collisions) > 0 {
			for _, other := range collisions {
				fmt.Fprintf(opts.IO.ErrOut, "%s SSH host alias %q is already used by identity %q (%s account %s); SSH routing will fail closed until distinct aliases are configured.\n",
					cs.WarningIcon(), created.SSHHost, other.Name, other.Host, other.Account)
			}
		}
	}
	fmt.Fprintf(opts.IO.ErrOut, "  Config file: %s\n", store.IdentityPath(created.Name))
	fmt.Fprintf(opts.IO.ErrOut, "  To bind it to a repository or directory, run: %s\n",
		cs.Bold(fmt.Sprintf("gh auth use %s", created.Name)))

	return nil
}
