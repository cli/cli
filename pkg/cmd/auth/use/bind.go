package use

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/cli/cli/v2/git"
	"github.com/cli/cli/v2/internal/authresolve"
	"github.com/cli/cli/v2/internal/gh"
	idstore "github.com/cli/cli/v2/internal/identity"
	"github.com/cli/cli/v2/internal/text"
	"github.com/cli/cli/v2/pkg/cmdutil"
)

func bindRun(ctx context.Context, opts *UseOptions) error {
	target := strings.TrimSpace(opts.Target)
	if target == "" {
		return cmdutil.FlagErrorf("identity or account name cannot be empty")
	}
	flagHost := opts.Hostname

	// 1. Resolve target scope first (read-only) so repo remote hosts can inform
	// hybrid host selection when binding a repository without --hostname.
	var (
		scopeKind              idstore.ScopeKind
		scopePath              string
		repoDir                string
		inspectDirs            []string
		childScopeDirs         []string
		partialChildInspection bool
	)
	if opts.Owner != "" {
		normOwner, err := idstore.NormalizeOwner(opts.Owner)
		if err != nil {
			return cmdutil.FlagErrorWrap(err)
		}
		if err := idstore.CheckGitVersionForOwner(ctx, opts.GitClient); err != nil {
			return err
		}
		scopeKind = idstore.ScopeOwner
		scopePath = normOwner
	} else if opts.Directory != "" {
		dirArg, err := resolveDirectoryArg(opts)
		if err != nil {
			return err
		}
		canonDir, err := idstore.ValidateDirectoryScope(ctx, opts.GitClient, dirArg)
		if err != nil {
			return err
		}
		scopeKind = idstore.ScopeDirectory
		scopePath = canonDir
		discovery := idstore.DiscoverChildRepoScopeDirs(ctx, opts.GitClient, canonDir)
		inspectDirs = []string{canonDir}
		childScopeDirs = discovery.ScopeDirs
		partialChildInspection = discovery.Partial
	} else {
		cwd, err := opts.Cwd()
		if err != nil {
			return err
		}
		repoScope, err := idstore.ResolveRepoScope(ctx, opts.GitClient, cwd)
		if err != nil {
			return err
		}
		scopeKind = idstore.ScopeRepository
		scopePath = repoScope.CommonDir
		repoDir = cwd
		inspectDirs = repoScope.WorktreePaths
		if len(inspectDirs) == 0 {
			inspectDirs = []string{cwd}
		}
	}

	// 2. Hybrid identity resolution (read-only).
	cfg, err := opts.Config()
	if err != nil {
		return err
	}
	authCfg := cfg.Authentication()
	store := opts.Store

	resolvedID, autoCreate, err := resolveTargetIdentity(ctx, opts, store, authCfg, target, flagHost, scopeKind, repoDir)
	if err != nil {
		return err
	}

	// Child repositories with a more specific binding do not inherit this
	// directory's remote checks or helper overrides.
	if scopeKind == idstore.ScopeDirectory && len(childScopeDirs) > 0 {
		existingBindings, err := store.ListBindings()
		if err != nil {
			return err
		}
		childScopeDirs = idstore.FilterChildRepoScopeDirs(ctx, opts.GitClient, existingBindings, resolvedID.Host, scopePath, childScopeDirs)
		inspectDirs = append(inspectDirs, childScopeDirs...)
	}

	// 3. Check HTTPS usernames and SSH remotes before any configuration write.
	// Refuse repositories with SSH remotes targeting the identity's host
	// across the main checkout and all linked worktrees unless the identity
	// opts into scoped SSH routing via --ssh-host. Even when --ssh-host is set,
	// refuse gist.<host> SSH remotes because --ssh-host only routes resolvedID.Host.
	if scopeKind == idstore.ScopeRepository {
		conflicts, err := detectHTTPSConflictsAcrossWorktrees(ctx, opts.DetectHTTPSConflicts, opts.GitClient, inspectDirs, resolvedID.Host, resolvedID.Account)
		if err != nil {
			return err
		}
		if len(conflicts) > 0 {
			return formatHTTPSUsernameRefusalError(resolvedID, conflicts)
		}

		sshRemotes, err := detectSSHAcrossWorktrees(ctx, opts.DetectSSHRemotes, opts.GitClient, inspectDirs, resolvedID.Host)
		if err != nil {
			return err
		}
		if err := sshRemoteRefusal(resolvedID, autoCreate, sshRemotes); err != nil {
			return err
		}
	}
	if scopeKind == idstore.ScopeDirectory {
		var childErrors []error
		for _, dir := range childScopeDirs {
			remotes, err := detectSSHAcrossWorktrees(ctx, opts.DetectSSHRemotes, opts.GitClient, []string{dir}, resolvedID.Host)
			if err != nil {
				return fmt.Errorf("inspecting SSH remotes in repository %q: %w", dir, err)
			}
			if err := sshRemoteRefusal(resolvedID, autoCreate, remotes); err != nil {
				childErrors = append(childErrors, fmt.Errorf("repository %q: %w", dir, err))
			}
		}
		if len(childErrors) > 0 {
			return fmt.Errorf("cannot bind directory for %s because child repositories would inherit unsupported SSH remotes:\n%w",
				resolvedID.Host, errors.Join(childErrors...))
		}
	}

	// 4. Inspect Git >= 2.26 and effective Git credential helpers before any
	// disk write (blocking conflicts fail; overridable helpers warn and ask).
	report, err := opts.InspectHelpers(ctx, store, opts.GitClient, idstore.InspectOptions{
		Host:       resolvedID.Host,
		Account:    resolvedID.Account,
		ScopeDirs:  inspectDirs,
		GlobalOnly: scopeKind == idstore.ScopeOwner,
	})
	if err != nil {
		return err
	}

	cs := opts.IO.ColorScheme()
	if partialChildInspection {
		fmt.Fprintf(opts.IO.ErrOut, "%s Note: directory inspection skipped unreadable or deeply nested subdirectories beyond the scan limit; inspect nested repositories individually if Git credential conflicts occur.\n",
			cs.WarningIcon())
	}
	if len(report.Blocking) > 0 {
		fmt.Fprintf(opts.IO.ErrOut, "%s Cannot bind %s for %s because conflicting Git credential settings take precedence:\n",
			cs.FailureIcon(), string(scopeKind), resolvedID.Host)
		for _, c := range report.Blocking {
			safeKey := idstore.SanitizeCredentialKey(c.Key)
			if strings.HasSuffix(c.Key, ".helper") {
				fmt.Fprintf(opts.IO.ErrOut, "  - [%s] %s = %s (%s): %s\n", c.Scope, safeKey, idstore.FormatHelperDisplay(c.Value), c.Origin, c.Reason)
			} else {
				fmt.Fprintf(opts.IO.ErrOut, "  - [%s] %s = %q (%s): %s\n", c.Scope, safeKey, c.Value, c.Origin, c.Reason)
			}
		}
		fmt.Fprintln(opts.IO.ErrOut, "  Remove or update those Git config entries and retry. No configuration was modified.")
		return cmdutil.SilentError
	}

	if resolvedID.SSHHost != "" {
		sshReport, err := opts.InspectSSH(ctx, store, opts.GitClient, idstore.InspectSSHOptions{
			ScopeDirs:  inspectDirs,
			GlobalOnly: scopeKind == idstore.ScopeOwner,
			EnvLookup:  opts.EnvLookup,
		})
		if err != nil {
			return err
		}
		if len(sshReport.Blocking) > 0 {
			fmt.Fprintf(opts.IO.ErrOut, "%s Cannot bind %s with SSH host alias %q because conflicting Git SSH settings take precedence:\n",
				cs.FailureIcon(), string(scopeKind), resolvedID.SSHHost)
			for _, issue := range sshReport.Blocking {
				fmt.Fprintf(opts.IO.ErrOut, "  - [%s] %s = %s (%s): %s\n", issue.Scope, issue.Key, issue.Value, issue.Origin, issue.Reason)
			}
			fmt.Fprintln(opts.IO.ErrOut, "  Remove or update those Git SSH settings and retry. No configuration was modified.")
			return cmdutil.SilentError
		}
	}

	if len(report.Overridable) > 0 {
		fmt.Fprintf(opts.IO.ErrOut, "%s Found %s active for %s:\n",
			cs.WarningIcon(), text.Pluralize(len(report.Overridable), "existing non-`gh` Git credential helper"), resolvedID.Host)
		for _, h := range report.Overridable {
			fmt.Fprintf(opts.IO.ErrOut, "  - [%s] %s = %s (%s)\n", h.Scope, idstore.SanitizeCredentialKey(h.Key), idstore.FormatHelperDisplay(h.Value), h.Origin)
		}
		fmt.Fprintf(opts.IO.ErrOut, "  Binding will neutralize existing credential helpers for %s inside bound scopes only; unbound repositories are not modified.\n", resolvedID.Host)
	}

	directoryConsent := scopeKind == idstore.ScopeDirectory
	if directoryConsent {
		fmt.Fprintf(opts.IO.ErrOut, "%s Directory binding can override Git credential helpers for %s in current and future child repositories that inherit it.\n",
			cs.WarningIcon(), resolvedID.Host)
	}
	if directoryConsent || len(report.Overridable) > 0 {
		if !opts.OverrideGitCredentialHelper {
			if !opts.IO.CanPrompt() {
				if directoryConsent {
					return cmdutil.FlagErrorf("directory bindings require consent for current and future child repositories; re-run with `--override-git-credential-helper` to acknowledge Git credential helper overrides")
				}
				return cmdutil.FlagErrorf("existing Git credential helper(s) active for %s; re-run with `--override-git-credential-helper` to override them inside bound scopes (unbound repositories are not modified)", resolvedID.Host)
			}
			prompt := fmt.Sprintf("Override existing Git credential helpers for %s inside bound scopes?", resolvedID.Host)
			if directoryConsent {
				prompt = fmt.Sprintf("Allow Git credential helper overrides for %s in current and future child repositories inheriting this directory binding?", resolvedID.Host)
			}
			confirmed, err := opts.Prompter.Confirm(prompt, false)
			if err != nil {
				return fmt.Errorf("could not prompt: %w", err)
			}
			if !confirmed {
				return cmdutil.CancelError
			}
		}
	}

	// 5. Atomically persist the identity (when auto-created) and binding.
	binding := idstore.Binding{
		Identity: resolvedID.Name,
		Host:     resolvedID.Host,
		Kind:     scopeKind,
		Path:     scopePath,
	}

	if autoCreate {
		created, err := store.CreateIdentityAndBind(ctx, resolvedID, binding)
		if err != nil {
			return err
		}
		fmt.Fprintf(opts.IO.ErrOut, "%s Created identity %s for %s account %s\n",
			cs.SuccessIcon(), cs.Bold(created.Name), created.Host, cs.Bold(created.Account))
		fmt.Fprintf(opts.IO.ErrOut, "  Inspect, edit, or remove it later with %s, %s, or %s\n",
			cs.Bold(fmt.Sprintf("gh auth identity view %s", created.Name)),
			cs.Bold(fmt.Sprintf("gh auth identity edit %s", created.Name)),
			cs.Bold(fmt.Sprintf("gh auth identity delete %s", created.Name)))
		fmt.Fprintf(opts.IO.ErrOut, "%s Bound %s (%s) to identity %s (%s account %s)\n",
			cs.SuccessIcon(), string(scopeKind), scopePath, cs.Bold(created.Name), created.Host, cs.Bold(created.Account))
		for _, warn := range store.NestedAttributionWarnings(created, []idstore.Binding{binding}) {
			fmt.Fprintf(opts.IO.ErrOut, "%s %s\n", cs.WarningIcon(), warn)
		}
		return nil
	}

	if err := store.SetBindingIfIdentityUnchanged(ctx, binding, resolvedID); err != nil {
		return err
	}
	fmt.Fprintf(opts.IO.ErrOut, "%s Bound %s (%s) to identity %s (%s account %s)\n",
		cs.SuccessIcon(), string(scopeKind), scopePath, cs.Bold(resolvedID.Name), resolvedID.Host, cs.Bold(resolvedID.Account))
	for _, warn := range store.NestedAttributionWarnings(resolvedID, []idstore.Binding{binding}) {
		fmt.Fprintf(opts.IO.ErrOut, "%s %s\n", cs.WarningIcon(), warn)
	}
	return nil
}

func resolveTargetIdentity(
	ctx context.Context,
	opts *UseOptions,
	store *idstore.Store,
	authCfg gh.AuthConfig,
	target, flagHost string,
	scopeKind idstore.ScopeKind,
	repoDir string,
) (idstore.Identity, bool, error) {
	if idstore.ValidateName(target) == nil {
		existing, err := store.GetIdentity(target)
		if err == nil {
			if flagHost != "" && !strings.EqualFold(existing.Host, flagHost) {
				return idstore.Identity{}, false, fmt.Errorf("identity %q is for host %s, not %[3]s; create a separate identity with `gh auth identity create <name> --hostname %[3]s --account <login>`", existing.Name, existing.Host, flagHost)
			}
			if !authresolve.IsAccountLoggedIn(authCfg, existing.Host, existing.Account) {
				return idstore.Identity{}, false, fmt.Errorf("identity %q references %[2]s account %q, which is not logged in; run `gh auth login --hostname %[2]s` first", existing.Name, existing.Host, existing.Account)
			}
			return existing, false, nil
		}
		if !errors.Is(err, idstore.ErrIdentityNotFound) {
			return idstore.Identity{}, false, err
		}
	}

	// Not an existing identity: resolve target host and check logged-in accounts.
	targetHost, err := resolveHostForHybridAccount(ctx, opts, authCfg, flagHost, scopeKind, repoDir)
	if err != nil {
		return idstore.Identity{}, false, err
	}

	users := authresolve.LoggedInUsersForHost(authCfg, targetHost)
	canonicalLogin, matched := authresolve.MatchLoggedInUser(users, target)
	if !matched {
		return idstore.Identity{}, false, fmt.Errorf("%q is neither a saved identity nor a logged-in account on %s; run `gh auth status` or `gh auth identity list` to see available accounts and identities", target, targetHost)
	}

	if err := idstore.ValidateName(canonicalLogin); err != nil {
		return idstore.Identity{}, false, fmt.Errorf("cannot automatically name identity %[1]q (%[2]w); create one explicitly with `gh auth identity create <name> --hostname %[3]s --account %[1]s`", canonicalLogin, err, targetHost)
	}

	// Detect case-insensitive name collisions with existing identities before
	// prompting for Git credential helper consent.
	existingIDs, err := store.ListIdentities()
	if err != nil {
		return idstore.Identity{}, false, err
	}
	for _, existing := range existingIDs {
		if strings.EqualFold(existing.Name, canonicalLogin) {
			if strings.EqualFold(existing.Host, targetHost) && strings.EqualFold(existing.Account, canonicalLogin) {
				return idstore.Identity{}, false, fmt.Errorf("identity %[1]q already exists for %[2]s account %[3]s; run `gh auth use %[1]s`", existing.Name, existing.Host, existing.Account)
			}
			return idstore.Identity{}, false, fmt.Errorf("cannot automatically create identity %[1]q for %[2]s account %[1]s because identity %[3]q already exists for %[4]s account %[5]s; create a distinct identity with `gh auth identity create <name> --hostname %[2]s --account %[1]s`",
				canonicalLogin, targetHost, existing.Name, existing.Host, existing.Account)
		}
	}

	return idstore.Identity{
		Name:    canonicalLogin,
		Host:    targetHost,
		Account: canonicalLogin,
	}, true, nil
}

func resolveHostForHybridAccount(
	ctx context.Context,
	opts *UseOptions,
	authCfg gh.AuthConfig,
	flagHost string,
	scopeKind idstore.ScopeKind,
	repoDir string,
) (string, error) {
	return idstore.ResolveTargetHost(ctx, idstore.ResolveHostOptions{
		AuthConfig:      authCfg,
		GitClient:       opts.GitClient,
		FlagHost:        flagHost,
		InRepo:          scopeKind == idstore.ScopeRepository,
		RepoDir:         repoDir,
		ActionVerb:      "bind",
		RepoRemoteHosts: opts.RepoRemoteHosts,
	})
}

func detectHTTPSConflictsAcrossWorktrees(
	ctx context.Context,
	detectFn func(context.Context, *git.Client, string, string, string) ([]idstore.HTTPSRemote, error),
	gitClient *git.Client,
	worktreeDirs []string,
	host, account string,
) ([]idstore.HTTPSRemote, error) {
	seen := map[idstore.HTTPSRemote]bool{}
	var conflicts []idstore.HTTPSRemote
	for _, dir := range worktreeDirs {
		remotes, err := detectFn(ctx, gitClient, dir, host, account)
		if err != nil {
			return nil, err
		}
		for _, remote := range remotes {
			if !seen[remote] {
				seen[remote] = true
				conflicts = append(conflicts, remote)
			}
		}
	}
	sort.Slice(conflicts, func(i, j int) bool {
		if conflicts[i].Name != conflicts[j].Name {
			return conflicts[i].Name < conflicts[j].Name
		}
		return conflicts[i].URL < conflicts[j].URL
	})
	return conflicts, nil
}

func formatHTTPSUsernameRefusalError(id idstore.Identity, remotes []idstore.HTTPSRemote) error {
	var b strings.Builder
	fmt.Fprintf(&b, "cannot bind repository for %s: HTTPS remote usernames differ from account %s:", id.Host, id.Account)
	for _, remote := range remotes {
		fmt.Fprintf(&b, "\n  - %s (%s)", remote.Name, remote.URL)
	}
	b.WriteString("\nRemove or update those remote URL usernames and retry. No configuration was modified.")
	return errors.New(b.String())
}

func detectSSHAcrossWorktrees(
	ctx context.Context,
	detectFn func(context.Context, *git.Client, string, string) ([]idstore.SSHRemote, error),
	gitClient *git.Client,
	worktreeDirs []string,
	host string,
) ([]idstore.SSHRemote, error) {
	seen := map[string]bool{}
	var all []idstore.SSHRemote
	for _, dir := range worktreeDirs {
		remotes, err := detectFn(ctx, gitClient, dir, host)
		if err != nil {
			return nil, err
		}
		for _, r := range remotes {
			k := r.Name + "\x00" + r.URL
			if seen[k] {
				continue
			}
			seen[k] = true
			all = append(all, r)
		}
	}
	sort.Slice(all, func(i, j int) bool {
		if all[i].Name != all[j].Name {
			return all[i].Name < all[j].Name
		}
		return all[i].URL < all[j].URL
	})
	return all, nil
}

func sshRemoteRefusal(id idstore.Identity, autoCreate bool, remotes []idstore.SSHRemote) error {
	if len(remotes) == 0 {
		return nil
	}
	if id.SSHHost == "" {
		return formatSSHRefusalError(id, autoCreate, remotes)
	}
	var unsupported []idstore.SSHRemote
	for _, remote := range remotes {
		if !strings.EqualFold(remote.Host, id.Host) {
			unsupported = append(unsupported, remote)
		}
	}
	if len(unsupported) > 0 {
		return formatUnsupportedSSHHostRefusalError(id, unsupported)
	}
	return nil
}

func formatSSHRefusalError(id idstore.Identity, autoCreate bool, remotes []idstore.SSHRemote) error {
	var b strings.Builder
	fmt.Fprintf(&b, "cannot bind repository for %s because it uses %s (Core HTTPS bindings do not route SSH remotes; no configuration was modified):",
		id.Host, text.Pluralize(len(remotes), "SSH remote"))
	for _, r := range remotes {
		fmt.Fprintf(&b, "\n  - %s (%s)", r.Name, idstore.SanitizeRemoteURL(r.URL))
	}
	if autoCreate {
		fmt.Fprintf(&b, "\nSwitch the remote URL to HTTPS, or create an identity with `--ssh-host <alias>` using `gh auth identity create %s --hostname %s --account %s --ssh-host <alias>`.",
			id.Name, id.Host, id.Account)
	} else {
		fmt.Fprintf(&b, "\nSwitch the remote URL to HTTPS, or configure an SSH host alias with `gh auth identity edit %s --ssh-host <alias>`.",
			id.Name)
	}
	return errors.New(b.String())
}

func formatUnsupportedSSHHostRefusalError(id idstore.Identity, remotes []idstore.SSHRemote) error {
	var b strings.Builder
	fmt.Fprintf(&b, "cannot bind repository for %s because it uses %s on a separate host not routed by `--ssh-host` (no configuration was modified):",
		id.Host, text.Pluralize(len(remotes), "SSH remote"))
	for _, r := range remotes {
		fmt.Fprintf(&b, "\n  - %s (%s)", r.Name, idstore.SanitizeRemoteURL(r.URL))
	}
	fmt.Fprintf(&b, "\nSwitch the gist remote URL to HTTPS, or bind a separate identity explicitly targeting that host.")
	return errors.New(b.String())
}
