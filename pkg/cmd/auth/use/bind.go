package use

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"sort"
	"strings"

	"github.com/cli/cli/v2/git"
	"github.com/cli/cli/v2/internal/gh"
	"github.com/cli/cli/v2/internal/ghinstance"
	idstore "github.com/cli/cli/v2/internal/identity"
	authshared "github.com/cli/cli/v2/pkg/cmd/auth/shared"
	"github.com/cli/cli/v2/pkg/cmdutil"
	"github.com/google/shlex"
)

func bindRun(ctx context.Context, opts *UseOptions) error {
	target := strings.TrimSpace(opts.Target)
	if target == "" {
		return cmdutil.FlagErrorf("identity or account name cannot be empty")
	}

	var flagHost string
	if opts.Hostname != "" {
		var err error
		flagHost, err = idstore.NormalizeHost(opts.Hostname)
		if err != nil {
			return cmdutil.FlagErrorWrap(err)
		}
	}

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
	if opts.Directory != "" {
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
		cwd, err := resolveCwd(opts)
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
	store := opts.Store()

	resolvedID, autoCreate, err := resolveTargetIdentity(ctx, opts, store, authCfg, target, flagHost, scopeKind, repoDir)
	if err != nil {
		return err
	}

	// 3. Refuse repositories with SSH remotes targeting the identity's host
	// across the main checkout and all linked worktrees before prompting or
	// writing anything to disk.
	if scopeKind == idstore.ScopeRepository {
		detectSSH := opts.DetectSSHRemotes
		if detectSSH == nil {
			detectSSH = idstore.DetectSSHRemotes
		}
		sshRemotes, err := detectSSHAcrossWorktrees(ctx, detectSSH, opts.GitClient, inspectDirs, resolvedID.Host)
		if err != nil {
			return err
		}
		if len(sshRemotes) > 0 {
			return formatSSHRefusalError(resolvedID.Host, sshRemotes)
		}
	}

	// 4. Inspect Git >= 2.26 and effective Git credential helpers before any
	// disk write (blocking conflicts fail; overridable helpers warn and ask).
	// For directory scopes, skip child repositories already governed for
	// resolvedID.Host by a repository binding or a strictly deeper directory
	// binding, since the new parent binding will not take precedence there.
	if scopeKind == idstore.ScopeDirectory && len(childScopeDirs) > 0 {
		existingBindings, err := store.ListBindings()
		if err != nil {
			return err
		}
		for _, childDir := range childScopeDirs {
			if idstore.HasMoreSpecificBinding(ctx, opts.GitClient, existingBindings, resolvedID.Host, scopePath, childDir) {
				continue
			}
			inspectDirs = append(inspectDirs, childDir)
		}
	}

	inspectHelpers := opts.InspectHelpers
	if inspectHelpers == nil {
		inspectHelpers = idstore.InspectCredentialHelpers
	}
	report, err := inspectHelpers(ctx, store, opts.GitClient, idstore.InspectOptions{
		Host:      resolvedID.Host,
		Account:   resolvedID.Account,
		ScopeDirs: inspectDirs,
	})
	if err != nil {
		return err
	}

	cs := opts.IO.ColorScheme()
	if partialChildInspection {
		fmt.Fprintf(opts.IO.ErrOut, "%s Note: directory helper inspection skipped unreadable or deeply nested subdirectories beyond the scan limit; inspect nested repositories individually if Git credential conflicts occur.\n",
			cs.WarningIcon())
	}
	if len(report.Blocking) > 0 {
		fmt.Fprintf(opts.IO.ErrOut, "%s Cannot bind %s for %s because conflicting Git credential settings take precedence:\n",
			cs.FailureIcon(), scopeKindLabel(scopeKind), resolvedID.Host)
		for _, c := range report.Blocking {
			safeKey := sanitizeCredentialKey(c.Key)
			if strings.HasSuffix(c.Key, ".helper") {
				fmt.Fprintf(opts.IO.ErrOut, "  - [%s] %s = %s (%s): %s\n", c.Scope, safeKey, formatHelperDisplay(c.Value), c.Origin, c.Reason)
			} else {
				fmt.Fprintf(opts.IO.ErrOut, "  - [%s] %s = %q (%s): %s\n", c.Scope, safeKey, c.Value, c.Origin, c.Reason)
			}
		}
		fmt.Fprintln(opts.IO.ErrOut, "  Remove or update those Git config entries and retry. No configuration was modified.")
		return cmdutil.SilentError
	}

	if len(report.Overridable) > 0 {
		fmt.Fprintf(opts.IO.ErrOut, "%s Existing non-`gh` Git credential %s active for %s:\n",
			cs.WarningIcon(), pluralize(len(report.Overridable), "helper is", "helpers are"), resolvedID.Host)
		for _, h := range report.Overridable {
			fmt.Fprintf(opts.IO.ErrOut, "  - [%s] %s = %s (%s)\n", h.Scope, sanitizeCredentialKey(h.Key), formatHelperDisplay(h.Value), h.Origin)
		}
		fmt.Fprintf(opts.IO.ErrOut, "  Binding will neutralize existing credential helpers for %s inside bound scopes only; unbound repositories are not modified.\n", resolvedID.Host)

		if !opts.OverrideGitCredentialHelper {
			if !opts.IO.CanPrompt() {
				return cmdutil.FlagErrorf("existing Git credential helper(s) active for %s; re-run with `--override-git-credential-helper` to override them inside bound scopes (unbound repositories are not modified)", resolvedID.Host)
			}
			confirmed, err := opts.Prompter.Confirm(
				fmt.Sprintf("Override existing Git credential helpers for %s inside bound scopes?", resolvedID.Host),
				false,
			)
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
		fmt.Fprintf(opts.IO.ErrOut, "  Inspect or remove it later with %s or %s\n",
			cs.Bold(fmt.Sprintf("gh auth identity view %s", created.Name)),
			cs.Bold(fmt.Sprintf("gh auth identity delete %s", created.Name)))
		fmt.Fprintf(opts.IO.ErrOut, "%s Bound %s (%s) to identity %s (%s account %s)\n",
			cs.SuccessIcon(), scopeKindLabel(scopeKind), scopePath, cs.Bold(created.Name), created.Host, cs.Bold(created.Account))
		return nil
	}

	if err := store.SetBindingIfIdentityUnchanged(ctx, binding, resolvedID); err != nil {
		return err
	}
	fmt.Fprintf(opts.IO.ErrOut, "%s Bound %s (%s) to identity %s (%s account %s)\n",
		cs.SuccessIcon(), scopeKindLabel(scopeKind), scopePath, cs.Bold(resolvedID.Name), resolvedID.Host, cs.Bold(resolvedID.Account))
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
				return idstore.Identity{}, false, fmt.Errorf("identity %q is for host %s, not %s; create a separate identity with `gh auth identity create <name> --hostname %s --account <login>`", existing.Name, existing.Host, flagHost, flagHost)
			}
			if !authshared.IsAccountLoggedIn(authCfg, existing.Host, existing.Account) {
				return idstore.Identity{}, false, fmt.Errorf("identity %q references %s account %q, which is not logged in; run `gh auth login --hostname %s` first", existing.Name, existing.Host, existing.Account, existing.Host)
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

	users := authshared.LoggedInUsersForHost(authCfg, targetHost)
	canonicalLogin, matched := authshared.MatchLoggedInUser(users, target)
	if !matched {
		return idstore.Identity{}, false, fmt.Errorf("%q is neither a saved identity nor a logged-in account on %s; run `gh auth status` or `gh auth identity list` to see available accounts and identities", target, targetHost)
	}

	if err := idstore.ValidateName(canonicalLogin); err != nil {
		return idstore.Identity{}, false, fmt.Errorf("cannot automatically name identity %q (%w); create one explicitly with `gh auth identity create <name> --hostname %s --account %s`", canonicalLogin, err, targetHost, canonicalLogin)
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
				return idstore.Identity{}, false, fmt.Errorf("identity %q already exists for %s account %s; run `gh auth use %s`", existing.Name, existing.Host, existing.Account, existing.Name)
			}
			return idstore.Identity{}, false, fmt.Errorf("cannot automatically create identity %q for %s account %s because identity %q already exists for %s account %s; create a distinct identity with `gh auth identity create <name> --hostname %s --account %s`",
				canonicalLogin, targetHost, canonicalLogin, existing.Name, existing.Host, existing.Account, targetHost, canonicalLogin)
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
	if flagHost != "" {
		return flagHost, nil
	}

	if scopeKind == idstore.ScopeRepository {
		remoteHostsFn := opts.RepoRemoteHosts
		if remoteHostsFn == nil {
			remoteHostsFn = idstore.RepoRemoteHosts
		}
		hosts, err := remoteHostsFn(ctx, opts.GitClient, repoDir)
		if err != nil {
			return "", err
		}
		mapped, err := mapRemoteHostsForHybridAccount(authCfg, hosts)
		if err != nil {
			return "", err
		}
		if len(mapped) == 1 {
			return mapped[0], nil
		}
		if len(mapped) > 1 {
			return "", fmt.Errorf("repository has remotes on multiple hosts (%s); specify `--hostname` to choose which host to bind", strings.Join(mapped, ", "))
		}
	}

	rawHost, _ := authCfg.DefaultHost()
	if rawHost == "" {
		rawHost = ghinstance.Default()
	}
	host, err := idstore.NormalizeHost(rawHost)
	if err != nil {
		return "", fmt.Errorf("invalid default hostname %q: %w", rawHost, err)
	}
	return host, nil
}

// mapRemoteHostsForHybridAccount normalizes repository remote hosts and maps
// gist.github.com clones back to github.com when gist.github.com is not
// independently configured in hosts.yml. Non-default ports (such as :8443)
// are rejected rather than collapsed.
func mapRemoteHostsForHybridAccount(authCfg gh.AuthConfig, hosts []string) ([]string, error) {
	seen := map[string]struct{}{}
	var out []string
	for _, raw := range hosts {
		norm, err := idstore.NormalizeHost(raw)
		if err != nil {
			return nil, fmt.Errorf("invalid remote hostname %q: %w", raw, err)
		}
		if norm == "gist.github.com" && !hasDirectHostAccounts(authCfg, norm) {
			norm = "github.com"
		}
		if _, exists := seen[norm]; exists {
			continue
		}
		seen[norm] = struct{}{}
		out = append(out, norm)
	}
	slices.Sort(out)
	return out, nil
}

func hasDirectHostAccounts(authCfg gh.AuthConfig, host string) bool {
	if len(authshared.LoggedInUsersForHost(authCfg, host)) > 0 {
		return true
	}
	return authshared.ActiveUserForHost(authCfg, host) != ""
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

// formatHelperDisplay returns a redacted, secret-safe label for a Git
// credential helper value. Inline shell helpers ("!...") are never echoed,
// option-like first tokens ("-..." or "...=...") are replaced with a generic
// label, arguments are stripped, and URL userinfo is removed.
func formatHelperDisplay(raw string) string {
	v := strings.TrimSpace(raw)
	if v == "" {
		return "(empty reset)"
	}
	if strings.HasPrefix(v, "!") {
		return "custom shell helper"
	}
	var tok string
	if parts, err := shlex.Split(v); err == nil && len(parts) > 0 {
		tok = parts[0]
	} else if fields := strings.Fields(v); len(fields) > 0 {
		tok = fields[0]
	}
	if tok == "" || strings.HasPrefix(tok, "-") || strings.Contains(tok, "=") {
		return "custom credential helper"
	}
	if strings.Contains(tok, "://") {
		if u, err := url.Parse(tok); err == nil && u.Scheme != "" {
			u.User = nil
			u.RawQuery = ""
			u.Fragment = ""
			return u.String()
		}
		return "custom credential helper"
	}
	if strings.Contains(tok, "@") {
		return "custom credential helper"
	}
	return tok
}

// sanitizeCredentialKey removes any URL userinfo (such as user:pass@) and query
// parameters from a Git credential config key before displaying it to the user.
func sanitizeCredentialKey(key string) string {
	if !strings.HasPrefix(key, "credential.") {
		return key
	}
	rest := key[len("credential."):]
	lastDot := strings.LastIndexByte(rest, '.')
	if lastDot <= 0 {
		return key
	}
	pattern := rest[:lastDot]
	attr := rest[lastDot+1:]
	if !strings.Contains(pattern, "@") && !strings.Contains(pattern, "?") {
		return key
	}
	hadScheme := strings.Contains(pattern, "://")
	parseInput := pattern
	if !hadScheme {
		parseInput = "https://" + pattern
	}
	u, err := url.Parse(parseInput)
	if err != nil {
		return "credential.<redacted-url>." + attr
	}
	u.User = nil
	u.RawQuery = ""
	u.Fragment = ""
	sanitized := u.String()
	if !hadScheme {
		sanitized = strings.TrimPrefix(sanitized, "https://")
	}
	return "credential." + sanitized + "." + attr
}

func formatSSHRefusalError(host string, remotes []idstore.SSHRemote) error {
	var b strings.Builder
	fmt.Fprintf(&b, "cannot bind repository for %s because it uses SSH %s (Core HTTPS bindings do not route SSH remotes; no configuration was modified):",
		host, pluralize(len(remotes), "remote", "remotes"))
	for _, r := range remotes {
		fmt.Fprintf(&b, "\n  - %s (%s)", r.Name, r.URL)
	}
	b.WriteString("\nSwitch the remote URL to HTTPS to use Core HTTPS identity bindings.")
	return errors.New(b.String())
}

func scopeKindLabel(kind idstore.ScopeKind) string {
	switch kind {
	case idstore.ScopeRepository:
		return "repository"
	case idstore.ScopeDirectory:
		return "directory"
	default:
		return string(kind)
	}
}

func pluralize(n int, singular, plural string) string {
	if n == 1 {
		return singular
	}
	return plural
}
