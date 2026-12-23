// Package authresolve resolves the effective GitHub account and credential
// for a target host.
package authresolve

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"runtime"
	"slices"
	"strings"
	"sync"

	"github.com/cli/cli/v2/api"
	"github.com/cli/cli/v2/internal/gh"
	pkgauth "github.com/cli/cli/v2/pkg/auth"
	ghauth "github.com/cli/go-gh/v2/pkg/auth"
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
	// SourceBindingRepository indicates a persistent repository/worktree identity binding.
	SourceBindingRepository Source = "binding_repository"
	// SourceBindingDirectory indicates a persistent directory-tree identity binding.
	SourceBindingDirectory Source = "binding_directory"
	// SourceBindingOwner indicates a persistent repository-owner identity binding.
	SourceBindingOwner Source = "binding_owner"
	// SourceActive indicates the saved active account for the host.
	SourceActive Source = "active"
)

// IsBinding reports whether s represents a persistent identity binding.
func (s Source) IsBinding() bool {
	return s == SourceBindingRepository || s == SourceBindingDirectory || s == SourceBindingOwner
}

// ScopeLabel returns the human-readable binding scope name for s
// ("repository", "directory", or "owner"), or "scope" for non-binding sources.
func (s Source) ScopeLabel() string {
	switch s {
	case SourceBindingRepository:
		return "repository"
	case SourceBindingDirectory:
		return "directory"
	case SourceBindingOwner:
		return "owner"
	default:
		return "scope"
	}
}

// GistParentHost strips a case-insensitive leading "gist." subdomain prefix
// from host (covering gist.github.com, gist.<tenant>.ghe.com, and gist.<ghes>)
// and returns the remaining parent hostname.
func GistParentHost(host string) (string, bool) {
	lower := strings.ToLower(host)
	stripped, ok := strings.CutPrefix(lower, "gist.")
	if !ok || stripped == "" {
		return "", false
	}
	return host[len("gist."):], true
}

// AccountEnvVar is the environment variable selecting a saved GitHub account
// login for a single command invocation.
const AccountEnvVar = "GH_ACCOUNT"

// Selection captures an invocation-local account override from --account or GH_ACCOUNT.
type Selection struct {
	Account string
	Source  Source
}

// SelectionFromEnv returns the invocation-local account override from
// AccountEnvVar, or a zero Selection when unset or blank.
func SelectionFromEnv() Selection {
	account := strings.TrimSpace(os.Getenv(AccountEnvVar))
	if account == "" {
		return Selection{}
	}
	return Selection{Account: account, Source: SourceEnvAccount}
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

	// DisableOwnerScope skips owner-based persistent bindings (including
	// cwd remote-owner inference) while still allowing higher-precedence
	// repository and directory bindings. Git HTTPS credential helpers set this
	// when falling back from gist.<host> to its parent host.
	DisableOwnerScope bool
}

// ScopeMatch represents a persistent identity binding that applies to a host
// in the current working context.
type ScopeMatch struct {
	Identity string
	// Host is the host the binding applies to. An empty value matches any host.
	Host string
	// Account is the account as written in the binding. It is matched
	// case-insensitively against saved logins.
	Account string
	Source  Source
	// ScopePath is the repository (Git common directory), directory path, or
	// normalized owner login the binding applies to.
	ScopePath string
}

// ScopeProvider resolves persistent repository, directory, and owner bindings
// for a host.
type ScopeProvider interface {
	ResolveScope(ctx context.Context, host string) (ScopeMatch, bool, error)
	// ResolvePathScope resolves only persistent repository and directory bindings
	// for host, skipping owner bindings and remote-owner inference completely.
	ResolvePathScope(ctx context.Context, host string) (ScopeMatch, bool, error)
	HasOwnerBindings(host string) bool
	ResolveScopeForOwner(ctx context.Context, host, owner string) (ScopeMatch, bool, error)
}

// AuthProvider is the minimal authentication storage seam required by Resolver.
type AuthProvider interface {
	EnvToken(hostname string) (gh.Credential, bool)
	ActiveToken(hostname string) gh.Credential
	ActiveTokenWithRefresh(hostname string) (gh.Credential, gh.RefreshStatus, error)
	ActiveUser(hostname string) (string, error)
	UsersForHost(hostname string) []string
	TokenForUser(hostname, username string) (gh.Credential, error)
	TokenForUserWithRefresh(hostname, username string) (gh.Credential, gh.RefreshStatus, error)
	HostForAPIHost(apiHost string) (string, bool)
	Hosts() []string
}

// Resolution describes the winning account, credential, and provenance for a host.
// Unlike ScopeMatch, which describes a binding as configured, it describes the
// outcome of resolution for any source.
type Resolution struct {
	// Host is the canonical host the credential belongs to, after api_host mapping.
	Host string
	// Account is the matched saved login, which may differ in case from the
	// account written in a binding.
	Account string
	Source  Source
	// Identity and ScopePath are set only when Source is a binding source.
	Identity      string
	ScopePath     string
	Credential    gh.Credential
	RefreshStatus gh.RefreshStatus
}

// abortError marks an error as matching pkgauth.ErrMustAbort without altering
// its user-facing Error text.
type abortError struct {
	err error
}

func (e *abortError) Error() string { return e.err.Error() }
func (e *abortError) Unwrap() error { return e.err }
func (e *abortError) Is(target error) bool {
	return target == pkgauth.ErrMustAbort
}

func mustAbort(err error) error {
	if err == nil || errors.Is(err, pkgauth.ErrMustAbort) {
		return err
	}
	return &abortError{err: err}
}

// AccountNotFoundError is returned when an explicit --account or GH_ACCOUNT
// override names an account that is not logged in on the target host.
type AccountNotFoundError struct {
	Host    string
	Account string
	Source  Source
}

func (e *AccountNotFoundError) Error() string {
	return fmt.Sprintf("account %[1]q is not logged in on %[2]s; run `gh auth login --hostname %[2]s`", e.Account, e.Host)
}

func (e *AccountNotFoundError) Is(target error) bool {
	return target == pkgauth.ErrMustAbort
}

// BoundAccountMissingError is returned when a persistent identity binding
// points at an account that is no longer logged in on the target host.
// Resolution fails closed.
type BoundAccountMissingError struct {
	Host      string
	Account   string
	Identity  string
	Source    Source
	ScopePath string
}

func (e *BoundAccountMissingError) Error() string {
	return fmt.Sprintf(
		"identity %[1]q binds this %[2]s to %[3]s account %[4]q, which is not logged in; run `gh auth login --hostname %[3]s` or `%[5]s`",
		e.Identity, e.Source.ScopeLabel(), e.Host, e.Account, FormatUnsetCommand(e.Source, e.ScopePath, e.Host),
	)
}

func (e *BoundAccountMissingError) Is(target error) bool {
	return target == pkgauth.ErrMustAbort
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

func (e *AmbiguousOwnerBindingError) Is(target error) bool {
	return target == pkgauth.ErrMustAbort
}

// FormatUnsetCommand returns the shell-quoted `gh auth use --unset` command
// targeting the given binding scope and host.
func FormatUnsetCommand(src Source, scopePath, host string) string {
	return formatUnsetCommandForOS(runtime.GOOS == "windows", src, scopePath, host)
}

func formatUnsetCommandForOS(isWindows bool, src Source, scopePath, host string) string {
	args := []string{"gh", "auth", "use", "--unset"}
	switch {
	case src == SourceBindingDirectory && scopePath != "":
		args = append(args, "--directory", scopePath)
	case src == SourceBindingOwner && scopePath != "":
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
		return fmt.Sprintf("the token for %[1]s account %[2]s has expired; please run `gh auth login --hostname %[1]s` to re-authenticate", e.Host, e.Account)
	}
	return fmt.Sprintf("the token for %[1]s has expired; please run `gh auth login --hostname %[1]s` to re-authenticate", e.Host)
}

func (e *ExpiredTokenError) Is(target error) bool {
	return target == pkgauth.ErrMustAbort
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
	r.mu.Lock()
	defer r.mu.Unlock()
	r.selection = sel
}

// Selection returns the current invocation-local account override.
func (r *Resolver) Selection() Selection {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.selection
}

// SetScopeProvider attaches a persistent scope provider (repository/directory/owner bindings).
func (r *Resolver) SetScopeProvider(provider ScopeProvider) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.scopeProvider = provider
}

// SetDefaultOwner sets the fallback repository owner (for example from -R or
// GH_REPO) used by ActiveTokenWithRefreshForRequest when an outgoing HTTP
// request carries no owner (such as an ID-only GraphQL mutation) and owner
// bindings exist for the request's host. It has no effect when no owner
// bindings exist.
func (r *Resolver) SetDefaultOwner(host, owner string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.defaultOwnerHost = strings.TrimSpace(host)
	r.defaultOwner = strings.TrimSpace(owner)
}

// ScopeProvider returns the attached persistent scope provider, if any.
func (r *Resolver) ScopeProvider() ScopeProvider {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.scopeProvider
}

// Warnings returns deduplicated warnings recorded during resolution in order.
func (r *Resolver) Warnings() []string {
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

// ActiveTokenWithRefresh resolves a refresh-aware credential for host without
// following an api_host hop itself, so callers using api.CredentialHost (such
// as api.AddAuthTokenHeaderWithRefresh) perform at most one api_host hop.
func (r *Resolver) ActiveTokenWithRefresh(host string) (gh.Credential, gh.RefreshStatus, error) {
	auth, err := r.authFunc()
	if err != nil {
		return gh.Credential{}, gh.RefreshStatusInapplicable, mustAbort(err)
	}
	if host != "" {
		normalized := ghauth.NormalizeHostname(host)
		if api.CredentialHost(normalized, auth.HostForAPIHost, func(h string) bool {
			return auth.ActiveToken(h).Token != ""
		}) != normalized {
			return gh.Credential{}, gh.RefreshStatusInapplicable, nil
		}
	}
	res, err := r.resolve(context.Background(), Target{Host: host}, true, true)
	return res.Credential, res.RefreshStatus, err
}

// HostForAPIHost delegates to the underlying AuthProvider, satisfying api's
// refreshingConfig interface.
func (r *Resolver) HostForAPIHost(apiHost string) (string, bool) {
	auth, err := r.authFunc()
	if err != nil {
		return "", false
	}
	return auth.HostForAPIHost(apiHost)
}

// ActiveTokenWithRefreshForRequest resolves a refresh-aware credential for host
// using optional request-level owner extraction, satisfying api's
// requestRefreshingConfig interface. Like ActiveTokenWithRefresh, it does not
// follow an api_host hop itself so api.AddAuthTokenHeaderWithRefresh performs
// at most one api_host hop.
//
// Zero-blast-radius fast path: req is only inspected (and req.GetBody() is only
// called) when no env token or --account/GH_ACCOUNT override applies AND the
// attached ScopeProvider reports HasOwnerBindings(normalized) == true.
func (r *Resolver) ActiveTokenWithRefreshForRequest(ctx context.Context, host string, req *http.Request) (gh.Credential, gh.RefreshStatus, error) {
	auth, err := r.authFunc()
	if err != nil {
		return gh.Credential{}, gh.RefreshStatusInapplicable, mustAbort(err)
	}

	normalized := ghauth.NormalizeHostname(host)
	if normalized != "" && api.CredentialHost(normalized, auth.HostForAPIHost, func(h string) bool {
		return auth.ActiveToken(h).Token != ""
	}) != normalized {
		return gh.Credential{}, gh.RefreshStatusInapplicable, nil
	}

	r.mu.RLock()
	sel := r.selection
	sp := r.scopeProvider
	defOwnerHost := r.defaultOwnerHost
	defOwner := r.defaultOwner
	r.mu.RUnlock()

	owner := ""
	_, hasEnv := auth.EnvToken(normalized)
	if sel.Account == "" && sp != nil && !hasEnv && sp.HasOwnerBindings(normalized) {
		owners, err := RequestOwners(req)
		if err != nil {
			return gh.Credential{}, gh.RefreshStatusInapplicable, mustAbort(err)
		}
		switch len(owners) {
		case 0:
			if defOwner != "" && defaultOwnerMatchesHost(defOwnerHost, normalized, host) {
				owner = defOwner
			}
		case 1:
			owner = owners[0]
		default:
			owner, err = r.selectMultiOwner(ctx, sp, normalized, owners)
			if err != nil {
				return gh.Credential{}, gh.RefreshStatusInapplicable, err
			}
		}
	}

	res, err := r.resolve(ctx, Target{Host: host, Owner: owner}, true, true)
	return res.Credential, res.RefreshStatus, err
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

func (r *Resolver) selectMultiOwner(
	ctx context.Context,
	sp ScopeProvider,
	matchedOwnerHost string,
	owners []string,
) (string, error) {
	// If a higher-precedence repository or directory binding already applies to
	// cwd, it governs the entire request uniformly regardless of owner arguments.
	if _, hasPath, err := sp.ResolvePathScope(ctx, matchedOwnerHost); err != nil {
		return "", mustAbort(err)
	} else if hasPath {
		return "", nil
	}

	var (
		matchedOwners     []string
		matchedIdentities []string
		matchedAccounts   []string
	)
	for _, o := range owners {
		match, ok, scopeErr := sp.ResolveScopeForOwner(ctx, matchedOwnerHost, o)
		if scopeErr != nil {
			return "", mustAbort(scopeErr)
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
		return owners[0], nil
	}
	if len(matchedAccounts) > 1 {
		slices.Sort(matchedOwners)
		slices.Sort(matchedIdentities)
		return "", &AmbiguousOwnerBindingError{
			Host:       matchedOwnerHost,
			Owners:     matchedOwners,
			Identities: matchedIdentities,
		}
	}

	return matchedOwners[0], nil
}

// ResolveWithRefresh resolves the effective account and credential for target,
// renewing expiring OAuth tokens when needed.
func (r *Resolver) ResolveWithRefresh(ctx context.Context, target Target) (Resolution, error) {
	return r.resolve(ctx, target, true, false)
}

// Resolve resolves the effective account and credential for target
// without contacting the OAuth token refresh endpoint.
func (r *Resolver) Resolve(ctx context.Context, target Target) (Resolution, error) {
	return r.resolve(ctx, target, false, false)
}

func (r *Resolver) resolve(ctx context.Context, target Target, refresh bool, skipAPIHostHop bool) (Resolution, error) {
	auth, err := r.authFunc()
	if err != nil {
		return Resolution{}, mustAbort(err)
	}

	r.mu.RLock()
	sel := r.selection
	scopeProvider := r.scopeProvider
	r.mu.RUnlock()

	var canonicalHost string
	var mappedViaAPIHost bool
	if target.Host != "" {
		host := ghauth.NormalizeHostname(target.Host)
		if skipAPIHostHop || target.DisableAPIHost {
			canonicalHost = host
		} else {
			canonicalHost = api.CredentialHost(host, auth.HostForAPIHost, func(h string) bool {
				return auth.ActiveToken(h).Token != ""
			})
			mappedViaAPIHost = canonicalHost != host
		}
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
		// Leave unknown external hosts (such as gist.githubusercontent.com) unauthenticated.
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
		src := sel.Source
		if src == "" {
			src = SourceFlag
		}
		cred, status, err := lookupUserTokenStrict(auth, canonicalHost, storedHost, matched, refresh)
		if err != nil {
			if errors.Is(err, pkgauth.ErrMustAbort) || cred.Token == "" {
				return Resolution{}, mustAbort(err)
			}
			return Resolution{
				Host:          canonicalHost,
				Account:       matched,
				Source:        src,
				Credential:    cred,
				RefreshStatus: status,
			}, err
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
			err        error
		)
		switch {
		case target.DisableOwnerScope:
			scopeMatch, hasScope, err = scopeProvider.ResolvePathScope(ctx, canonicalHost)
		case target.Owner != "":
			scopeMatch, hasScope, err = scopeProvider.ResolveScopeForOwner(ctx, canonicalHost, target.Owner)
		default:
			scopeMatch, hasScope, err = scopeProvider.ResolveScope(ctx, canonicalHost)
		}
		if err != nil {
			return Resolution{}, mustAbort(err)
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
				if errors.Is(err, pkgauth.ErrMustAbort) || cred.Token == "" {
					return Resolution{}, mustAbort(err)
				}
				return Resolution{
					Host:          canonicalHost,
					Account:       matched,
					Source:        scopeMatch.Source,
					Identity:      scopeMatch.Identity,
					ScopePath:     scopeMatch.ScopePath,
					Credential:    cred,
					RefreshStatus: status,
				}, err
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
	var (
		cred   gh.Credential
		status = gh.RefreshStatusInapplicable
	)
	if refresh {
		cred, status, err = auth.ActiveTokenWithRefresh(canonicalHost)
	} else {
		cred = auth.ActiveToken(canonicalHost)
		err = nil
	}
	activeUser, _ := auth.ActiveUser(canonicalHost)
	return Resolution{
		Host:          canonicalHost,
		Account:       activeUser,
		Source:        SourceActive,
		Credential:    cred,
		RefreshStatus: status,
	}, err
}

// IsKnownHost reports whether host is a built-in GitHub host (github.com,
// github.localhost, or a *.ghe.com tenancy host) or is configured in auth.
func IsKnownHost(auth AuthProvider, host string) bool {
	return isKnownHost(auth, host, false)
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
	return slices.ContainsFunc(auth.Hosts(), func(h string) bool {
		return strings.EqualFold(h, host)
	})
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

// MatchingHostKeys returns host followed by any distinct known host keys in
// auth that match host case-insensitively, sorted deterministically.
func MatchingHostKeys(auth AuthProvider, host string) []string {
	var extras []string
	seen := map[string]struct{}{host: {}}
	for _, known := range auth.Hosts() {
		if _, exists := seen[known]; exists {
			continue
		}
		if strings.EqualFold(known, host) {
			seen[known] = struct{}{}
			extras = append(extras, known)
		}
	}
	slices.Sort(extras)
	return append([]string{host}, extras...)
}

// LoggedInUsersForHost returns all saved account logins across host and any
// case-equivalent host keys in auth, deduplicated case-insensitively
// (preferring the normalized host key's entries first) and sorted
// alphabetically.
func LoggedInUsersForHost(auth AuthProvider, host string) []string {
	seen := map[string]struct{}{}
	var merged []string
	for _, key := range MatchingHostKeys(auth, host) {
		users := slices.Clone(auth.UsersForHost(key))
		slices.Sort(users)
		for _, u := range users {
			lower := strings.ToLower(u)
			if _, exists := seen[lower]; exists {
				continue
			}
			seen[lower] = struct{}{}
			merged = append(merged, u)
		}
	}
	slices.Sort(merged)
	return merged
}

// ActiveUserForHost returns the active user for host or its first matching
// case-equivalent host key.
func ActiveUserForHost(auth AuthProvider, host string) string {
	for _, key := range MatchingHostKeys(auth, host) {
		if activeUser, err := auth.ActiveUser(key); err == nil && activeUser != "" {
			return activeUser
		}
	}
	return ""
}

// MatchLoggedInUser finds candidate in users case-insensitively and returns
// the canonical stored login.
func MatchLoggedInUser(users []string, candidate string) (string, bool) {
	for _, u := range users {
		if strings.EqualFold(u, candidate) {
			return u, true
		}
	}
	return "", false
}

// IsAccountLoggedIn reports whether account is currently saved on host or any
// case-equivalent host key in auth.
func IsAccountLoggedIn(auth AuthProvider, host, account string) bool {
	_, ok := MatchLoggedInUser(LoggedInUsersForHost(auth, host), account)
	return ok
}

// findSavedUser locates candidate under canonicalHost first, then across any
// distinct case-equivalent host keys in auth.Hosts() sorted alphabetically.
func findSavedUser(auth AuthProvider, canonicalHost, candidate string) (storedHost, matchedUser string, ok bool) {
	for _, hostKey := range MatchingHostKeys(auth, canonicalHost) {
		if matched, found := MatchLoggedInUser(auth.UsersForHost(hostKey), candidate); found {
			return hostKey, matched, true
		}
	}
	return "", "", false
}

// lookupUserTokenStrict resolves the credential for an explicitly selected or
// bound account. Deliberate fail-closed outcomes (expired refresh tokens or
// missing usable credentials) are marked with pkgauth.ErrMustAbort, while
// transient refresh errors are returned alongside any still-usable token so
// callers preserve AuthConfig's best-effort contract. storedHost is used for
// storage reads while displayHost is preserved in user-facing errors.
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
		if cred.Token == "" {
			return gh.Credential{}, status, mustAbort(err)
		}
		return cred, status, err
	}
	if cred.Token == "" {
		return gh.Credential{}, status, mustAbort(fmt.Errorf("no usable token found for %[1]s account %[2]q; run `gh auth login --hostname %[1]s`", displayHost, user))
	}
	return cred, status, nil
}

func selectionLabel(sel Selection) string {
	if sel.Source == SourceEnvAccount {
		return AccountEnvVar
	}
	return "--account"
}
