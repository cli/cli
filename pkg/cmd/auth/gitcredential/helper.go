package login

import (
	"bufio"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/cli/cli/v2/internal/authresolve"
	"github.com/cli/cli/v2/internal/gh"
	"github.com/cli/cli/v2/internal/identity"
	"github.com/cli/cli/v2/internal/keyring"
	"github.com/cli/cli/v2/pkg/cmdutil"
	"github.com/cli/cli/v2/pkg/iostreams"
	ghauth "github.com/cli/go-gh/v2/pkg/auth"
	"github.com/spf13/cobra"
)

const tokenUser = "x-access-token"

type config interface {
	ActiveTokenWithRefresh(string) (gh.Credential, gh.RefreshStatus, error)
	ActiveUser(string) (string, error)
}

type CredentialOptions struct {
	IO         *iostreams.IOStreams
	Config     func() (config, error)
	FullConfig func() (gh.Config, error)
	Resolver   *authresolve.Resolver

	Operation string
}

func NewCmdCredential(f *cmdutil.Factory, runF func(*CredentialOptions) error) *cobra.Command {
	opts := &CredentialOptions{
		IO: f.IOStreams,
		Config: func() (config, error) {
			cfg, err := f.Config()
			if err != nil {
				return nil, err
			}
			return cfg.Authentication(), nil
		},
		FullConfig: f.Config,
		Resolver:   f.AccountResolver,
	}

	cmd := &cobra.Command{
		Use:    "git-credential",
		Args:   cobra.ExactArgs(1),
		Short:  "Implements git credential helper protocol",
		Hidden: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			opts.Operation = args[0]

			if opts.Resolver != nil {
				if envAccount := strings.TrimSpace(os.Getenv("GH_ACCOUNT")); envAccount != "" {
					opts.Resolver.SetSelection(authresolve.Selection{
						Account: envAccount,
						Source:  authresolve.SourceEnvAccount,
					})
				} else {
					opts.Resolver.SetSelection(authresolve.Selection{})
				}
			}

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

	if wants["protocol"] != "https" || wants["host"] == "" {
		return cmdutil.SilentError
	}

	lookupHost := normalizeHTTPSLookupHost(wants["host"])
	reqOwner, _ := identity.ExtractGitPathOwner(wants["path"])
	var (
		gotUser          string
		gotToken         string
		cred             gh.Credential
		refreshStatus    gh.RefreshStatus
		explicitOverride bool
		hasBound         bool
	)

	if opts.Resolver != nil {
		ctx := context.Background()
		var (
			res authresolve.Resolution
			err error
		)

		explicitOverride = opts.Resolver.Selection().Account != ""
		hasEnvToken := hasAuthoritativeEnvToken(opts.FullConfig, lookupHost)

		var (
			boundMatch authresolve.ScopeMatch
			boundErr   error
		)
		if !explicitOverride && !hasEnvToken {
			boundMatch, hasBound, boundErr = resolveBoundScopeForGitHost(ctx, opts.Resolver.ScopeProvider(), opts.FullConfig, lookupHost, reqOwner)
			if boundErr != nil {
				fmt.Fprint(opts.IO.Out, "quit=true\n")
				if _, isAmbig := errors.AsType[*authresolve.AmbiguousOwnerBindingError](boundErr); isAmbig && reqOwner == "" {
					fmt.Fprintf(opts.IO.ErrOut,
						"owner bindings for %s require Git credential path (`credential.useHttpPath = true`), but Git omitted `path`; check whether `credential.useHttpPath` is disabled in your Git config, or bind this repository directly with `gh auth use <identity>`\n",
						lookupHost,
					)
					return cmdutil.SilentError
				}
				fmt.Fprintln(opts.IO.ErrOut, boundErr)
				return cmdutil.SilentError
			}
			if hasBound && reqOwner == "" && boundMatch.Source == authresolve.SourceOwner {
				fmt.Fprint(opts.IO.Out, "quit=true\n")
				fmt.Fprintf(opts.IO.ErrOut,
					"owner binding for %s requires Git credential path (`credential.useHttpPath = true`), but Git omitted `path`; check whether `credential.useHttpPath` is disabled in your Git config, or bind this repository directly with `gh auth use <identity>`\n",
					boundMatch.Host,
				)
				return cmdutil.SilentError
			}
		}

		if hasBound {
			// A persistent binding applies to this host: reject conflicting URL
			// usernames (such as https://alice@host/... inside a bob-bound repo)
			// and fail closed whenever the bound account has no usable credential.
			if wants["username"] != "" &&
				!strings.EqualFold(wants["username"], tokenUser) &&
				!strings.EqualFold(wants["username"], boundMatch.Account) {
				fmt.Fprint(opts.IO.Out, "quit=true\n")
				fmt.Fprintf(opts.IO.ErrOut,
					"remote URL username conflicts with bound identity %q (%s account %s); update the remote URL or run `%s`\n",
					boundMatch.Identity, boundMatch.Host, boundMatch.Account,
					authresolve.FormatUnsetCommand(boundMatch.Source, boundMatch.ScopePath, boundMatch.Host),
				)
				return cmdutil.SilentError
			}

			// Resolve directly against boundMatch.Host so a subdomain binding
			// (such as garage.github.com or gist.github.com) never falls back to
			// a parent host's credentials.
			res, err = resolveDirectGitHost(ctx, opts.Resolver, boundMatch.Host, reqOwner)
			if err != nil {
				fmt.Fprint(opts.IO.Out, "quit=true\n")
				if expiredErr, ok := errors.AsType[*authresolve.ExpiredTokenError](err); ok {
					fmt.Fprintf(opts.IO.ErrOut, "the token for %s has expired; please run 'gh auth login' to re-authenticate\n", expiredErr.Host)
					return cmdutil.SilentError
				}
				fmt.Fprintln(opts.IO.ErrOut, err)
				return cmdutil.SilentError
			}
			if res.RefreshStatus == gh.RefreshStatusExpired {
				fmt.Fprint(opts.IO.Out, "quit=true\n")
				fmt.Fprintf(opts.IO.ErrOut, "the token for %s has expired; please run 'gh auth login' to re-authenticate\n", res.Host)
				return cmdutil.SilentError
			}
			if res.Credential.Token == "" ||
				(res.Source != authresolve.SourceEnvToken &&
					(!strings.EqualFold(res.Host, boundMatch.Host) || !strings.EqualFold(res.Account, boundMatch.Account))) {
				boundMissing := &authresolve.BoundAccountMissingError{
					Host:      boundMatch.Host,
					Account:   boundMatch.Account,
					Identity:  boundMatch.Identity,
					Source:    boundMatch.Source,
					ScopePath: boundMatch.ScopePath,
				}
				fmt.Fprint(opts.IO.Out, "quit=true\n")
				fmt.Fprintln(opts.IO.ErrOut, boundMissing)
				return cmdutil.SilentError
			}
		} else if !explicitOverride &&
			!hasEnvToken &&
			wants["username"] != "" &&
			!strings.EqualFold(wants["username"], tokenUser) &&
			opts.FullConfig != nil {
			// Unbound repository/directory with an explicit username in Git:
			// resolve that username directly so we avoid touching or refreshing
			// an unrelated active user, preserving existing behavior for unknown
			// user@host URLs.
			userResolver := authresolve.New(opts.FullConfig)
			userResolver.SetSelection(authresolve.Selection{
				Account: wants["username"],
				Source:  authresolve.SourceFlag,
			})
			res, err = resolveGitHost(ctx, userResolver, opts.FullConfig, lookupHost, reqOwner)
			if err != nil {
				if expiredErr, ok := errors.AsType[*authresolve.ExpiredTokenError](err); ok {
					fmt.Fprintf(opts.IO.ErrOut, "the token for %s has expired; please run 'gh auth login' to re-authenticate\n", expiredErr.Host)
					return cmdutil.SilentError
				}
				if notFound, ok := errors.AsType[*authresolve.AccountNotFoundError](err); ok {
					// Legacy single-account hosts.yml entries store user + oauth_token
					// without a users map, so UsersForHost is empty. If ActiveUser
					// matches wants["username"], fall back to the active resolver.
					if matchesLegacySingleAccount(opts.FullConfig, notFound.Host, wants["username"]) {
						res, err = resolveGitHost(ctx, opts.Resolver, opts.FullConfig, lookupHost, reqOwner)
						if err != nil {
							if expiredErr, ok := errors.AsType[*authresolve.ExpiredTokenError](err); ok {
								fmt.Fprintf(opts.IO.ErrOut, "the token for %s has expired; please run 'gh auth login' to re-authenticate\n", expiredErr.Host)
								return cmdutil.SilentError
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
			res, err = resolveGitHost(ctx, opts.Resolver, opts.FullConfig, lookupHost, reqOwner)
			if err != nil {
				_, isBoundMissing := errors.AsType[*authresolve.BoundAccountMissingError](err)
				if explicitOverride || isBoundMissing {
					// Tell git credential fill to stop immediately rather than
					// falling through to another helper when an explicit account
					// selection or persistent scope binding fails.
					fmt.Fprint(opts.IO.Out, "quit=true\n")
				}
				if expiredErr, ok := errors.AsType[*authresolve.ExpiredTokenError](err); ok {
					fmt.Fprintf(opts.IO.ErrOut, "the token for %s has expired; please run 'gh auth login' to re-authenticate\n", expiredErr.Host)
					return cmdutil.SilentError
				}
				fmt.Fprintln(opts.IO.ErrOut, err)
				return cmdutil.SilentError
			}
			// If an explicit GH_ACCOUNT override returned no credential because
			// all accounts on a bound GHES host were logged out, fail closed
			// rather than treating the bound host as an unknown external host.
			if explicitOverride && !hasEnvToken && res.Credential.Token == "" && res.RefreshStatus != gh.RefreshStatusExpired {
				boundForOverride, hasBoundForOverride, overrideBoundErr := resolveBoundScopeForGitHost(ctx, opts.Resolver.ScopeProvider(), opts.FullConfig, lookupHost, reqOwner)
				if overrideBoundErr != nil {
					fmt.Fprint(opts.IO.Out, "quit=true\n")
					fmt.Fprintln(opts.IO.ErrOut, overrideBoundErr)
					return cmdutil.SilentError
				}
				if hasBoundForOverride {
					sel := opts.Resolver.Selection()
					fmt.Fprint(opts.IO.Out, "quit=true\n")
					fmt.Fprintln(opts.IO.ErrOut, &authresolve.AccountNotFoundError{
						Host:    boundForOverride.Host,
						Account: sel.Account,
						Source:  sel.Source,
					})
					return cmdutil.SilentError
				}
			}
		}

		cred = res.Credential
		refreshStatus = res.RefreshStatus
		if refreshStatus == gh.RefreshStatusExpired {
			if explicitOverride ||
				res.Source == authresolve.SourceRepository ||
				res.Source == authresolve.SourceDirectory ||
				res.Source == authresolve.SourceOwner {
				fmt.Fprint(opts.IO.Out, "quit=true\n")
			}
			fmt.Fprintf(opts.IO.ErrOut, "the token for %s has expired; please run 'gh auth login' to re-authenticate\n", res.Host)
			return cmdutil.SilentError
		}
		gotToken = cred.Token
		if res.Source == authresolve.SourceEnvToken || strings.HasSuffix(cred.Source, "_TOKEN") {
			gotUser = tokenUser
		} else if res.Account != "" {
			gotUser = res.Account
		} else {
			gotUser = tokenUser
		}
		explicitOverride = explicitOverride &&
			(res.Source == authresolve.SourceFlag || res.Source == authresolve.SourceEnvAccount)
	} else {
		cfg, err := opts.Config()
		if err != nil {
			return err
		}

		// ActiveTokenWithRefresh refreshes an expired or near-expiry token before
		// handing it to git; for non-refreshable tokens it is a no-op that just returns them.
		cred, refreshStatus, _ = cfg.ActiveTokenWithRefresh(lookupHost)
		if cred.Token == "" && refreshStatus != gh.RefreshStatusExpired && strings.HasPrefix(lookupHost, "gist.") {
			if stripped := strings.TrimPrefix(lookupHost, "gist."); stripped != "" {
				lookupHost = stripped
				cred, refreshStatus, _ = cfg.ActiveTokenWithRefresh(lookupHost)
			}
		}

		// A rejected refresh token can only be recovered by re-authenticating. Notify the user on
		// stderr, which git surfaces, and hand git no credential rather than one that is already dead.
		if refreshStatus == gh.RefreshStatusExpired {
			fmt.Fprintf(opts.IO.ErrOut, "the token for %s has expired; please run 'gh auth login' to re-authenticate\n", lookupHost)
			return cmdutil.SilentError
		}

		gotToken = cred.Token
		if strings.HasSuffix(cred.Source, "_TOKEN") {
			gotUser = tokenUser
		} else {
			gotUser, _ = cfg.ActiveUser(lookupHost)
			if gotUser == "" {
				gotUser = tokenUser
			}
		}
	}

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

// normalizeHTTPSLookupHost strips an explicit default HTTPS port (numeric 443)
// from hostPort for account and scope lookup while leaving non-443 ports intact.
func normalizeHTTPSLookupHost(hostPort string) string {
	h, port, err := net.SplitHostPort(hostPort)
	if err != nil {
		return hostPort
	}
	if n, convErr := strconv.Atoi(port); convErr == nil && n == 443 {
		return h
	}
	return hostPort
}

// hasAuthoritativeEnvToken reports whether an environment variable token
// applies to lookupHost (or its normalized/parent host) without touching the
// OS keyring.
func hasAuthoritativeEnvToken(fullConfig func() (gh.Config, error), lookupHost string) bool {
	if fullConfig == nil || lookupHost == "" {
		return false
	}
	cfg, err := fullConfig()
	if err != nil || cfg == nil {
		return false
	}
	auth := cfg.Authentication()
	if auth == nil {
		return false
	}
	if _, ok := auth.EnvToken(lookupHost); ok {
		return true
	}
	if norm := ghauth.NormalizeHostname(lookupHost); norm != "" && !strings.EqualFold(norm, lookupHost) {
		if _, ok := auth.EnvToken(norm); ok {
			return true
		}
	}
	if strings.HasPrefix(strings.ToLower(lookupHost), "gist.") {
		if stripped := lookupHost[len("gist."):]; stripped != "" {
			if _, ok := auth.EnvToken(stripped); ok {
				return true
			}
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
	if strings.HasPrefix(strings.ToLower(lookupHost), "gist.") {
		if stripped := lookupHost[len("gist."):]; stripped != "" && !slices.ContainsFunc(candidates, func(c string) bool {
			return strings.EqualFold(c, stripped)
		}) {
			candidates = append(candidates, stripped)
		}
	}
	return candidates
}

// resolveBoundScopeForGitHost checks whether sp binds the current working
// directory or requested path owner for lookupHost (or its parent host when
// gist.<host> is not directly configured in hosts.yml/keyring). Owner bindings
// on a parent host do not apply to gist.<host>.
func resolveBoundScopeForGitHost(ctx context.Context, sp authresolve.ScopeProvider, fullConfig func() (gh.Config, error), lookupHost, owner string) (authresolve.ScopeMatch, bool, error) {
	if sp == nil || lookupHost == "" {
		return authresolve.ScopeMatch{}, false, nil
	}
	for _, h := range gitCredentialHostCandidates(fullConfig, lookupHost) {
		isGistParentFallback := strings.HasPrefix(strings.ToLower(lookupHost), "gist.") && !strings.EqualFold(h, lookupHost)
		var (
			match authresolve.ScopeMatch
			ok    bool
			err   error
		)
		if owner != "" {
			if osp, hasOwner := sp.(authresolve.OwnerScopeProvider); hasOwner {
				match, ok, err = osp.ResolveScopeForOwner(ctx, h, owner)
			} else {
				match, ok, err = sp.ResolveScope(ctx, h)
			}
		} else {
			match, ok, err = sp.ResolveScope(ctx, h)
		}
		if err != nil {
			if isGistParentFallback {
				if _, isAmbig := errors.AsType[*authresolve.AmbiguousOwnerBindingError](err); isAmbig {
					continue
				}
			}
			return authresolve.ScopeMatch{}, false, err
		}
		if ok {
			if isGistParentFallback && match.Source == authresolve.SourceOwner {
				continue
			}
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
	if fullConfig == nil || host == "" || username == "" {
		return false
	}
	cfg, err := fullConfig()
	if err != nil || cfg == nil {
		return false
	}
	auth := cfg.Authentication()
	if auth == nil || len(auth.UsersForHost(host)) > 0 {
		return false
	}
	activeUser, _ := auth.ActiveUser(host)
	if activeUser == "" || strings.EqualFold(activeUser, tokenUser) {
		return true
	}
	return strings.EqualFold(activeUser, username)
}

type persistedHostsProvider interface {
	PersistedHosts() []string
}

// hasDirectConfiguredHost reports whether host has any persisted configuration
// or keyring entry (including an unreadable or malformed record), so gist.<host>
// never falls back to its parent host when gist.<host> was configured. It avoids
// auth.Hosts() because that includes ambient GH_HOST even with no saved config.
func hasDirectConfiguredHost(fullConfig func() (gh.Config, error), host string) bool {
	if fullConfig == nil || host == "" {
		return false
	}
	cfg, err := fullConfig()
	if err != nil || cfg == nil {
		return true
	}
	auth := cfg.Authentication()
	if auth == nil {
		return false
	}
	if len(auth.UsersForHost(host)) > 0 {
		return true
	}
	if persisted, ok := auth.(persistedHostsProvider); ok {
		if slices.ContainsFunc(persisted.PersistedHosts(), func(h string) bool {
			return strings.EqualFold(h, host)
		}) {
			return true
		}
	}
	if activeUser, err := auth.ActiveUser(host); err == nil && activeUser != "" {
		return true
	}
	if tok, err := auth.TokenFromKeyring(host); err == nil && tok != "" {
		return true
	}
	if tok, err := keyring.Get("gh:_refreshable:"+host, ""); err == nil && tok != "" {
		return true
	}
	return false
}

// resolveGitHost resolves credentials for a Git HTTPS host, retrying with the
// "gist." prefix stripped only when a gist host genuinely has no direct
// authentication configured. It disables api_host reverse mapping because
// api_host applies to API requests, not Git HTTPS remotes.
func resolveGitHost(ctx context.Context, resolver *authresolve.Resolver, fullConfig func() (gh.Config, error), host, owner string) (authresolve.Resolution, error) {
	res, err := resolveDirectGitHost(ctx, resolver, host, owner)
	if !strings.HasPrefix(strings.ToLower(host), "gist.") {
		return res, err
	}
	// Do not fall back to the parent host on errors (such as expired tokens,
	// missing selected accounts on a directly configured gist host, or storage
	// errors), when a usable or expired credential was already resolved, when
	// stripping leaves an empty host, when host already normalizes to the
	// stripped host (for example gist.github.com -> github.com), or when
	// gist.<host> has a direct configured/unreadable entry of its own.
	if err != nil {
		return authresolve.Resolution{}, err
	}
	if res.Credential.Token != "" || res.RefreshStatus == gh.RefreshStatusExpired {
		return res, nil
	}
	stripped := host[len("gist."):]
	if stripped == "" || strings.EqualFold(ghauth.NormalizeHostname(host), ghauth.NormalizeHostname(stripped)) {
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
			if osp, hasOwner := sp.(authresolve.OwnerScopeProvider); hasOwner {
				_, hasExactBinding, scopeErr = osp.ResolveScopeForOwner(ctx, host, owner)
			} else {
				_, hasExactBinding, scopeErr = sp.ResolveScope(ctx, host)
			}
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
	// Owner bindings on a parent host do not apply to gist.<host>; when no
	// explicit account override is active and fullConfig is available, resolve
	// against the parent host without re-inferring owner bindings from cwd.
	if resolver.Selection().Account == "" && fullConfig != nil {
		return resolveDirectGitHost(ctx, authresolve.New(fullConfig), stripped, "")
	}
	return resolveDirectGitHost(ctx, resolver, stripped, owner)
}

func resolveDirectGitHost(ctx context.Context, resolver *authresolve.Resolver, host, owner string) (authresolve.Resolution, error) {
	return resolver.Resolve(ctx, authresolve.Target{
		Host:           host,
		Owner:          owner,
		DisableAPIHost: true,
	})
}
