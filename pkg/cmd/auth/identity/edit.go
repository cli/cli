package identity

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/MakeNowJust/heredoc"
	"github.com/cli/cli/v2/git"
	idstore "github.com/cli/cli/v2/internal/identity"
	"github.com/cli/cli/v2/pkg/cmdutil"
	"github.com/cli/cli/v2/pkg/iostreams"
	"github.com/spf13/cobra"
)

// EditOptions holds flags and dependencies for `gh auth identity edit`.
type EditOptions struct {
	IO               *iostreams.IOStreams
	Store            func() *idstore.Store
	GitClient        *git.Client
	DetectSSHRemotes func(context.Context, *git.Client, string, string) ([]idstore.SSHRemote, error)
	InspectSSH       func(context.Context, *idstore.Store, *git.Client, idstore.InspectSSHOptions) (idstore.SSHConfigReport, error)
	EnvLookup        func(string) (string, bool)
	Context          context.Context

	Name            string
	GitName         string
	GitNameChanged  bool
	GitEmail        string
	GitEmailChanged bool
	ClearGit        bool
	SSHHost         string
	SSHHostChanged  bool
	ClearSSH        bool
}

// NewCmdEdit returns the `gh auth identity edit` command.
func NewCmdEdit(f *cmdutil.Factory, runF func(*EditOptions) error) *cobra.Command {
	opts := &EditOptions{
		IO:               f.IOStreams,
		Store:            defaultStoreFunc(f),
		GitClient:        f.GitClient,
		DetectSSHRemotes: idstore.DetectSSHRemotes,
		InspectSSH:       idstore.InspectSSHConfig,
		EnvLookup:        os.LookupEnv,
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

			Optional %[1]s--ssh-host%[1]s configures an SSH host alias from %[1]s~/.ssh/config%[1]s for
			scoped SSH routing inside scopes bound to this identity, and %[1]s--clear-ssh%[1]s
			removes it.
		`, "`"),
		Example: heredoc.Doc(`
			# Set Git commit author name and email for an identity
			$ gh auth identity edit work --git-name "Ada Lovelace" --git-email ada@corp.example

			# Update only the Git email while keeping the existing Git name
			$ gh auth identity edit work --git-email ada.lovelace@corp.example

			# Remove Git commit attribution from an identity
			$ gh auth identity edit work --clear-git

			# Configure or clear an SSH host alias from ~/.ssh/config
			$ gh auth identity edit work --ssh-host github-work
			$ gh auth identity edit work --clear-ssh
		`),
		Args: cmdutil.ExactArgs(1, "cannot edit identity: name argument required"),
		RunE: func(cmd *cobra.Command, args []string) error {
			opts.Context = cmd.Context()
			opts.Name = args[0]
			opts.GitNameChanged = cmd.Flags().Changed("git-name")
			opts.GitEmailChanged = cmd.Flags().Changed("git-email")
			opts.SSHHostChanged = cmd.Flags().Changed("ssh-host")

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
	cmd.Flags().StringVar(&opts.SSHHost, "ssh-host", "", "SSH host alias from ~/.ssh/config to use inside scopes bound to this identity")
	cmd.Flags().BoolVar(&opts.ClearSSH, "clear-ssh", false, "Remove SSH host alias from this identity")

	return cmd
}

func validateEditFlags(opts *EditOptions) error {
	if opts.ClearGit && (opts.GitNameChanged || opts.GitEmailChanged) {
		return cmdutil.FlagErrorf("cannot use `--clear-git` with `--git-name` or `--git-email`")
	}
	if opts.ClearSSH && opts.SSHHostChanged {
		return cmdutil.FlagErrorf("cannot use `--clear-ssh` with `--ssh-host`")
	}
	if !opts.ClearGit && !opts.GitNameChanged && !opts.GitEmailChanged && !opts.ClearSSH && !opts.SSHHostChanged {
		return cmdutil.FlagErrorf("specify at least one of `--git-name`, `--git-email`, `--clear-git`, `--ssh-host`, or `--clear-ssh`")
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
	if opts.SSHHostChanged {
		if strings.TrimSpace(opts.SSHHost) == "" {
			return cmdutil.FlagErrorf("`--ssh-host` cannot be empty; use `--clear-ssh` to remove the SSH host alias")
		}
		if err := idstore.ValidateSSHHost(opts.SSHHost); err != nil {
			return cmdutil.FlagErrorWrap(err)
		}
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
	cs := opts.IO.ColorScheme()

	// When enabling or updating --ssh-host on an identity that already has
	// active bindings, validate SSH config compatibility across those existing
	// bound scopes before mutating disk or auth.gitconfig.
	if opts.SSHHostChanged {
		current, getErr := store.GetIdentity(opts.Name)
		if getErr != nil {
			return getErr
		}
		existingBindings, listErr := store.BindingsForIdentity(current.Name)
		if listErr != nil {
			return listErr
		}
		if len(existingBindings) > 0 {
			if err := checkExistingBindingsSSHCompat(ctx, opts, store, current, existingBindings); err != nil {
				return err
			}
		}
	}

	updated, err := store.UpdateIdentity(ctx, opts.Name, func(id *idstore.Identity) error {
		if opts.ClearGit {
			id.GitName = ""
			id.GitEmail = ""
		} else {
			if opts.GitNameChanged {
				id.GitName = opts.GitName
			}
			if opts.GitEmailChanged {
				id.GitEmail = opts.GitEmail
			}
		}
		if opts.ClearSSH {
			id.SSHHost = ""
		} else if opts.SSHHostChanged {
			id.SSHHost = opts.SSHHost
		}
		return nil
	})
	if err != nil {
		return err
	}

	bindings, bindErr := store.BindingsForIdentity(updated.Name)

	switch {
	case opts.ClearGit && !opts.ClearSSH && !opts.SSHHostChanged:
		fmt.Fprintf(opts.IO.ErrOut, "%s Cleared Git attribution on identity %s\n",
			cs.SuccessIcon(), cs.Bold(updated.Name))
	case opts.ClearSSH && !opts.ClearGit && !opts.GitNameChanged && !opts.GitEmailChanged:
		fmt.Fprintf(opts.IO.ErrOut, "%s Cleared SSH host alias on identity %s\n",
			cs.SuccessIcon(), cs.Bold(updated.Name))
	default:
		fmt.Fprintf(opts.IO.ErrOut, "%s Updated identity %s\n",
			cs.SuccessIcon(), cs.Bold(updated.Name))
		if updated.GitName != "" {
			fmt.Fprintf(opts.IO.ErrOut, "  Git name:  %s\n", updated.GitName)
		}
		if updated.GitEmail != "" {
			fmt.Fprintf(opts.IO.ErrOut, "  Git email: %s\n", updated.GitEmail)
		}
		if updated.SSHHost != "" {
			fmt.Fprintf(opts.IO.ErrOut, "  SSH host:  %s\n", updated.SSHHost)
		}
	}

	if opts.SSHHostChanged && updated.SSHHost != "" {
		fmt.Fprintln(opts.IO.ErrOut, "  Note: SSH host aliases are connection names configured in ~/.ssh/config.")
		if collisions, colErr := store.FindSSHHostCollisions(updated); colErr == nil && len(collisions) > 0 {
			for _, other := range collisions {
				fmt.Fprintf(opts.IO.ErrOut, "%s SSH host alias %q is already used by identity %q (%s account %s); SSH routing will fail closed until distinct aliases are configured.\n",
					cs.WarningIcon(), updated.SSHHost, other.Name, other.Host, other.Account)
			}
		}
	}

	if bindErr == nil {
		if len(bindings) > 0 {
			fmt.Fprintf(opts.IO.ErrOut, "  Applies to %d bound %s.\n",
				len(bindings), pluralize(len(bindings), "scope", "scopes"))
			for _, warn := range store.NestedAttributionWarnings(updated, bindings) {
				fmt.Fprintf(opts.IO.ErrOut, "%s %s\n", cs.WarningIcon(), warn)
			}
			if opts.ClearSSH {
				detectSSH := opts.DetectSSHRemotes
				if detectSSH == nil {
					detectSSH = idstore.DetectSSHRemotes
				}
				for _, b := range bindings {
					if b.Kind != idstore.ScopeRepository {
						continue
					}
					if sshRemotes, sshErr := detectSSH(ctx, opts.GitClient, b.Path, updated.Host); sshErr == nil && len(sshRemotes) > 0 {
						fmt.Fprintf(opts.IO.ErrOut, "%s Bound repository %s has SSH %s for %s; scoped SSH routing was removed and SSH operations will stop using a managed alias (or fail closed under a parent SSH binding) until `--ssh-host` is set again or remotes switch to HTTPS.\n",
							cs.WarningIcon(), b.Path, pluralize(len(sshRemotes), "remote", "remotes"), updated.Host)
					}
				}
			}
		} else {
			fmt.Fprintf(opts.IO.ErrOut, "  No active bindings yet. Run %s to bind a repository or directory.\n",
				cs.Bold(fmt.Sprintf("gh auth use %s", updated.Name)))
		}
	}

	return nil
}

func checkExistingBindingsSSHCompat(
	ctx context.Context,
	opts *EditOptions,
	store *idstore.Store,
	current idstore.Identity,
	existingBindings []idstore.Binding,
) error {
	inspectSSH := opts.InspectSSH
	if inspectSSH == nil {
		inspectSSH = idstore.InspectSSHConfig
	}
	allBindings, _ := store.ListBindings()

	var (
		scopeDirs []string
		hasOwner  bool
	)
	for _, b := range existingBindings {
		switch b.Kind {
		case idstore.ScopeOwner:
			hasOwner = true
		case idstore.ScopeRepository:
			repoDir := b.Path
			if filepath.Base(repoDir) == ".git" {
				repoDir = filepath.Dir(repoDir)
			}
			if _, statErr := os.Stat(repoDir); statErr != nil {
				continue
			}
			if repoScope, scopeErr := idstore.ResolveRepoScope(ctx, opts.GitClient, repoDir); scopeErr == nil && len(repoScope.WorktreePaths) > 0 {
				scopeDirs = append(scopeDirs, repoScope.WorktreePaths...)
			} else {
				scopeDirs = append(scopeDirs, repoDir)
			}
		case idstore.ScopeDirectory:
			if _, statErr := os.Stat(b.Path); statErr != nil {
				continue
			}
			scopeDirs = append(scopeDirs, b.Path)
			discovery := idstore.DiscoverChildRepoScopeDirs(ctx, opts.GitClient, b.Path)
			for _, childDir := range discovery.ScopeDirs {
				if idstore.HasMoreSpecificBinding(ctx, opts.GitClient, allBindings, current.Host, b.Path, childDir) {
					continue
				}
				scopeDirs = append(scopeDirs, childDir)
			}
		}
	}

	var blocking []idstore.SSHConfigIssue
	seen := map[string]bool{}
	collect := func(rep idstore.SSHConfigReport) {
		for _, issue := range rep.Blocking {
			k := issue.Scope + "\x00" + issue.Origin + "\x00" + issue.Key + "\x00" + issue.Reason
			if !seen[k] {
				seen[k] = true
				blocking = append(blocking, issue)
			}
		}
	}

	if len(scopeDirs) > 0 {
		rep, err := inspectSSH(ctx, store, opts.GitClient, idstore.InspectSSHOptions{
			ScopeDirs: scopeDirs,
			EnvLookup: opts.EnvLookup,
		})
		if err != nil {
			return err
		}
		collect(rep)
	}
	if hasOwner {
		rep, err := inspectSSH(ctx, store, opts.GitClient, idstore.InspectSSHOptions{
			GlobalOnly: true,
			EnvLookup:  opts.EnvLookup,
		})
		if err != nil {
			return err
		}
		collect(rep)
	}

	if len(blocking) == 0 {
		return nil
	}

	cs := opts.IO.ColorScheme()
	fmt.Fprintf(opts.IO.ErrOut, "%s Cannot set `--ssh-host` %q on identity %q because conflicting Git SSH settings take precedence in bound scopes:\n",
		cs.FailureIcon(), opts.SSHHost, current.Name)
	for _, issue := range blocking {
		fmt.Fprintf(opts.IO.ErrOut, "  - [%s] %s = %s (%s): %s\n", issue.Scope, issue.Key, issue.Value, issue.Origin, issue.Reason)
	}
	fmt.Fprintln(opts.IO.ErrOut, "  Remove or update those Git SSH settings and retry. No configuration was modified.")
	return cmdutil.SilentError
}
