package use

import (
	"context"
	"os"
	"path/filepath"
	"strings"

	"github.com/MakeNowJust/heredoc"
	"github.com/cli/cli/v2/git"
	"github.com/cli/cli/v2/internal/gh"
	idstore "github.com/cli/cli/v2/internal/identity"
	"github.com/cli/cli/v2/pkg/cmdutil"
	"github.com/cli/cli/v2/pkg/iostreams"
	ghssh "github.com/cli/go-gh/v2/pkg/ssh"
	"github.com/spf13/cobra"
)

type usePrompter interface {
	Confirm(string, bool) (bool, error)
}

// UseOptions holds flags and dependencies for `gh auth use`.
type UseOptions struct {
	IO                   *iostreams.IOStreams
	Config               func() (gh.Config, error)
	GitClient            *git.Client
	Store                *idstore.Store
	Prompter             usePrompter
	Cwd                  func() (string, error)
	EnvLookup            func(string) (string, bool)
	RepoRemoteHosts      func(context.Context, *git.Client, string) ([]string, error)
	DetectSSHRemotes     func(context.Context, *git.Client, string, string) ([]idstore.SSHRemote, error)
	DetectHTTPSConflicts func(context.Context, *git.Client, string, string, string) ([]idstore.HTTPSRemote, error)
	InspectHelpers       func(context.Context, *idstore.Store, *git.Client, idstore.InspectOptions) (idstore.HelperReport, error)
	InspectSSH           func(context.Context, *idstore.Store, *git.Client, idstore.InspectSSHOptions) (idstore.SSHConfigReport, error)
	Exporter             cmdutil.Exporter
	Context              context.Context

	Target                      string
	Directory                   string
	Owner                       string
	Hostname                    string
	Unset                       bool
	View                        bool
	List                        bool
	Explain                     bool
	OverrideGitCredentialHelper bool
}

var bindingJSONFields = []string{
	"account",
	"host",
	"identity",
	"kind",
	"loggedIn",
	"path",
}

var explainJSONFields = []string{
	"cwd",
	"effective",
	"git",
	"host",
	"precedence",
	"scope",
	"warnings",
}

var useJSONFields = []string{
	"account",
	"cwd",
	"effective",
	"git",
	"host",
	"identity",
	"kind",
	"loggedIn",
	"path",
	"precedence",
	"scope",
	"warnings",
}

// NewCmdUse returns the `gh auth use` command.
func NewCmdUse(f *cmdutil.Factory, runF func(*UseOptions) error) *cobra.Command {
	opts := &UseOptions{
		IO:        f.IOStreams,
		Config:    f.Config,
		GitClient: f.GitClient,
		Store:     f.IdentityStore,
		Prompter:  f.Prompter,
		Cwd:       os.Getwd,
		EnvLookup: os.LookupEnv,
		RepoRemoteHosts: func(ctx context.Context, gc *git.Client, dir string) ([]string, error) {
			return idstore.RepoRemoteHosts(ctx, gc, dir, ghssh.NewTranslator())
		},
		DetectSSHRemotes: func(ctx context.Context, gc *git.Client, dir, host string) ([]idstore.SSHRemote, error) {
			return idstore.DetectSSHRemotes(ctx, gc, dir, host, ghssh.NewTranslator())
		},
		DetectHTTPSConflicts: idstore.DetectHTTPSUsernameConflicts,
		InspectHelpers:       idstore.InspectCredentialHelpers,
		InspectSSH:           idstore.InspectSSHConfig,
	}

	cmd := &cobra.Command{
		Use:   "use [<identity-or-account>]",
		Short: "Bind a GitHub account identity to a repository, directory, or owner",
		Long: heredoc.Docf(`
			Bind a reusable GitHub account identity to the current Git repository (and
			all of its linked worktrees), to a directory tree with %[1]s--directory%[1]s, or to a
			repository owner/organization with %[1]s--owner%[1]s.

			You can pass either a saved identity name or a logged-in account login.
			When a logged-in account name is given and no matching identity exists yet,
			%[1]sgh%[1]s creates an identity with that name automatically before binding it.

			Before binding a repository, %[1]sgh%[1]s checks HTTPS fetch and push URLs across
			all its worktrees. A URL for the selected host that names another account
			is refused without modifying configuration. URLs without a username,
			matching usernames, and %[1]sx-access-token%[1]s are allowed.

			After binding, %[1]sgh%[1]s supplies the bound account's username and matching
			credential even if Git later requests another username. A logged-out
			bound account still returns no credential.

			Repositories with SSH remotes for the target host require an identity with
			%[1]s--ssh-host <alias>%[1]s configured (otherwise binding is refused without modifying
			configuration). Owner bindings (%[1]s--owner%[1]s) require Git 2.36 or newer and take
			lower precedence than repository and directory bindings.
			Directory bindings apply the same SSH checks to existing child repositories
			and worktrees found by the bounded scan that would inherit the binding.
			More specific repository and directory bindings for that host are skipped.

			If an existing non-%[1]sgh%[1]s Git credential helper (such as macOS Keychain or
			Git Credential Manager) is active for the host, %[1]sgh%[1]s warns and asks for
			confirmation before neutralizing it inside bound scopes only; unbound
			repositories are left untouched. Directory bindings always require consent
			for current and future child repositories that inherit them, even when
			no external helper is currently visible. Pass
			%[1]s--override-git-credential-helper%[1]s to acknowledge this non-interactively.
			Blocking Git configuration conflicts cannot be overridden.

			Use %[1]s--view%[1]s to show active bindings for the current directory, %[1]s--list%[1]s to
			list all bindings, %[1]s--explain%[1]s to trace effective account precedence and live
			Git credential configuration (optionally with %[1]s--owner%[1]s), or %[1]s--unset%[1]s to
			remove a binding.
			Unsetting a binding leaves the global Git include unchanged while other
			bindings remain. The final unset removes the managed include.

			With %[1]s--json%[1]s, %[1]s--view%[1]s and %[1]s--list%[1]s accept %[1]saccount%[1]s, %[1]shost%[1]s, %[1]sidentity%[1]s,
			%[1]skind%[1]s, %[1]sloggedIn%[1]s, and %[1]spath%[1]s (emitting a JSON array), while %[1]s--explain%[1]s
			accepts %[1]scwd%[1]s, %[1]seffective%[1]s, %[1]sgit%[1]s, %[1]shost%[1]s, %[1]sprecedence%[1]s, %[1]sscope%[1]s, and
			%[1]swarnings%[1]s (emitting a JSON object).
		`, "`"),
		Example: heredoc.Doc(`
			# Bind the current repository (and its linked worktrees) to a saved identity or account
			$ gh auth use work

			# Bind a directory tree to an identity on an enterprise host
			$ gh auth use corp --directory ~/work --hostname enterprise.internal

			# Bind all HTTPS repositories owned by an organization (Git 2.36+)
			$ gh auth use work --owner acme-org

			# Bind non-interactively when another Git credential helper is configured
			$ gh auth use work --override-git-credential-helper

			# View the active binding for the current directory
			$ gh auth use --view

			# List all persistent bindings
			$ gh auth use --list

			# Explain effective account precedence and Git credential configuration
			$ gh auth use --explain
			$ gh auth use --explain --owner acme-org

			# Remove the binding for the current repository or an owner
			$ gh auth use --unset
			$ gh auth use --unset --owner acme-org
		`),
		Args: cmdutil.RangeArgs(0, 1, ""),
		RunE: func(cmd *cobra.Command, args []string) error {
			opts.Context = cmd.Context()
			if len(args) == 1 {
				opts.Target = args[0]
			}

			if cmd.Flags().Changed("hostname") {
				if strings.TrimSpace(opts.Hostname) == "" {
					return cmdutil.FlagErrorf("`--hostname` cannot be empty")
				}
				normHost, err := idstore.NormalizeHost(opts.Hostname)
				if err != nil {
					return cmdutil.FlagErrorWrap(err)
				}
				opts.Hostname = normHost
			}
			if cmd.Flags().Changed("directory") && strings.TrimSpace(opts.Directory) == "" {
				return cmdutil.FlagErrorf("`--directory` cannot be empty")
			}
			if cmd.Flags().Changed("owner") && strings.TrimSpace(opts.Owner) == "" {
				return cmdutil.FlagErrorf("`--owner` cannot be empty")
			}

			hasTarget := len(args) == 1
			if err := cmdutil.MutuallyExclusive(
				"specify only one of `<identity-or-account>`, `--unset`, `--view`, `--list`, or `--explain`",
				hasTarget, opts.Unset, opts.View, opts.List, opts.Explain,
			); err != nil {
				return err
			}
			if !hasTarget && !opts.Unset && !opts.View && !opts.List && !opts.Explain {
				return cmdutil.FlagErrorf("specify an identity or account name, or one of `--unset`, `--view`, `--list`, or `--explain`")
			}
			if opts.Directory != "" && opts.Owner != "" {
				return cmdutil.FlagErrorf("specify only one of `--directory` or `--owner`")
			}
			if opts.OverrideGitCredentialHelper && !hasTarget {
				return cmdutil.FlagErrorf("`--override-git-credential-helper` cannot be used with `--unset`, `--view`, `--list`, or `--explain`")
			}
			if opts.Directory != "" && (opts.View || opts.List || opts.Explain) {
				return cmdutil.FlagErrorf("`--directory` cannot be used with `--view`, `--list`, or `--explain`")
			}
			if opts.Owner != "" && (opts.View || opts.List) {
				return cmdutil.FlagErrorf("`--owner` cannot be used with `--view` or `--list`")
			}

			if runF != nil {
				return runF(opts)
			}
			return useRun(opts)
		},
	}

	cmd.Flags().StringVar(&opts.Directory, "directory", "", "Bind or unbind a directory tree instead of the current repository")
	cmd.Flags().StringVar(&opts.Owner, "owner", "", "Bind, unbind, or explain a repository owner/organization instead of the current repository")
	cmd.Flags().StringVarP(&opts.Hostname, "hostname", "h", "", "The hostname of the GitHub instance")
	cmd.Flags().BoolVar(&opts.Unset, "unset", false, "Remove the identity binding for the current repository, --directory, or --owner")
	cmd.Flags().BoolVar(&opts.View, "view", false, "View active identity bindings for the current directory")
	cmd.Flags().BoolVar(&opts.List, "list", false, "List all persistent identity bindings")
	cmd.Flags().BoolVar(&opts.Explain, "explain", false, "Explain effective multi-account precedence and Git credential configuration")
	cmd.Flags().BoolVar(&opts.OverrideGitCredentialHelper, "override-git-credential-helper", false, "Acknowledge Git credential helper overrides in bound scopes, including current and future inheriting repositories")
	cmdutil.AddJSONFlagsWithFieldResolver(cmd, &opts.Exporter, useJSONFields, func(_ *cobra.Command, args []string) ([]string, error) {
		return resolveUseJSONFields(len(args) > 0, opts)
	})

	return cmd
}

func resolveUseJSONFields(hasTarget bool, opts *UseOptions) ([]string, error) {
	if hasTarget || opts.Unset {
		return nil, cmdutil.FlagErrorf("`--json` can only be used with `--view`, `--list`, or `--explain`")
	}
	switch {
	case opts.Explain && !opts.View && !opts.List:
		return explainJSONFields, nil
	case (opts.View || opts.List) && !opts.Explain:
		return bindingJSONFields, nil
	case opts.Explain || opts.View || opts.List:
		// Multiple conflicting mode flags; let RunE report MutuallyExclusive.
		return useJSONFields, nil
	default:
		return nil, cmdutil.FlagErrorf("`--json` can only be used with `--view`, `--list`, or `--explain`")
	}
}

func useRun(opts *UseOptions) error {
	ctx := opts.Context

	switch {
	case opts.Unset:
		return unsetRun(ctx, opts)
	case opts.View:
		return viewRun(ctx, opts)
	case opts.List:
		return listRun(ctx, opts)
	case opts.Explain:
		return explainRun(ctx, opts)
	default:
		return bindRun(ctx, opts)
	}
}

func resolveDirectoryArg(opts *UseOptions) (string, error) {
	dir := opts.Directory
	if filepath.IsAbs(dir) {
		return dir, nil
	}
	// On Windows, a drive-relative path (such as `C:work` or `C:`) has a
	// non-empty volume name without being absolute; resolve it via filepath.Abs
	// instead of joining it onto cwd.
	if filepath.VolumeName(dir) != "" {
		return filepath.Abs(dir)
	}
	cwd, err := opts.Cwd()
	if err != nil {
		return "", err
	}
	// On Windows, a rooted path without a drive/UNC prefix (such as `\work`)
	// resolves against cwd's volume name.
	if vol := filepath.VolumeName(cwd); vol != "" && (strings.HasPrefix(dir, `\`) || strings.HasPrefix(dir, "/")) {
		return vol + dir, nil
	}
	if strings.HasSuffix(cwd, string(filepath.Separator)) || strings.HasSuffix(cwd, "/") {
		return cwd + dir, nil
	}
	// Preserve physical ".." resolution through symlinks (avoid lexical filepath.Join).
	return cwd + string(filepath.Separator) + dir, nil
}
