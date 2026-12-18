package login

import (
	"bufio"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/cli/cli/v2/internal/authresolve"
	"github.com/cli/cli/v2/internal/gh"
	"github.com/cli/cli/v2/internal/identity"
	pkgauth "github.com/cli/cli/v2/pkg/auth"
	"github.com/cli/cli/v2/pkg/cmdutil"
	"github.com/cli/cli/v2/pkg/iostreams"
	ghauth "github.com/cli/go-gh/v2/pkg/auth"
	"github.com/spf13/cobra"
)

const tokenUser = "x-access-token"

type CredentialOptions struct {
	IO       *iostreams.IOStreams
	Config   func() (gh.Config, error)
	Resolver *authresolve.Resolver

	Operation string
}

func NewCmdCredential(f *cmdutil.Factory, runF func(*CredentialOptions) error) *cobra.Command {
	opts := &CredentialOptions{
		IO:       f.IOStreams,
		Config:   f.Config,
		Resolver: f.AccountResolver,
	}

	cmd := &cobra.Command{
		Use:    "git-credential",
		Args:   cobra.ExactArgs(1),
		Short:  "Implements git credential helper protocol",
		Hidden: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			opts.Operation = args[0]
			opts.Resolver.SetSelection(authresolve.SelectionFromEnv())

			if runF != nil {
				return runF(opts)
			}
			return helperRun(opts)
		},
	}

	return cmd
}

func helperRun(opts *CredentialOptions) error {
	if opts.Operation == "store" {
		// We pretend to implement the "store" operation, but do nothing since we already have a cached token.
		return nil
	}

	if opts.Operation == "erase" {
		// We pretend to implement the "erase" operation, but do nothing since we don't want git to cause user to be logged out.
		return nil
	}

	if opts.Operation != "get" {
		return fmt.Errorf("gh auth git-credential: %q operation not supported", opts.Operation)
	}

	wants := map[string]string{}
	authtypeCapability := false
	s := bufio.NewScanner(opts.IO.In)
	for s.Scan() {
		line := s.Text()
		if line == "" {
			break
		}
		parts := strings.SplitN(line, "=", 2)
		if len(parts) < 2 {
			continue
		}
		key, value := parts[0], parts[1]
		if key == "url" {
			u, err := url.Parse(value)
			if err != nil {
				return err
			}
			wants["protocol"] = u.Scheme
			wants["host"] = u.Host
			wants["path"] = u.Path
			wants["username"] = u.User.Username()
			wants["password"], _ = u.User.Password()
		} else if key == "capability[]" {
			if value == "authtype" {
				authtypeCapability = true
			}
		} else {
			wants[key] = value
		}
	}
	if err := s.Err(); err != nil {
		return err
	}

	if wants["protocol"] != "https" || !hasAuthorityHost(wants["host"]) {
		return cmdutil.SilentError
	}

	lookupHost := normalizeHTTPSLookupHost(wants["host"])
	reqOwner, _ := identity.ExtractGitPathOwner(wants["path"])
	ctx := context.Background()
	var (
		res      authresolve.Resolution
		err      error
		hasBound bool
	)

	explicitOverride := opts.Resolver.Selection().Account != ""
	hasEnvToken := hasAuthoritativeEnvToken(opts.Config, lookupHost)

	var (
		boundMatch authresolve.ScopeMatch
		boundErr   error
	)
	if !explicitOverride && !hasEnvToken {
		boundMatch, hasBound, boundErr = resolveBoundScopeForGitHost(ctx, opts.Resolver.ScopeProvider(), opts.Config, lookupHost, reqOwner)
		if boundErr != nil {
			if _, isAmbig := errors.AsType[*authresolve.AmbiguousOwnerBindingError](boundErr); isAmbig && reqOwner == "" {
				return failClosedError(opts.IO, fmt.Errorf(
					"owner bindings for %s require Git credential path (`credential.useHttpPath = true`), but Git omitted `path`; check whether `credential.useHttpPath` is disabled in your Git config, or bind this repository directly with `gh auth use <identity>`",
					lookupHost,
				))
			}
			return failClosedError(opts.IO, boundErr)
		}
		if hasBound && reqOwner == "" && boundMatch.Source == authresolve.SourceBindingOwner {
			return failClosedError(opts.IO, fmt.Errorf(
				"owner binding for %s requires Git credential path (`credential.useHttpPath = true`), but Git omitted `path`; check whether `credential.useHttpPath` is disabled in your Git config, or bind this repository directly with `gh auth use <identity>`",
				boundMatch.Host,
			))
		}
	}

	useGitRequestedUser := !explicitOverride &&
		!hasEnvToken &&
		wants["username"] != "" &&
		!strings.EqualFold(wants["username"], tokenUser)

	if hasBound {
		// A persistent binding applies to this host: reject conflicting URL
		// usernames (such as https://alice@host/... inside a bob-bound repo)
		// and fail closed whenever the bound account has no usable credential.
		urlUserConflictsWithBinding := wants["username"] != "" &&
			!strings.EqualFold(wants["username"], tokenUser) &&
			!strings.EqualFold(wants["username"], boundMatch.Account)
		if urlUserConflictsWithBinding {
			return failClosedError(opts.IO, fmt.Errorf(
				"remote URL username conflicts with bound identity %q (%s account %s); update the remote URL or run `%s`",
				boundMatch.Identity, boundMatch.Host, boundMatch.Account,
				authresolve.FormatUnsetCommand(boundMatch.Source, boundMatch.ScopePath, boundMatch.Host),
			))
		}

		// Resolve directly against boundMatch.Host so a subdomain binding
		// (such as gist.github.com) never falls back to a parent host's credentials.
		res, err = resolveDirectGitHost(ctx, opts.Resolver, boundMatch.Host, reqOwner, false)
		if err != nil {
			if expiredErr, ok := errors.AsType[*authresolve.ExpiredTokenError](err); ok {
				return reportExpiredToken(opts.IO, expiredErr.Host, true)
			}
			return failClosedError(opts.IO, err)
		}
		if res.RefreshStatus == gh.RefreshStatusExpired {
			return reportExpiredToken(opts.IO, res.Host, true)
		}
		boundCredentialMismatch := res.Credential.Token == "" ||
			!strings.EqualFold(res.Host, boundMatch.Host) ||
			!strings.EqualFold(res.Account, boundMatch.Account)
		if boundCredentialMismatch {
			return failClosedError(opts.IO, &authresolve.BoundAccountMissingError{
				Host:      boundMatch.Host,
				Account:   boundMatch.Account,
				Identity:  boundMatch.Identity,
				Source:    boundMatch.Source,
				ScopePath: boundMatch.ScopePath,
			})
		}
	} else if useGitRequestedUser {
		// Unbound repository/directory with an explicit username in Git:
		// resolve that username directly so we avoid touching or refreshing
		// an unrelated active user, preserving existing behavior for unknown
		// user@host URLs.
		userResolver := authresolve.New(opts.Config)
		userResolver.SetSelection(authresolve.Selection{
			Account: wants["username"],
			Source:  authresolve.SourceFlag,
		})
		res, err = resolveGitHost(ctx, userResolver, opts.Config, lookupHost, reqOwner)
		if err != nil {
			if expiredErr, ok := errors.AsType[*authresolve.ExpiredTokenError](err); ok {
				return reportExpiredToken(opts.IO, expiredErr.Host, false)
			}
			if notFound, ok := errors.AsType[*authresolve.AccountNotFoundError](err); ok {
				// Legacy single-account hosts.yml entries store user + oauth_token
				// without a users map, so UsersForHost is empty. If ActiveUser
				// matches wants["username"], fall back to the active resolver.
				if matchesLegacySingleAccount(opts.Config, notFound.Host, wants["username"]) {
					res, err = resolveGitHost(ctx, opts.Resolver, opts.Config, lookupHost, reqOwner)
					if err != nil {
						if expiredErr, ok := errors.AsType[*authresolve.ExpiredTokenError](err); ok {
							return reportExpiredToken(opts.IO, expiredErr.Host, false)
						}
						fmt.Fprintln(opts.IO.ErrOut, err)
						return cmdutil.SilentError
					}
				} else {
					return cmdutil.SilentError
				}
			} else {
				fmt.Fprintln(opts.IO.ErrOut, err)
				return cmdutil.SilentError
			}
		}
	} else {
		res, err = resolveGitHost(ctx, opts.Resolver, opts.Config, lookupHost, reqOwner)
		if err != nil {
			_, isBoundMissing := errors.AsType[*authresolve.BoundAccountMissingError](err)
			failClosed := explicitOverride || isBoundMissing
			if expiredErr, ok := errors.AsType[*authresolve.ExpiredTokenError](err); ok {
				return reportExpiredToken(opts.IO, expiredErr.Host, failClosed)
			}
			if failClosed {
				return failClosedError(opts.IO, err)
			}
			fmt.Fprintln(opts.IO.ErrOut, err)
			return cmdutil.SilentError
		}
		// If an explicit GH_ACCOUNT override returned no credential because
		// all accounts on a bound GHES host were logged out, fail closed.
		overrideFoundNoCredential := explicitOverride && !hasEnvToken && res.Credential.Token == "" && res.RefreshStatus != gh.RefreshStatusExpired
		if overrideFoundNoCredential {
			boundForOverride, hasBoundForOverride, overrideBoundErr := resolveBoundScopeForGitHost(ctx, opts.Resolver.ScopeProvider(), opts.Config, lookupHost, reqOwner)
			if overrideBoundErr != nil {
				return failClosedError(opts.IO, overrideBoundErr)
			}
			if hasBoundForOverride {
				sel := opts.Resolver.Selection()
				return failClosedError(opts.IO, &authresolve.AccountNotFoundError{
					Host:    boundForOverride.Host,
					Account: sel.Account,
					Source:  sel.Source,
				})
			}
		}
	}

	cred := res.Credential
	// A rejected refresh token can only be recovered by re-authenticating. Notify the user on
	// stderr, which git surfaces, and hand git no credential rather than one that is already dead.
	if res.RefreshStatus == gh.RefreshStatusExpired {
		return reportExpiredToken(opts.IO, res.Host, explicitOverride || res.Source.IsBinding())
	}
	gotToken := cred.Token
	var gotUser string
	if res.Source == authresolve.SourceEnvToken || strings.HasSuffix(cred.Source, "_TOKEN") {
		gotUser = tokenUser
	} else if res.Account != "" {
		gotUser = res.Account
	} else {
		gotUser = tokenUser
	}
	explicitOverride = explicitOverride &&
		(res.Source == authresolve.SourceFlag || res.Source == authresolve.SourceEnvAccount)

	if gotUser == "" || gotToken == "" {
		return cmdutil.SilentError
	}

	allowTokenUserInBoundScope := hasBound && strings.EqualFold(wants["username"], tokenUser)
	if !explicitOverride && !allowTokenUserInBoundScope && wants["username"] != "" && gotUser != tokenUser && !strings.EqualFold(wants["username"], gotUser) {
		return cmdutil.SilentError
	}

	// For an expiring, refreshable token we want to stop a caching helper chained in front of gh
	// from persisting it, since a cached copy goes stale as soon as the token is refreshed or
	// replaced out of band (for example by gh auth refresh or gh auth login). git offers exactly
	// one mechanism for this: under the authtype capability (git 2.46 and newer) a helper may mark a
	// credential ephemeral, and caching helpers such as git-credential-cache then refuse to store
	// it. See https://git-scm.com/docs/git-credential/2.46.0#IOFMT for the ephemeral attribute. We
	// deliberately do not use password_expiry_utc instead: it only makes a cache drop a
	// naturally expired token, does nothing for out-of-band replacement, and advertising a
	// far-future expiry would make a cache trust a stale token even longer than its own TTL. When a
	// token is rejected git also sends erase to every helper and re-consults gh on the next call, so
	// staleness self-heals regardless.
	//
	// Whether a caching helper sits in front of gh is the user's own git configuration; gh only
	// configures itself as the credential helper for its hosts, so this is an uncommon setup.
	if authtypeCapability && cred.IsRefreshable() {
		// Express the credential through the opaque credential field so we can also mark it
		// ephemeral. authtype=Basic with base64(user:token) produces the same Authorization header
		// as the username/password form, so this is byte-identical Basic auth on the wire.
		encoded := base64.StdEncoding.EncodeToString([]byte(gotUser + ":" + gotToken))
		fmt.Fprint(opts.IO.Out, "capability[]=authtype\n")
		fmt.Fprint(opts.IO.Out, "protocol=https\n")
		fmt.Fprintf(opts.IO.Out, "host=%s\n", wants["host"])
		fmt.Fprintf(opts.IO.Out, "username=%s\n", gotUser)
		fmt.Fprint(opts.IO.Out, "authtype=Basic\n")
		fmt.Fprintf(opts.IO.Out, "credential=%s\n", encoded)
		fmt.Fprint(opts.IO.Out, "ephemeral=1\n")
		return nil
	}

	if cred.IsRefreshable() {
		// Older git does not offer the authtype capability, so we cannot mark the token ephemeral.
		// Warn in case a caching helper is chained in front of gh and would serve a stale token.
		fmt.Fprint(opts.IO.ErrOut, "WARNING: gh: this git version cannot mark the expiring token as non-cacheable; upgrade to git 2.46 or newer, or avoid a credential caching helper, to prevent a stale token being reused\n")
	}

	fmt.Fprint(opts.IO.Out, "protocol=https\n")
	fmt.Fprintf(opts.IO.Out, "host=%s\n", wants["host"])
	fmt.Fprintf(opts.IO.Out, "username=%s\n", gotUser)
	fmt.Fprintf(opts.IO.Out, "password=%s\n", gotToken)

	return nil
}

// hasAuthorityHost reports whether hostPort contains a non-empty hostname
// component after stripping any explicit :port suffix.
func hasAuthorityHost(hostPort string) bool {
	h := hostPort
	if splitHost, _, err := net.SplitHostPort(hostPort); err == nil {
		h = splitHost
	}
	return strings.TrimSpace(h) != ""
}

func failClosedError(ios *iostreams.IOStreams, err error) error {
	fmt.Fprint(ios.Out, "quit=true\n")
	fmt.Fprintln(ios.ErrOut, err)
	return cmdutil.SilentError
}

func reportExpiredToken(ios *iostreams.IOStreams, host string, quit bool) error {
	if quit {
		fmt.Fprint(ios.Out, "quit=true\n")
	}
	fmt.Fprintf(ios.ErrOut, "the token for %s has expired; please run 'gh auth login' to re-authenticate\n", host)
	return cmdutil.SilentError
}

// normalizeHTTPSLookupHost strips an explicit default HTTPS port (443)
// from hostPort for account and scope lookup.
func normalizeHTTPSLookupHost(hostPort string) string {
	h, port, err := net.SplitHostPort(hostPort)
	if err != nil {
		return hostPort
	}
	if p, err := strconv.Atoi(port); err == nil && p == 443 {
		return h
	}
	return hostPort
}

// hasAuthoritativeEnvToken reports whether an environment variable token
// applies to lookupHost (or its normalized/parent host).
func hasAuthoritativeEnvToken(fullConfig func() (gh.Config, error), lookupHost string) bool {
	if lookupHost == "" {
		return false
	}
	cfg, err := fullConfig()
	if err != nil {
		return false
	}
	auth := cfg.Authentication()
	if _, ok := auth.EnvToken(lookupHost); ok {
		return true
	}
	if norm := ghauth.NormalizeHostname(lookupHost); norm != "" && !strings.EqualFold(norm, lookupHost) {
		if _, ok := auth.EnvToken(norm); ok {
			return true
		}
	}
	if parent, ok := authresolve.GistParentHost(lookupHost); ok {
		if _, ok := auth.EnvToken(parent); ok {
			return true
		}
	}
	return false
}

// gitCredentialHostCandidates returns the hostnames checked for lookupHost:
// lookupHost itself, plus its normalized/parent host ONLY when lookupHost does
// not have direct configuration of its own in hosts.yml/keyring.
func gitCredentialHostCandidates(fullConfig func() (gh.Config, error), lookupHost string) []string {
	candidates := []string{lookupHost}
	if hasDirectConfiguredHost(fullConfig, lookupHost) {
		return candidates
	}
	if norm := ghauth.NormalizeHostname(lookupHost); norm != "" && !strings.EqualFold(norm, lookupHost) {
		candidates = append(candidates, norm)
	}
	if parent, ok := authresolve.GistParentHost(lookupHost); ok && !slices.ContainsFunc(candidates, func(c string) bool {
		return strings.EqualFold(c, parent)
	}) {
		candidates = append(candidates, parent)
	}
	return candidates
}

// resolveBoundScopeForGitHost checks whether sp binds the current working
// directory or owner for lookupHost (or its parent host when gist.<host> is not
// directly configured in hosts.yml/keyring). Owner bindings on a parent host do
// not apply to gist.<host>.
func resolveBoundScopeForGitHost(ctx context.Context, sp authresolve.ScopeProvider, fullConfig func() (gh.Config, error), lookupHost, owner string) (authresolve.ScopeMatch, bool, error) {
	if lookupHost == "" {
		return authresolve.ScopeMatch{}, false, nil
	}
	for _, h := range gitCredentialHostCandidates(fullConfig, lookupHost) {
		isGistParentFallback := strings.HasPrefix(strings.ToLower(lookupHost), "gist.") && !strings.EqualFold(h, lookupHost)
		var (
			match authresolve.ScopeMatch
			ok    bool
			err   error
		)
		switch {
		case isGistParentFallback:
			match, ok, err = sp.ResolvePathScope(ctx, h)
		case owner != "":
			match, ok, err = sp.ResolveScopeForOwner(ctx, h, owner)
		default:
			match, ok, err = sp.ResolveScope(ctx, h)
		}
		if err != nil {
			return authresolve.ScopeMatch{}, false, err
		}
		if ok {
			return match, true, nil
		}
	}
	return authresolve.ScopeMatch{}, false, nil
}

// matchesLegacySingleAccount reports whether host is configured in the legacy
// single-account or token-only format (no users map) and allows username:
// either ActiveUser matches username, or ActiveUser is empty or x-access-token
// (preserving pre-multi-account fallback to x-access-token for token-only hosts).
func matchesLegacySingleAccount(fullConfig func() (gh.Config, error), host, username string) bool {
	if host == "" || username == "" {
		return false
	}
	cfg, err := fullConfig()
	if err != nil {
		return false
	}
	auth := cfg.Authentication()
	if len(auth.UsersForHost(host)) > 0 {
		return false
	}
	activeUser, _ := auth.ActiveUser(host)
	if activeUser == "" || strings.EqualFold(activeUser, tokenUser) {
		return true
	}
	return strings.EqualFold(activeUser, username)
}

// hasDirectConfiguredHost reports whether host has any persisted configuration
// or keyring entry (including an unreadable or malformed record), so gist.<host>
// never falls back to its parent host when gist.<host> was configured.
func hasDirectConfiguredHost(fullConfig func() (gh.Config, error), host string) bool {
	if host == "" {
		return false
	}
	cfg, err := fullConfig()
	if err != nil {
		return true
	}
	return cfg.Authentication().HasStoredHostConfig(host)
}

// resolveGitHost resolves credentials for a Git HTTPS host, retrying with the
// "gist." prefix stripped only when a gist host genuinely has no direct
// authentication configured. It disables api_host reverse mapping because
// api_host applies only to API requests.
func resolveGitHost(ctx context.Context, resolver *authresolve.Resolver, fullConfig func() (gh.Config, error), host, owner string) (authresolve.Resolution, error) {
	stripped, isGistHost := authresolve.GistParentHost(host)
	disableOwnerScope := isGistHost && (owner == "" || !strings.EqualFold(ghauth.NormalizeHostname(host), host))
	res, err := resolveDirectGitHost(ctx, resolver, host, owner, disableOwnerScope)
	if !isGistHost {
		return res, err
	}
	// Do not fall back to the parent host on errors (such as expired tokens,
	// missing selected accounts on a directly configured gist host, or storage
	// errors), when a usable or expired credential was already resolved, when
	// host already normalizes to the stripped host (for example
	// gist.github.com -> github.com), or when gist.<host> has a direct
	// configured/unreadable entry of its own.
	if err != nil {
		return authresolve.Resolution{}, err
	}
	if res.Credential.Token != "" || res.RefreshStatus == gh.RefreshStatusExpired {
		return res, nil
	}
	if strings.EqualFold(ghauth.NormalizeHostname(host), ghauth.NormalizeHostname(stripped)) {
		return res, nil
	}
	if hasDirectConfiguredHost(fullConfig, host) {
		return res, nil
	}
	if sp := resolver.ScopeProvider(); sp != nil {
		var (
			hasExactBinding bool
			scopeErr        error
		)
		if owner != "" {
			_, hasExactBinding, scopeErr = sp.ResolveScopeForOwner(ctx, host, owner)
		} else {
			_, hasExactBinding, scopeErr = sp.ResolveScope(ctx, host)
		}
		if scopeErr != nil {
			return authresolve.Resolution{}, scopeErr
		}
		if hasExactBinding {
			return res, nil
		}
	}
	// Owner bindings on a parent host do not apply to gist.<host>; skip owner
	// scope inference when falling back to the parent host.
	return resolveDirectGitHost(ctx, resolver, stripped, "", true)
}

func resolveDirectGitHost(ctx context.Context, resolver *authresolve.Resolver, host, owner string, disableOwnerScope bool) (authresolve.Resolution, error) {
	res, err := resolver.ResolveWithRefresh(ctx, authresolve.Target{
		Host:              host,
		Owner:             owner,
		DisableAPIHost:    true,
		DisableOwnerScope: disableOwnerScope,
	})
	if err != nil && !errors.Is(err, pkgauth.ErrMustAbort) {
		return res, nil
	}
	return res, err
}
