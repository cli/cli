// Package authresolve resolves the effective GitHub account and credential
// for a target host without mutating persistent authentication configuration.
package authresolve

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"runtime"
	"slices"
	"strings"
	"sync"

	"github.com/cli/cli/v2/internal/gh"
	"github.com/cli/cli/v2/internal/keyring"
	ghauth "github.com/cli/go-gh/v2/pkg/auth"
	ghconfig "github.com/cli/go-gh/v2/pkg/config"
	shellquote "github.com/kballard/go-shellquote"
)

// Source describes how an account or credential was chosen for a host.
type Source string

const (
	// SourceEnvToken indicates an environment variable token (such as GH_TOKEN).
	SourceEnvToken Source = "env_token"
	// SourceFlag indicates an explicit --account CLI flag override.
	SourceFlag Source = "flag"
	// SourceEnvAccount indicates an explicit GH_ACCOUNT environment override.
	SourceEnvAccount Source = "env_account"
	// SourceRepository indicates a persistent repository/worktree identity binding.
	SourceRepository Source = "repository"
	// SourceDirectory indicates a persistent directory-tree identity binding.
	SourceDirectory Source = "directory"
	// SourceOwner indicates a persistent repository-owner identity binding.
	SourceOwner Source = "owner"
	// SourceActive indicates the saved active account for the host.
	SourceActive Source = "active"
)

// Selection captures an invocation-local account override from --account or GH_ACCOUNT.
type Selection struct {
	Account string
	Source  Source
}

// Target identifies the destination being authenticated.
type Target struct {
	Host string

	// Owner optionally narrows persistent scope resolution to a matching owner
	// binding (for example extracted from an HTTP request or Git credential path).
	// Higher-precedence tiers (env token, --account/GH_ACCOUNT, repository
	// binding, and directory binding) still take precedence over owner bindings.
	Owner string

	// DisableAPIHost disables reverse-mapping Host through configured api_host
	// entries. Git HTTPS credential helpers set this so api_host gateways do
	// not receive or affect another GitHub host's Git credentials.
	DisableAPIHost bool
}

// ScopeMatch represents a persistent identity binding that applies to a host
// in the current working context.
type ScopeMatch struct {
	Identity  string
	Host      string
	Account   string
	Source    Source
	ScopePath string
}

// ScopeProvider resolves persistent repository or directory bindings for a host.
type ScopeProvider interface {
	ResolveScope(ctx context.Context, host string) (ScopeMatch, bool, error)
}

// OwnerScopeProvider is optionally implemented by a ScopeProvider that also
// supports opt-in owner-based identity bindings (`gh auth use --owner`).
type OwnerScopeProvider interface {
	ScopeProvider
	HasOwnerBindings(host string) bool
	ResolveScopeForOwner(ctx context.Context, host, owner string) (ScopeMatch, bool, error)
	ExtractRequestOwners(req *http.Request) ([]string, error)
}

// AuthProvider is the minimal authentication storage seam required by Resolver.
// It is satisfied by gh.AuthConfig.
type AuthProvider interface {
	EnvToken(hostname string) (gh.Credential, bool)
	ActiveToken(hostname string) gh.Credential
	ActiveTokenWithRefresh(hostname string) (gh.Credential, gh.RefreshStatus, error)
	ActiveUser(hostname string) (string, error)
	UsersForHost(hostname string) []string
	TokenForUser(hostname, username string) (gh.Credential, error)
	TokenForUserWithRefresh(hostname, username string) (gh.Credential, gh.RefreshStatus, error)
	TokenFromKeyring(hostname string) (string, error)
	HostForAPIHost(apiHost string) (string, bool)
	Hosts() []string
}

// exactHostTokenProvider is optionally implemented by storage-backed providers
// (such as *config.AuthConfig) to read a host-level oauth_token by exact key
// without go-gh normalizing subdomain hostnames back to github.com.
type exactHostTokenProvider interface {
	HostOAuthToken(hostname string) (string, bool)
}

// persistedHostsProvider is optionally implemented by storage-backed providers
// to list hosts persisted directly in hosts.yml without ambient GH_HOST.
type persistedHostsProvider interface {
	PersistedHosts() []string
}

// Resolution describes the winning account, credential, and provenance for a host.
type Resolution struct {
	Host          string
	Account       string
	Source        Source
	Identity      string
	ScopePath     string
	Credential    gh.Credential
	RefreshStatus gh.RefreshStatus
}

// AccountNotFoundError is returned when an explicit --account or GH_ACCOUNT
// override names an account that is not logged in on the target host.
type AccountNotFoundError struct {
	Host    string
	Account string
	Source  Source
}

func (e *AccountNotFoundError) Error() string {
	return fmt.Sprintf("account %q is not logged in on %s; run `gh auth login --hostname %s`", e.Account, e.Host, e.Host)
}

// BoundAccountMissingError is returned when a persistent identity binding
// points at an account that is no longer logged in on the target host.
// Resolution fails closed rather than falling back to the global active account.
type BoundAccountMissingError struct {
	Host      string
	Account   string
	Identity  string
	Source    Source
	ScopePath string
}

func (e *BoundAccountMissingError) Error() string {
	scopeLabel := "scope"
	switch e.Source {
	case SourceRepository:
		scopeLabel = "repository"
	case SourceDirectory:
		scopeLabel = "directory"
	case SourceOwner:
		scopeLabel = "owner"
	}
	return fmt.Sprintf(
		"identity %q binds this %s to %s account %q, which is not logged in; run `gh auth login --hostname %s` or `%s`",
		e.Identity, scopeLabel, e.Host, e.Account, e.Host, FormatUnsetCommand(e.Source, e.ScopePath, e.Host),
	)
}

// AmbiguousOwnerBindingError is returned when a repository's remotes (or a
// multi-owner request) match multiple owner bindings on the same host that
// point to different identities.
type AmbiguousOwnerBindingError struct {
	Host       string
	Owners     []string
	Identities []string
}

func (e *AmbiguousOwnerBindingError) Error() string {
	if len(e.Identities) > 0 {
		return fmt.Sprintf(
			"multiple owner bindings on %s match (%s -> %s); run `gh auth use <identity>` in this repository to choose one explicitly",
			e.Host, strings.Join(e.Owners, ", "), strings.Join(e.Identities, ", "),
		)
	}
	return fmt.Sprintf(
		"multiple owner bindings on %s match (%s); run `gh auth use <identity>` in this repository to choose one explicitly",
		e.Host, strings.Join(e.Owners, ", "),
	)
}

// FormatUnsetCommand returns the shell-quoted `gh auth use --unset` command
// targeting the given binding scope and host.
func FormatUnsetCommand(src Source, scopePath, host string) string {
	return formatUnsetCommandForOS(runtime.GOOS == "windows", src, scopePath, host)
}

func formatUnsetCommandForOS(isWindows bool, src Source, scopePath, host string) string {
	args := []string{"gh", "auth", "use", "--unset"}
	switch {
	case src == SourceDirectory && scopePath != "":
		args = append(args, "--directory", scopePath)
	case src == SourceOwner && scopePath != "":
		args = append(args, "--owner", scopePath)
	}
	if host != "" {
		args = append(args, "--hostname", host)
	}
	if !isWindows {
		return shellquote.Join(args...)
	}
	quoted := make([]string, len(args))
	for i, arg := range args {
		quoted[i] = quoteWindowsArg(arg)
	}
	return strings.Join(quoted, " ")
}

func quoteWindowsArg(arg string) string {
	if arg == "" {
		return `""`
	}
	if !strings.ContainsAny(arg, " \t\n\r&|<>^%\"'()") {
		return arg
	}
	escaped := strings.ReplaceAll(arg, `"`, `\"`)
	return `"` + escaped + `"`
}

// ExpiredTokenError is returned when a selected or bound account's refresh
// token has expired and the user must re-authenticate.
type ExpiredTokenError struct {
	Host    string
	Account string
}

func (e *ExpiredTokenError) Error() string {
	if e.Account != "" {
		return fmt.Sprintf("the token for %s account %s has expired; please run `gh auth login --hostname %s` to re-authenticate", e.Host, e.Account, e.Host)
	}
	return fmt.Sprintf("the token for %s has expired; please run `gh auth login --hostname %s` to re-authenticate", e.Host, e.Host)
}

// Resolver resolves per-host credentials according to multi-account precedence:
//
//  1. Environment token (GH_TOKEN / GITHUB_TOKEN / GH_ENTERPRISE_TOKEN / GITHUB_ENTERPRISE_TOKEN)
//  2. Invocation override (--account flag or GH_ACCOUNT environment variable)
//  3. Persistent scope binding (repository/worktree > deepest directory)
//  4. Saved active account for the host
type Resolver struct {
	authFunc func() (AuthProvider, error)

	mu               sync.RWMutex
	selection        Selection
	scopeProvider    ScopeProvider
	defaultOwnerHost string
	defaultOwner     string

	warningsMu sync.Mutex
	warnings   []string
}

// New creates a Resolver backed by a gh.Config loader.
func New(cfgFunc func() (gh.Config, error)) *Resolver {
	return NewWithAuth(func() (AuthProvider, error) {
		cfg, err := cfgFunc()
		if err != nil {
			return nil, err
		}
		return cfg.Authentication(), nil
	})
}

// NewWithAuth creates a Resolver backed directly by an AuthProvider loader.
func NewWithAuth(authFunc func() (AuthProvider, error)) *Resolver {
	return &Resolver{authFunc: authFunc}
}

// SetSelection sets or clears the invocation-local account override.
func (r *Resolver) SetSelection(sel Selection) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.selection = sel
}

// Selection returns the current invocation-local account override.
func (r *Resolver) Selection() Selection {
	if r == nil {
		return Selection{}
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.selection
}

// SetScopeProvider attaches a persistent scope provider (repository/directory/owner bindings).
func (r *Resolver) SetScopeProvider(provider ScopeProvider) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.scopeProvider = provider
}

// SetDefaultOwner sets the fallback repository owner (for example from -R or
// GH_REPO) used by ResolveRequestToken when an outgoing HTTP request carries
// no owner (such as an ID-only GraphQL mutation) and owner bindings exist for
// the request's host. It has no effect when no owner bindings exist.
func (r *Resolver) SetDefaultOwner(host, owner string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.defaultOwnerHost = strings.TrimSpace(host)
	r.defaultOwner = strings.TrimSpace(owner)
}

// ScopeProvider returns the attached persistent scope provider, if any.
func (r *Resolver) ScopeProvider() ScopeProvider {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.scopeProvider
}

// Warnings returns deduplicated warnings recorded during resolution in order.
func (r *Resolver) Warnings() []string {
	if r == nil {
		return nil
	}
	r.warningsMu.Lock()
	defer r.warningsMu.Unlock()
	return slices.Clone(r.warnings)
}

func (r *Resolver) addWarning(msg string) {
	r.warningsMu.Lock()
	defer r.warningsMu.Unlock()
	if !slices.Contains(r.warnings, msg) {
		r.warnings = append(r.warnings, msg)
	}
}

// ResolveToken resolves a refresh-aware credential for host and satisfies api.TokenResolver.
func (r *Resolver) ResolveToken(ctx context.Context, host string) (gh.Credential, error) {
	res, err := r.Resolve(ctx, Target{Host: host})
	if err != nil {
		return gh.Credential{}, err
	}
	return res.Credential, nil
}

// ResolveRequestToken resolves a refresh-aware credential for host using
// optional request-level owner extraction and satisfies api.RequestTokenResolver.
//
// Zero-blast-radius fast path: req is only inspected (and req.GetBody() is only
// called) when no env token or --account/GH_ACCOUNT override applies AND the
// attached OwnerScopeProvider reports HasOwnerBindings(canonicalHost) == true.
func (r *Resolver) ResolveRequestToken(ctx context.Context, host string, req *http.Request) (gh.Credential, error) {
	if req == nil || r == nil || r.authFunc == nil {
		return r.ResolveToken(ctx, host)
	}

	r.mu.RLock()
	sel := r.selection
	sp := r.scopeProvider
	defOwnerHost := r.defaultOwnerHost
	defOwner := r.defaultOwner
	r.mu.RUnlock()

	if sel.Account != "" || sp == nil {
		return r.ResolveToken(ctx, host)
	}
	osp, ok := sp.(OwnerScopeProvider)
	if !ok {
		return r.ResolveToken(ctx, host)
	}

	auth, err := r.authFunc()
	if err != nil || auth == nil {
		return r.ResolveToken(ctx, host)
	}

	canonicalHost := fastCanonicalHostForOwnerCheck(auth, host)
	if _, hasEnv := auth.EnvToken(canonicalHost); hasEnv {
		return r.ResolveToken(ctx, host)
	}

	matchedOwnerHost := ""
	if osp.HasOwnerBindings(canonicalHost) {
		matchedOwnerHost = canonicalHost
	} else if normalized := ghauth.NormalizeHostname(host); !strings.EqualFold(normalized, canonicalHost) && osp.HasOwnerBindings(normalized) {
		matchedOwnerHost = normalized
	}
	if matchedOwnerHost == "" {
		return r.ResolveToken(ctx, host)
	}

	owners, err := osp.ExtractRequestOwners(req)
	if err != nil {
		return gh.Credential{}, err
	}
	if len(owners) == 0 {
		if defOwner != "" && defaultOwnerMatchesHost(defOwnerHost, matchedOwnerHost, host) {
			res, err := r.Resolve(ctx, Target{Host: host, Owner: defOwner})
			if err != nil {
				return gh.Credential{}, err
			}
			return res.Credential, nil
		}
		return r.ResolveToken(ctx, host)
	}
	if len(owners) == 1 {
		res, err := r.Resolve(ctx, Target{Host: host, Owner: owners[0]})
		if err != nil {
			return gh.Credential{}, err
		}
		return res.Credential, nil
	}

	return r.resolveMultiOwnerRequestToken(ctx, osp, host, matchedOwnerHost, owners)
}

func defaultOwnerMatchesHost(defHost, matchedOwnerHost, rawHost string) bool {
	if defHost == "" {
		return true
	}
	if strings.EqualFold(defHost, matchedOwnerHost) || strings.EqualFold(defHost, rawHost) {
		return true
	}
	normDef := ghauth.NormalizeHostname(defHost)
	return strings.EqualFold(normDef, matchedOwnerHost) || strings.EqualFold(normDef, ghauth.NormalizeHostname(rawHost))
}

func fastCanonicalHostForOwnerCheck(auth AuthProvider, host string) string {
	normalized := ghauth.NormalizeHostname(host)
	if mapped, ok := auth.HostForAPIHost(normalized); ok && !hasActiveStoredCredential(auth, normalized) {
		return mapped
	}
	return normalized
}

func (r *Resolver) resolveMultiOwnerRequestToken(
	ctx context.Context,
	osp OwnerScopeProvider,
	rawHost, matchedOwnerHost string,
	owners []string,
) (gh.Credential, error) {
	// If a higher-precedence repository or directory binding already applies to
	// cwd, it governs the entire request uniformly regardless of owner arguments.
	firstMatch, hasFirst, err := osp.ResolveScopeForOwner(ctx, matchedOwnerHost, owners[0])
	if err != nil {
		return gh.Credential{}, err
	}
	if hasFirst && (firstMatch.Source == SourceRepository || firstMatch.Source == SourceDirectory) {
		res, err := r.Resolve(ctx, Target{Host: rawHost, Owner: owners[0]})
		if err != nil {
			return gh.Credential{}, err
		}
		return res.Credential, nil
	}

	var (
		matchedOwners     []string
		matchedIdentities []string
		matchedAccounts   []string
	)
	for _, o := range owners {
		match, ok, scopeErr := osp.ResolveScopeForOwner(ctx, matchedOwnerHost, o)
		if scopeErr != nil {
			return gh.Credential{}, scopeErr
		}
		if !ok {
			continue
		}
		if !slices.Contains(matchedOwners, match.ScopePath) {
			matchedOwners = append(matchedOwners, match.ScopePath)
		}
		if !slices.Contains(matchedIdentities, match.Identity) {
			matchedIdentities = append(matchedIdentities, match.Identity)
		}
		if !slices.ContainsFunc(matchedAccounts, func(a string) bool { return strings.EqualFold(a, match.Account) }) {
			matchedAccounts = append(matchedAccounts, match.Account)
		}
	}

	if len(matchedOwners) == 0 {
		// None of the requested owners matched an owner binding. Pass owners[0]
		// so higher-precedence repo/dir bindings still apply while avoiding
		// falling back to unrelated cwd remote owners.
		res, err := r.Resolve(ctx, Target{Host: rawHost, Owner: owners[0]})
		if err != nil {
			return gh.Credential{}, err
		}
		return res.Credential, nil
	}
	if len(matchedAccounts) > 1 {
		slices.Sort(matchedOwners)
		slices.Sort(matchedIdentities)
		return gh.Credential{}, &AmbiguousOwnerBindingError{
			Host:       matchedOwnerHost,
			Owners:     matchedOwners,
			Identities: matchedIdentities,
		}
	}

	res, err := r.Resolve(ctx, Target{Host: rawHost, Owner: matchedOwners[0]})
	if err != nil {
		return gh.Credential{}, err
	}
	return res.Credential, nil
}

// Resolve resolves the effective account and credential for target, renewing
// expiring OAuth tokens when needed.
func (r *Resolver) Resolve(ctx context.Context, target Target) (Resolution, error) {
	return r.resolve(ctx, target, true)
}

// ResolveReadOnly resolves the effective account and credential for target
// without contacting the OAuth token refresh endpoint.
func (r *Resolver) ResolveReadOnly(ctx context.Context, target Target) (Resolution, error) {
	return r.resolve(ctx, target, false)
}

func (r *Resolver) resolve(ctx context.Context, target Target, refresh bool) (Resolution, error) {
	if r == nil || r.authFunc == nil {
		return Resolution{}, errors.New("account resolver is not configured")
	}
	auth, err := r.authFunc()
	if err != nil {
		return Resolution{}, err
	}
	if auth == nil {
		return Resolution{}, errors.New("authentication provider is nil")
	}

	r.mu.RLock()
	sel := r.selection
	scopeProvider := r.scopeProvider
	r.mu.RUnlock()

	canonicalHost, mappedViaAPIHost, prematchedScope, err := resolveCanonicalHost(ctx, auth, target.Host, target.Owner, target.DisableAPIHost, sel, scopeProvider)
	if err != nil {
		return Resolution{}, err
	}

	// 1. Environment token is strictly authoritative for the resolved canonical host.
	if envCred, ok := auth.EnvToken(canonicalHost); ok {
		if sel.Account != "" {
			r.addWarning(fmt.Sprintf("ignoring %s %q for %s because %s is set", selectionLabel(sel), sel.Account, canonicalHost, envCred.Source))
		}
		return Resolution{
			Host:          canonicalHost,
			Source:        SourceEnvToken,
			Credential:    envCred,
			RefreshStatus: gh.RefreshStatusInapplicable,
		}, nil
	}

	// 2. Invocation override (--account flag or GH_ACCOUNT environment variable).
	if sel.Account != "" {
		// Leave unknown external hosts (such as gist.githubusercontent.com)
		// unauthenticated rather than failing with AccountNotFoundError.
		if !isKnownHost(auth, canonicalHost, mappedViaAPIHost) {
			return Resolution{
				Host:          canonicalHost,
				Source:        SourceActive,
				Credential:    gh.Credential{Source: gh.TokenSourceDefault},
				RefreshStatus: gh.RefreshStatusInapplicable,
			}, nil
		}
		storedHost, matched, ok := findSavedUser(auth, canonicalHost, sel.Account)
		if !ok {
			return Resolution{}, &AccountNotFoundError{
				Host:    canonicalHost,
				Account: sel.Account,
				Source:  sel.Source,
			}
		}
		cred, status, err := lookupUserTokenStrict(auth, canonicalHost, storedHost, matched, refresh)
		if err != nil {
			return Resolution{}, err
		}
		src := sel.Source
		if src == "" {
			src = SourceFlag
		}
		return Resolution{
			Host:          canonicalHost,
			Account:       matched,
			Source:        src,
			Credential:    cred,
			RefreshStatus: status,
		}, nil
	}

	// 3. Persistent scope binding (repository/worktree > deepest directory > owner).
	if scopeProvider != nil {
		var (
			scopeMatch ScopeMatch
			hasScope   bool
		)
		if prematchedScope != nil {
			scopeMatch = *prematchedScope
			hasScope = true
		} else {
			scopeMatch, hasScope, err = resolveProviderScope(ctx, scopeProvider, canonicalHost, target.Owner)
			if err != nil {
				return Resolution{}, err
			}
		}
		if hasScope && scopeMatchesHost(scopeMatch.Host, canonicalHost) && (scopeMatch.Host != "" || isKnownHost(auth, canonicalHost, mappedViaAPIHost)) {
			storedHost, matched, ok := findSavedUser(auth, canonicalHost, scopeMatch.Account)
			if !ok {
				return Resolution{}, &BoundAccountMissingError{
					Host:      canonicalHost,
					Account:   scopeMatch.Account,
					Identity:  scopeMatch.Identity,
					Source:    scopeMatch.Source,
					ScopePath: scopeMatch.ScopePath,
				}
			}
			cred, status, err := lookupUserTokenStrict(auth, canonicalHost, storedHost, matched, refresh)
			if err != nil {
				return Resolution{}, err
			}
			return Resolution{
				Host:          canonicalHost,
				Account:       matched,
				Source:        scopeMatch.Source,
				Identity:      scopeMatch.Identity,
				ScopePath:     scopeMatch.ScopePath,
				Credential:    cred,
				RefreshStatus: status,
			}, nil
		}
	}

	// 4. Saved active account fallback.
	// When resolved via HostForAPIHost (for example "garage.github.com"), read
	// by the exact storage key first so go-gh's hostname normalization does not
	// collapse a subdomain host back into "github.com".
	if mappedViaAPIHost {
		activeUser, _ := auth.ActiveUser(canonicalHost)
		if activeUser != "" {
			var (
				cred   gh.Credential
				status = gh.RefreshStatusInapplicable
			)
			if refresh {
				cred, status, _ = auth.TokenForUserWithRefresh(canonicalHost, activeUser)
			} else {
				cred, _ = auth.TokenForUser(canonicalHost, activeUser)
			}
			if cred.Token != "" || status == gh.RefreshStatusExpired {
				return Resolution{
					Host:          canonicalHost,
					Account:       activeUser,
					Source:        SourceActive,
					Credential:    cred,
					RefreshStatus: status,
				}, nil
			}
		}
		// If go-gh would normalize canonicalHost to a different host (for example
		// "garage.github.com" -> "github.com"), do not call ActiveTokenWithRefresh,
		// which would fall back to github.com's stored plaintext token. Check only
		// exact-key legacy storage for canonicalHost.
		if !strings.EqualFold(ghauth.NormalizeHostname(canonicalHost), canonicalHost) {
			if exactProvider, ok := auth.(exactHostTokenProvider); ok {
				if tok, found := exactProvider.HostOAuthToken(canonicalHost); found {
					return Resolution{
						Host:          canonicalHost,
						Account:       activeUser,
						Source:        SourceActive,
						Credential:    gh.Credential{Token: tok, Source: gh.TokenSourceOAuthToken},
						RefreshStatus: gh.RefreshStatusInapplicable,
					}, nil
				}
			}
			if tok, err := auth.TokenFromKeyring(canonicalHost); err == nil && tok != "" {
				return Resolution{
					Host:          canonicalHost,
					Account:       activeUser,
					Source:        SourceActive,
					Credential:    gh.Credential{Token: tok, Source: gh.TokenSourceKeyring},
					RefreshStatus: gh.RefreshStatusInapplicable,
				}, nil
			}
			return Resolution{
				Host:          canonicalHost,
				Account:       activeUser,
				Source:        SourceActive,
				Credential:    gh.Credential{Source: gh.TokenSourceDefault},
				RefreshStatus: gh.RefreshStatusInapplicable,
			}, nil
		}
	}

	var cred gh.Credential
	status := gh.RefreshStatusInapplicable
	if refresh {
		cred, status, _ = auth.ActiveTokenWithRefresh(canonicalHost)
	} else {
		cred = auth.ActiveToken(canonicalHost)
	}
	activeUser, _ := auth.ActiveUser(canonicalHost)
	return Resolution{
		Host:          canonicalHost,
		Account:       activeUser,
		Source:        SourceActive,
		Credential:    cred,
		RefreshStatus: status,
	}, nil
}

func resolveProviderScope(ctx context.Context, sp ScopeProvider, host, owner string) (ScopeMatch, bool, error) {
	if sp == nil {
		return ScopeMatch{}, false, nil
	}
	if owner != "" {
		if osp, ok := sp.(OwnerScopeProvider); ok {
			return osp.ResolveScopeForOwner(ctx, host, owner)
		}
	}
	return sp.ResolveScope(ctx, host)
}

// resolveCanonicalHost maps an api_host gateway back to the configured host
// that owns it. It checks HostForAPIHost first (an in-memory config lookup) so
// ordinary requests never pay an extra keyring read when no api_host mapping
// applies.
func resolveCanonicalHost(ctx context.Context, auth AuthProvider, host, owner string, disableAPIHost bool, sel Selection, scopeProvider ScopeProvider) (canonical string, useExactStorageKey bool, prematchedScope *ScopeMatch, err error) {
	if host == "" {
		return "", false, nil, nil
	}
	normalized := ghauth.NormalizeHostname(host)
	if disableAPIHost {
		// Preserve exact subdomain host storage keys (for example
		// "garage.github.com" or "gist.github.com") when credentials, accounts,
		// or a persistent binding exist directly under that host rather than
		// collapsing to "github.com". Check EnvToken first so GH_TOKEN-only
		// invocations never touch the OS keyring.
		lower := strings.ToLower(host)
		if lower != normalized {
			if _, hasEnv := auth.EnvToken(lower); hasEnv {
				return normalized, false, nil, nil
			}
			if hasExactStoredHostConfig(auth, lower) {
				return lower, true, nil, nil
			}
			if scopeProvider != nil {
				scopeMatch, matchedScope, scopeErr := resolveProviderScope(ctx, scopeProvider, lower, owner)
				if scopeErr != nil {
					return "", false, nil, scopeErr
				}
				if matchedScope && scopeMatchesHost(scopeMatch.Host, lower) {
					return lower, true, &scopeMatch, nil
				}
			}
		}
		return normalized, false, nil, nil
	}

	mapped, ok := auth.HostForAPIHost(normalized)
	if !ok {
		return normalized, false, nil, nil
	}

	// A host claims normalized as its api_host. Keep normalized only if the
	// gateway itself holds a usable non-env stored credential for the effective
	// lookup (ignoring wildcard env tokens like GH_ENTERPRISE_TOKEN).
	if hasActiveStoredCredential(auth, normalized) {
		return normalized, false, nil, nil
	}
	if sel.Account != "" {
		if storedHost, matched, found := findSavedUser(auth, normalized, sel.Account); found {
			if cred, tokErr := auth.TokenForUser(storedHost, matched); tokErr == nil && cred.Token != "" {
				return normalized, false, nil, nil
			}
		}
	} else if scopeProvider != nil {
		// If the mapped host already has an authoritative env token (such as GH_TOKEN),
		// skip querying scopeProvider on the gateway so a scope-provider error cannot
		// block env-token authentication (matching direct host behavior).
		if _, hasMappedEnv := auth.EnvToken(mapped); !hasMappedEnv {
			scopeMatch, matchedScope, scopeErr := resolveProviderScope(ctx, scopeProvider, normalized, owner)
			if scopeErr != nil {
				return "", false, nil, scopeErr
			}
			if matchedScope && scopeMatchesHost(scopeMatch.Host, normalized) {
				if storedHost, matchedUser, found := findSavedUser(auth, normalized, scopeMatch.Account); found {
					if cred, tokErr := auth.TokenForUser(storedHost, matchedUser); tokErr == nil && cred.Token != "" {
						return normalized, false, &scopeMatch, nil
					}
				}
			}
		}
	}

	// Preserve the exact storage key returned by HostForAPIHost (for example
	// "garage.github.com") without re-normalizing it.
	return mapped, true, nil, nil
}

func hasExactStoredHostConfig(auth AuthProvider, exactHost string) bool {
	if exactHost == "" {
		return false
	}
	if len(auth.UsersForHost(exactHost)) > 0 {
		return true
	}
	// Check persisted hosts.yml keys rather than auth.Hosts(), which includes
	// ambient GH_HOST even when GH_HOST has no saved credentials.
	if persisted, ok := auth.(persistedHostsProvider); ok {
		if slices.ContainsFunc(persisted.PersistedHosts(), func(h string) bool {
			return strings.EqualFold(h, exactHost)
		}) {
			return true
		}
	}
	if activeUser, err := auth.ActiveUser(exactHost); err == nil && activeUser != "" {
		return true
	}
	if exactProvider, ok := auth.(exactHostTokenProvider); ok {
		if tok, found := exactProvider.HostOAuthToken(exactHost); found && tok != "" {
			return true
		}
	}
	if tok, err := auth.TokenFromKeyring(exactHost); err == nil && tok != "" {
		return true
	}
	return false
}

func hasActiveStoredCredential(auth AuthProvider, host string) bool {
	if host == "" {
		return false
	}
	if user, err := auth.ActiveUser(host); err == nil && user != "" {
		if cred, err := auth.TokenForUser(host, user); err == nil && cred.Token != "" {
			return true
		}
	}
	cred := auth.ActiveToken(host)
	return cred.Token != "" && !isEnvTokenSource(cred.Source)
}

func isKnownHost(auth AuthProvider, host string, mappedViaAPIHost bool) bool {
	if host == "" {
		return false
	}
	if mappedViaAPIHost || isBuiltInGitHubHost(host) {
		return true
	}
	if len(auth.UsersForHost(host)) > 0 {
		return true
	}
	if slices.ContainsFunc(auth.Hosts(), func(h string) bool {
		return strings.EqualFold(h, host)
	}) {
		return true
	}
	return hasActiveStoredCredential(auth, host)
}

func isBuiltInGitHubHost(host string) bool {
	return strings.EqualFold(host, "github.com") ||
		strings.EqualFold(host, "github.localhost") ||
		ghauth.IsTenancy(host)
}

func scopeMatchesHost(scopeHost, canonicalHost string) bool {
	if scopeHost == "" {
		return true
	}
	if strings.EqualFold(scopeHost, canonicalHost) {
		return true
	}
	return strings.EqualFold(ghauth.NormalizeHostname(scopeHost), canonicalHost)
}

func isEnvTokenSource(source string) bool {
	return strings.HasSuffix(source, "_TOKEN")
}

// findSavedUser locates candidate under canonicalHost first, then across any
// distinct case-equivalent host keys in auth.Hosts() sorted alphabetically.
func findSavedUser(auth AuthProvider, canonicalHost, candidate string) (storedHost, matchedUser string, ok bool) {
	if matched, found := matchSavedUser(auth.UsersForHost(canonicalHost), candidate); found {
		return canonicalHost, matched, true
	}
	var extras []string
	seen := map[string]struct{}{canonicalHost: {}}
	for _, known := range auth.Hosts() {
		if _, exists := seen[known]; exists {
			continue
		}
		if strings.EqualFold(known, canonicalHost) {
			seen[known] = struct{}{}
			extras = append(extras, known)
		}
	}
	slices.Sort(extras)
	for _, hostKey := range extras {
		if matched, found := matchSavedUser(auth.UsersForHost(hostKey), candidate); found {
			return hostKey, matched, true
		}
	}
	return "", "", false
}

func matchSavedUser(users []string, candidate string) (string, bool) {
	for _, u := range users {
		if strings.EqualFold(u, candidate) {
			return u, true
		}
	}
	return "", false
}

// lookupUserTokenStrict resolves the credential for an explicitly selected or
// bound account and fails closed whenever no usable credential exists or the
// stored credential was removed, emptied, or expired on reread. storedHost is
// used for storage reads while displayHost is preserved in user-facing errors.
func lookupUserTokenStrict(auth AuthProvider, displayHost, storedHost, user string, refresh bool) (gh.Credential, gh.RefreshStatus, error) {
	var (
		cred   gh.Credential
		status gh.RefreshStatus
		err    error
	)
	if refresh {
		cred, status, err = auth.TokenForUserWithRefresh(storedHost, user)
	} else {
		cred, err = auth.TokenForUser(storedHost, user)
		status = gh.RefreshStatusInapplicable
	}
	if status == gh.RefreshStatusExpired {
		return gh.Credential{}, status, &ExpiredTokenError{Host: displayHost, Account: user}
	}
	if err != nil {
		if cred.Token == "" || isCredentialStorageError(err, status) {
			return gh.Credential{}, status, err
		}
		// Confirm the stored credential is still present and usable before
		// retaining an access token after a transient renewal failure.
		current, readErr := auth.TokenForUser(storedHost, user)
		if readErr != nil || current.Token == "" {
			return gh.Credential{}, status, err
		}
		cred = current
	}
	if cred.Token == "" {
		return gh.Credential{}, status, fmt.Errorf("no usable token found for %s account %q; run `gh auth login --hostname %s`", displayHost, user, displayHost)
	}
	return cred, status, nil
}

func isCredentialStorageError(err error, status gh.RefreshStatus) bool {
	if errors.Is(err, keyring.ErrNotFound) || errors.Is(err, os.ErrNotExist) || errors.Is(err, gh.ErrRefreshTokenInvalid) {
		return true
	}
	if _, ok := errors.AsType[*ghconfig.KeyNotFoundError](err); ok {
		return true
	}
	// RefreshStatusSkipped legitimately wraps a read-only/permission lock *fs.PathError
	// after verifying the credential; any other path, permission, or config reload error
	// indicates local credential storage could not be verified.
	if status != gh.RefreshStatusSkipped {
		if errors.Is(err, fs.ErrPermission) {
			return true
		}
		if _, ok := errors.AsType[*fs.PathError](err); ok {
			return true
		}
	}
	msg := strings.ToLower(err.Error())
	// A malformed response from the token refresh server leaves the local stored
	// credential intact, so let lookupUserTokenStrict verify and retain it.
	if strings.Contains(msg, "the server returned an invalid credential") {
		return false
	}
	for _, sub := range []string{
		"could not reload configuration",
		"no refreshable credentials found",
		"no token found",
		"access token is empty",
		"refresh token is empty",
		"invalid refreshable credential",
		"yaml:",
	} {
		if strings.Contains(msg, sub) {
			return true
		}
	}
	return false
}

func selectionLabel(sel Selection) string {
	if sel.Source == SourceEnvAccount {
		return "GH_ACCOUNT"
	}
	return "--account"
}
