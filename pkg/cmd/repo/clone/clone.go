package clone

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"

	"github.com/MakeNowJust/heredoc"
	"github.com/cli/cli/v2/api"
	"github.com/cli/cli/v2/git"
	"github.com/cli/cli/v2/internal/authresolve"
	"github.com/cli/cli/v2/internal/gh"
	"github.com/cli/cli/v2/internal/ghrepo"
	"github.com/cli/cli/v2/internal/identity"
	"github.com/cli/cli/v2/pkg/cmdutil"
	"github.com/cli/cli/v2/pkg/iostreams"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

type CloneOptions struct {
	HttpClient      func() (*http.Client, error)
	GitClient       *git.Client
	Config          func() (gh.Config, error)
	IO              *iostreams.IOStreams
	AccountResolver *authresolve.Resolver
	IdentityStore   *identity.Store
	ExecutablePath  string
	EnvLookup       func(string) (string, bool)

	GitArgs      []string
	Repository   string
	UpstreamName string
	NoUpstream   bool
}

func NewCmdClone(f *cmdutil.Factory, runF func(*CloneOptions) error) *cobra.Command {
	opts := &CloneOptions{
		IO:              f.IOStreams,
		HttpClient:      f.HttpClient,
		GitClient:       f.GitClient,
		Config:          f.Config,
		AccountResolver: f.AccountResolver,
		IdentityStore:   f.IdentityStore,
		ExecutablePath:  f.ExecutablePath,
		EnvLookup:       os.LookupEnv,
	}

	cmd := &cobra.Command{
		DisableFlagsInUseLine: true,

		Use:   "clone <repository> [<directory>] [-- <gitflags>...]",
		Args:  cmdutil.MinimumArgs(1, "cannot clone: repository argument required"),
		Short: "Clone a repository locally",
		Long: heredoc.Docf(`
			Clone a GitHub repository locally. Pass additional %[1]sgit clone%[1]s flags by listing
			them after %[1]s--%[1]s.

			If the %[1]sOWNER/%[1]s portion of the %[1]sOWNER/REPO%[1]s repository argument is omitted, it
			defaults to the name of the authenticating user.

			When a protocol scheme is not provided in the repository argument, the %[1]sgit_protocol%[1]s will be
			chosen from your configuration, which can be checked via %[1]sgh config get git_protocol%[1]s. If the protocol
			scheme is provided, the repository will be cloned using the specified protocol.

			If the repository is a fork, its parent repository will be added as an additional
			git remote called %[1]supstream%[1]s. The remote name can be configured using %[1]s--upstream-remote-name%[1]s.
			The %[1]s--upstream-remote-name%[1]s option supports an %[1]s@owner%[1]s value which will name
			the remote after the owner of the parent repository.

			If the repository is a fork, its parent repository will be set as the default remote repository.
			To skip this behavior, use %[1]s--no-upstream%[1]s.
		`, "`"),
		Example: heredoc.Doc(`
			# Clone a repository from a specific org
			$ gh repo clone cli/cli

			# Clone a repository from your own account
			$ gh repo clone myrepo

			# Clone a repo, overriding git protocol configuration
			$ gh repo clone https://github.com/cli/cli
			$ gh repo clone git@github.com:cli/cli.git

			# Clone a repository to a custom directory
			$ gh repo clone cli/cli workspace/cli

			# Clone a repository with additional git clone flags
			$ gh repo clone cli/cli -- --depth=1

			# Clone a fork without adding an upstream remote
			$ gh repo clone myfork --no-upstream
		`),
		RunE: func(cmd *cobra.Command, args []string) error {
			opts.Repository = args[0]
			opts.GitArgs = args[1:]

			if runF != nil {
				return runF(opts)
			}

			return cloneRun(opts)
		},
	}

	cmd.Flags().StringVarP(&opts.UpstreamName, "upstream-remote-name", "u", "upstream", "Upstream remote name when cloning a fork")
	cmd.Flags().BoolVar(&opts.NoUpstream, "no-upstream", false, "Do not add an upstream remote when cloning a fork")
	cmd.MarkFlagsMutuallyExclusive("upstream-remote-name", "no-upstream")
	cmd.SetFlagErrorFunc(func(cmd *cobra.Command, err error) error {
		if err == pflag.ErrHelp {
			return err
		}
		return cmdutil.FlagErrorf("%w\nSeparate git clone flags with '--'.", err)
	})

	return cmd
}

func cloneRun(opts *CloneOptions) error {
	httpClient, err := opts.HttpClient()
	if err != nil {
		return err
	}

	cfg, err := opts.Config()
	if err != nil {
		return err
	}

	apiClient := api.NewClientFromHTTP(httpClient)

	repositoryIsURL := strings.Contains(opts.Repository, ":")
	repositoryIsFullName := !repositoryIsURL && strings.Contains(opts.Repository, "/")

	var repo ghrepo.Interface
	var protocol string

	if repositoryIsURL {
		initialURL, err := git.ParseURL(opts.Repository)
		if err != nil {
			return err
		}

		repoURL := simplifyURL(initialURL)
		repo, err = ghrepo.FromURL(repoURL)
		if err != nil {
			return err
		}
		if repoURL.Scheme == "git+ssh" {
			repoURL.Scheme = "ssh"
		}
		protocol = repoURL.Scheme
	} else {
		var fullName string
		if repositoryIsFullName {
			fullName = opts.Repository
		} else {
			host, _ := cfg.Authentication().DefaultHost()
			currentUser, err := api.CurrentLoginName(apiClient, host)
			if err != nil {
				return err
			}
			fullName = currentUser + "/" + opts.Repository
		}

		repo, err = ghrepo.FromFullName(fullName)
		if err != nil {
			return err
		}

		protocol = cfg.GitProtocol(repo.RepoHost()).Value
	}

	wantsWiki := strings.HasSuffix(repo.RepoName(), ".wiki")
	if wantsWiki {
		repoName := strings.TrimSuffix(repo.RepoName(), ".wiki")
		repo = ghrepo.NewWithHost(repo.RepoOwner(), repoName, repo.RepoHost())
	}

	// Load the repo from the API to get the username/repo name in its
	// canonical capitalization
	canonicalRepo, err := api.GitHubRepo(apiClient, repo)
	if err != nil {
		return err
	}
	canonicalCloneURL, err := remoteURL(canonicalRepo, protocol)
	if err != nil {
		return err
	}

	// If repo HasWikiEnabled and wantsWiki is true then create a new clone URL
	if wantsWiki {
		if !canonicalRepo.HasWikiEnabled {
			return fmt.Errorf("The '%s' repository does not have a wiki", ghrepo.FullName(canonicalRepo))
		}
		canonicalCloneURL = strings.TrimSuffix(canonicalCloneURL, ".git") + ".wiki.git"
	}

	gitClient := opts.GitClient
	ctx := context.Background()
	cloneMods, cloneIdentity, err := sshCloneCommandModifiers(ctx, opts, cfg, canonicalRepo.RepoHost(), canonicalRepo.RepoOwner(), protocol, "")
	if err != nil {
		return err
	}
	cloneDir, err := gitClient.Clone(ctx, canonicalCloneURL, opts.GitArgs, cloneMods...)
	if err != nil {
		return err
	}

	// If the repo is a fork, add the parent as an upstream remote and set the parent as the default repo.
	if canonicalRepo.Parent != nil {
		gc := gitClient.Copy()
		gc.RepoDir = cloneDir

		if opts.NoUpstream {
			if err := gc.SetRemoteResolution(ctx, "origin", "base"); err != nil {
				return err
			}
		} else {
			protocol := cfg.GitProtocol(canonicalRepo.Parent.RepoHost()).Value
			upstreamURL, err := remoteURL(canonicalRepo.Parent, protocol)
			if err != nil {
				return err
			}

			upstreamName := opts.UpstreamName
			if opts.UpstreamName == "@owner" {
				upstreamName = canonicalRepo.Parent.RepoOwner()
			}

			if _, err := gc.AddRemote(ctx, upstreamName, upstreamURL, []string{canonicalRepo.Parent.DefaultBranchRef.Name}); err != nil {
				return err
			}

			fallbackIdentity := ""
			if cloneIdentity != "" && strings.EqualFold(canonicalRepo.Parent.RepoHost(), canonicalRepo.RepoHost()) {
				fallbackIdentity = cloneIdentity
			}
			upstreamMods, _, err := sshCloneCommandModifiers(ctx, opts, cfg, canonicalRepo.Parent.RepoHost(), canonicalRepo.Parent.RepoOwner(), protocol, fallbackIdentity)
			if err != nil {
				return err
			}
			if err := gc.Fetch(ctx, upstreamName, "", upstreamMods...); err != nil {
				return err
			}

			if err := gc.SetRemoteBranches(ctx, upstreamName, `*`); err != nil {
				return err
			}

			if err := gc.SetRemoteResolution(ctx, upstreamName, "base"); err != nil {
				return err
			}

			connectedToTerminal := opts.IO.IsStdoutTTY()
			if connectedToTerminal {
				cs := opts.IO.ColorScheme()
				fmt.Fprintf(opts.IO.ErrOut, "%s Repository %s set as the default repository. To learn more about the default repository, run: gh repo set-default --help\n", cs.WarningIcon(), cs.Bold(ghrepo.FullName(canonicalRepo.Parent)))
			}
		}
	}
	return nil
}

func remoteURL(repo *api.Repository, protocol string) (string, error) {
	if protocol != "ssh" {
		return ghrepo.FormatRemoteURL(repo, protocol), nil
	}
	if repo.SSHURL == "" {
		return "", fmt.Errorf("invalid API response: repository %s is missing sshUrl", ghrepo.FullName(repo))
	}
	return repo.SSHURL, nil
}

// sshCloneCommandModifiers injects GIT_SSH_COMMAND (`gh auth git-ssh`) ONLY
// when cloning over SSH and the resolved account/binding for (host, owner)
// selects an identity with SSHHost configured, preserving any pre-existing
// GIT_SSH_COMMAND in GH_IDENTITY_SSH_COMMAND. When an authoritative env token
// is set for host and an SSH-enabled identity would govern, it fails closed so
// Git does not silently fall back to OpenSSH's default key. Returns nil with
// zero side effects for HTTPS clones or identities without SSHHost.
func sshCloneCommandModifiers(ctx context.Context, opts *CloneOptions, cfg gh.Config, host, owner, protocol, fallbackIdentity string) ([]git.CommandModifier, string, error) {
	if protocol != "ssh" {
		return nil, "", nil
	}
	normHost, err := identity.NormalizeHost(host)
	if err != nil {
		return nil, "", nil //nolint:nilerr
	}

	store := opts.IdentityStore

	resolvedIdentity := ""
	hasExplicitBinding := false
	sel := opts.AccountResolver.Selection()
	if sel.Account != "" {
		allIDs, listErr := store.ListIdentities()
		if listErr != nil {
			return nil, "", listErr
		}
		if chosen, found, findErr := identity.FindSSHIdentityForAccount(allIDs, normHost, sel.Account); findErr != nil {
			return nil, "", findErr
		} else if found {
			resolvedIdentity = chosen.Name
		}
	} else if sp := opts.AccountResolver.ScopeProvider(); sp != nil {
		match, ok, err := sp.ResolveScopeForOwner(ctx, normHost, owner)
		if err != nil {
			return nil, "", err
		}
		if ok {
			hasExplicitBinding = true
			id, idErr := store.GetIdentity(match.Identity)
			if idErr != nil {
				if fallbackIdentity != "" {
					return nil, "", fmt.Errorf("loading bound identity %q: %w", match.Identity, idErr)
				}
			} else if id.SSHHost != "" {
				resolvedIdentity = id.Name
			} else if fallbackIdentity != "" {
				return nil, "", fmt.Errorf("identity %[1]q has no SSH host alias; run `gh auth identity edit %[1]s --ssh-host <alias>`", id.Name)
			}
		}
	}

	if resolvedIdentity == "" && !hasExplicitBinding && fallbackIdentity != "" {
		if id, idErr := store.GetIdentity(fallbackIdentity); idErr == nil && strings.EqualFold(id.Host, normHost) && id.SSHHost != "" {
			resolvedIdentity = id.Name
		}
	}

	if resolvedIdentity == "" {
		return nil, "", nil
	}

	if cred, hasEnvToken := cfg.Authentication().EnvToken(normHost); hasEnvToken {
		return nil, "", &identity.EnvTokenSSHConflictError{
			Host:   normHost,
			EnvVar: cred.Source,
			Action: "clone over HTTPS",
		}
	}

	ghPath := opts.ExecutablePath
	if ghPath == "" {
		ghPath = opts.GitClient.GhPath
	}
	sshCmd := identity.FormatGitSSHCommand(ghPath)

	overrides := make([]string, 0, 4)
	if existingPreserved, ok := opts.EnvLookup(identity.EnvIdentitySSHCommand); !ok || strings.TrimSpace(existingPreserved) == "" {
		if existingSSH, ok := opts.EnvLookup("GIT_SSH_COMMAND"); ok && strings.TrimSpace(existingSSH) != "" && !identity.IsGHGitSSHCommand(existingSSH) {
			overrides = append(overrides, identity.EnvIdentitySSHCommand+"="+existingSSH)
		}
	}
	overrides = append(overrides, "GIT_SSH_COMMAND="+sshCmd)
	if fallbackIdentity != "" && resolvedIdentity == fallbackIdentity {
		overrides = append(overrides, identity.EnvIdentitySSHIdentity+"="+resolvedIdentity)
	}
	if existingVariant, ok := opts.EnvLookup("GIT_SSH_VARIANT"); !ok || strings.TrimSpace(existingVariant) == "" {
		overrides = append(overrides, "GIT_SSH_VARIANT=ssh")
	}

	return []git.CommandModifier{git.WithEnv(overrides...)}, resolvedIdentity, nil
}

// simplifyURL strips given URL of extra parts like extra path segments (i.e.,
// anything beyond `/owner/repo`), query strings, or fragments. This function
// never returns an error.
//
// The rationale behind this function is to let users clone a repo with any
// URL related to the repo; like:
//   - (Tree)              github.com/owner/repo/blob/main/foo/bar
//   - (Deep-link to line) github.com/owner/repo/blob/main/foo/bar#L168
//   - (Issue/PR comment)  github.com/owner/repo/pull/999#issue-9999999999
//   - (Commit history)    github.com/owner/repo/commits/main/?author=foo
func simplifyURL(u *url.URL) *url.URL {
	result := &url.URL{
		Scheme: u.Scheme,
		User:   u.User,
		Host:   u.Host,
		Path:   u.Path,
	}

	pathParts := strings.SplitN(strings.Trim(u.Path, "/"), "/", 3)
	if len(pathParts) <= 2 {
		return result
	}

	result.Path = strings.Join(pathParts[0:2], "/")
	return result
}
