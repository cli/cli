package featureflags

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/cli/cli/v2/internal/atomicfile"
	"github.com/cli/cli/v2/internal/flock"
	"github.com/cli/cli/v2/internal/gh"
)

const (
	// CacheTTL is how long a cached account evaluation (either flags or a
	// 401/403 rejection) remains fresh before a background refresh is needed.
	CacheTTL = time.Hour
	// RefreshCooldown throttles repeated background refresh attempts after a
	// recent attempt or transient failure.
	RefreshCooldown = time.Minute

	cacheSchemaVersion  = 1
	maxCacheSize        = 2 << 20
	maxRefreshStateSize = 4 << 10
	maxLastErrorLen     = 1024
	refreshTimeout      = 10 * time.Second
	tokenLookupTimeout  = 2 * time.Second
)

// AccountStatus describes the cached evaluation outcome for one account.
type AccountStatus string

const (
	// AccountStatusOK indicates remote flags were fetched successfully.
	AccountStatusOK AccountStatus = "ok"
	// AccountStatusAuthRejected indicates the remote API returned HTTP 401 or 403
	// for this account's stored credential and should not be retried until CacheTTL.
	AccountStatusAuthRejected AccountStatus = "auth_rejected"
)

// cacheDocument is persisted as a single JSON file rather than in `go-gh`'s
// HTTP cache. `go-gh`'s cache only stores GET, HEAD, and GraphQL POST
// responses (not Twirp POST), blocks synchronously on TTL expiry, and keys
// entries using request headers (including Authorization, which can trigger an
// OS keyring read on every foreground startup). A dedicated JSON file supports
// offline stale-while-revalidate startup keyed by (host, user), 1-hour 401/403
// negative caching, upgrade checks on requested_flags, and pruning of
// logged-out accounts without storing any credentials.
type cacheDocument struct {
	Version         int                  `json:"version"`
	Accounts        []cachedAccountEntry `json:"accounts"`
	LastAttemptedAt map[string]time.Time `json:"last_attempted_at,omitempty"`
}

func accountAttemptKey(acct AccountKey) string {
	return acct.Host + "/" + acct.User
}

type cachedAccountEntry struct {
	Host           string          `json:"host"`
	User           string          `json:"user"`
	Endpoint       string          `json:"endpoint"`
	FetchedAt      time.Time       `json:"fetched_at"`
	RequestedFlags []string        `json:"requested_flags,omitempty"`
	Status         AccountStatus   `json:"status"`
	Flags          map[string]bool `json:"flags,omitempty"`
}

type refreshState struct {
	ScopeHash   string    `json:"scope_hash"`
	AttemptID   string    `json:"attempt_id"`
	AttemptedAt time.Time `json:"attempted_at"`
	LastError   string    `json:"last_error,omitempty"`
}

// RefreshRequest records ownership of a scheduled background refresh attempt
// so the caller can pass its attempt ID to the worker or release the cooldown
// if starting the worker fails.
type RefreshRequest struct {
	path              string
	scopeHash         string
	attemptID         string
	attemptedAt       time.Time
	nowFn             func() time.Time
	tryLock           tryLockFunc
	isLockUnsupported func(error) bool
}

// AttemptID returns the unique identifier for this refresh attempt.
func (r *RefreshRequest) AttemptID() string {
	if r == nil {
		return ""
	}
	return r.attemptID
}

type tryLockFunc func(string) (*os.File, func(), error)

// CachePath returns the JSON cache file path for cacheDir. When
// serverURLOverride is non-empty, writes are isolated to override-v1.json so
// development testing does not overwrite the production cache.
func CachePath(cacheDir, serverURLOverride string) string {
	filename := "v1.json"
	if serverURLOverride != "" {
		filename = "override-v1.json"
	}
	return filepath.Join(cacheDir, "feature-flags", filename)
}

// LoadOptions configures synchronous, offline evaluation from local state.
type LoadOptions struct {
	Registry          *Registry
	Config            gh.Config
	CacheDir          string
	ServerURLOverride string
	LookupEnv         func(string) (string, bool)
	Now               func() time.Time
}

// LoadResult holds the startup Snapshot, whether a background refresh is needed,
// and any non-fatal warnings intended for `GH_DEBUG`.
type LoadResult struct {
	Snapshot     Snapshot
	NeedsRefresh bool
	Warnings     []string
}

// LoadFromCache evaluates opts.Registry using environment overrides,
// user-provided `gh` config values, and locally cached remote flags. It never
// performs network I/O or reads the OS keyring.
func LoadFromCache(opts LoadOptions) (LoadResult, error) {
	if opts.Registry == nil || len(opts.Registry.defs) == 0 {
		return LoadResult{}, nil
	}
	lookupEnv := opts.LookupEnv
	if lookupEnv == nil {
		lookupEnv = os.LookupEnv
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	isCI := IsCI(lookupEnv)
	resolved := ResolveAccounts(opts.Config, lookupEnv)
	remoteFlagNames := opts.Registry.RemoteFlagNames()

	var overrideErr error
	if opts.ServerURLOverride != "" {
		if _, err := ValidateServerURL(opts.ServerURLOverride); err != nil {
			overrideErr = err
		}
	}

	var (
		cached   map[AccountKey]cachedAccountEntry
		cacheErr error
	)
	hasEligibleAccount := resolved.ActiveAccount != nil || len(resolved.AnyAccounts) > 0
	if !isCI && overrideErr == nil && len(remoteFlagNames) > 0 && hasEligibleAccount && opts.CacheDir != "" {
		cached, _, cacheErr = readCache(CachePath(opts.CacheDir, opts.ServerURLOverride))
	}

	// Capture now after reading the cache file so a concurrent refresh written
	// right before the read is never mistaken for a future timestamp.
	now := nowFn()

	remoteFlags := make(map[AccountKey]map[string]bool, len(cached))
	for key, entry := range cached {
		if entry.Status != AccountStatusOK || entry.FetchedAt.After(now) {
			continue
		}
		endpoint, err := EndpointURL(key.Host, opts.ServerURLOverride)
		if err != nil || entry.Endpoint != endpoint {
			continue
		}
		remoteFlags[key] = entry.Flags
	}

	snapshot, evalReport := opts.Registry.Evaluate(EvalInputs{
		LookupEnv:        lookupEnv,
		Config:           opts.Config,
		ActiveHost:       resolved.ActiveHost,
		ActiveConfigHost: resolved.ActiveConfigHost,
		ActiveAccount:    resolved.ActiveAccount,
		AnyAccounts:      resolved.AnyAccounts,
		RemoteFlags:      remoteFlags,
	})

	needsRefresh := false
	if !isCI && overrideErr == nil && opts.CacheDir != "" && opts.Config != nil &&
		(evalReport.NeedsActiveRemote || evalReport.NeedsAnyRemote) {
		var needed []AccountKey
		if evalReport.NeedsAnyRemote {
			needed = resolved.AnyAccounts
		} else if resolved.ActiveAccount != nil {
			needed = []AccountKey{*resolved.ActiveAccount}
		}

		if len(needed) > 0 {
			if cacheErr != nil {
				needsRefresh = true
			} else {
				for _, acct := range needed {
					endpoint, err := EndpointURL(acct.Host, opts.ServerURLOverride)
					if err != nil {
						continue
					}
					entry, ok := cached[acct]
					if !ok || !isAccountFresh(entry, endpoint, remoteFlagNames, now) {
						needsRefresh = true
						break
					}
				}
			}
		}
	}

	return LoadResult{
		Snapshot:     snapshot,
		NeedsRefresh: needsRefresh,
		Warnings:     evalReport.Warnings,
	}, errors.Join(overrideErr, cacheErr)
}

// BeginRefresh records a refresh attempt unless the same scope is already
// locked or inside the 1-minute cooldown window. It fails without returning a
// request when the cache/cooldown directory is not writable.
func BeginRefresh(cacheDir, serverURLOverride string) (*RefreshRequest, error) {
	return beginRefresh(cacheDir, serverURLOverride, time.Now, flock.TryLock, flock.IsUnsupported)
}

func beginRefresh(
	cacheDir string,
	serverURLOverride string,
	nowFn func() time.Time,
	tryLock tryLockFunc,
	isLockUnsupported func(error) bool,
) (*RefreshRequest, error) {
	if cacheDir == "" {
		return nil, errors.New("feature flag cache directory is required")
	}
	scope, err := refreshScope(serverURLOverride)
	if err != nil {
		return nil, err
	}
	hash := scopeHash(scope)

	statePath := CachePath(cacheDir, serverURLOverride) + ".refresh"
	if err := os.MkdirAll(filepath.Dir(statePath), 0o700); err != nil {
		return nil, fmt.Errorf("create feature flag cache directory: %w", err)
	}
	_, unlock, err := tryLock(statePath + ".lock")
	if errors.Is(err, flock.ErrLocked) {
		return nil, nil
	}
	if err != nil && !isLockUnsupported(err) {
		return nil, fmt.Errorf("lock feature flag refresh state: %w", err)
	}
	if err == nil {
		defer unlock()
	}

	now := nowFn()
	state, stateErr := readRefreshState(statePath, now)
	if stateErr == nil && state.ScopeHash == hash &&
		!state.AttemptedAt.IsZero() && now.Sub(state.AttemptedAt) < RefreshCooldown {
		if state.LastError != "" {
			return nil, fmt.Errorf("last feature flag refresh failed: %s", state.LastError)
		}
		return nil, nil
	}

	attemptID := newAttemptID()
	if err := writeRefreshState(statePath, refreshState{
		ScopeHash:   hash,
		AttemptID:   attemptID,
		AttemptedAt: now,
	}); err != nil {
		return nil, err
	}

	// If a prior corrupt, oversized, or future-dated refresh state existed, it
	// has now been healed atomically above; return a clean nil error with req.
	return &RefreshRequest{
		path:              statePath,
		scopeHash:         hash,
		attemptID:         attemptID,
		attemptedAt:       now,
		nowFn:             nowFn,
		tryLock:           tryLock,
		isLockUnsupported: isLockUnsupported,
	}, nil
}

// Cancel removes the cooldown marker recorded by BeginRefresh when launching
// the background worker fails, allowing the next invocation to retry immediately.
// If exclusive lock ownership cannot be acquired (including on lock-unsupported
// filesystems), Cancel skips removing the marker so it cannot race a newer attempt.
func (r *RefreshRequest) Cancel() error {
	if r == nil || r.attemptID == "" {
		return nil
	}
	tryLock := r.tryLock
	if tryLock == nil {
		tryLock = flock.TryLock
	}
	isLockUnsupported := r.isLockUnsupported
	if isLockUnsupported == nil {
		isLockUnsupported = flock.IsUnsupported
	}
	nowFn := r.nowFn
	if nowFn == nil {
		nowFn = time.Now
	}

	_, unlock, err := tryLock(r.path + ".lock")
	if errors.Is(err, flock.ErrLocked) || (err != nil && isLockUnsupported(err)) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("lock feature flag refresh state: %w", err)
	}
	defer unlock()

	now := nowFn()
	if r.attemptedAt.After(now) {
		now = r.attemptedAt
	}
	state, err := readRefreshState(r.path, now)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if state.ScopeHash != r.scopeHash || state.AttemptID != r.attemptID {
		return nil
	}
	if err := os.Remove(r.path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove feature flag refresh state: %w", err)
	}
	return nil
}

// RecordRefreshFailure stores a bounded error message in the cooldown file so a
// later `GH_DEBUG` invocation can report why the detached refresh failed. A
// non-empty attemptID from BeginRefresh and an exclusive lock are required so a
// late or unlocked failure can never overwrite a newer attempt's cooldown.
func RecordRefreshFailure(cacheDir, serverURLOverride, attemptID string, refreshErr error) error {
	return recordRefreshFailure(cacheDir, serverURLOverride, attemptID, refreshErr, time.Now, flock.TryLock, flock.IsUnsupported)
}

func recordRefreshFailure(
	cacheDir string,
	serverURLOverride string,
	attemptID string,
	refreshErr error,
	nowFn func() time.Time,
	tryLock tryLockFunc,
	isLockUnsupported func(error) bool,
) error {
	if refreshErr == nil {
		return errors.New("feature flag refresh failure is nil")
	}
	if attemptID == "" {
		return errors.New("feature flag refresh attempt ID is required")
	}
	if cacheDir == "" {
		return errors.New("feature flag cache directory is required")
	}
	scope, err := refreshScope(serverURLOverride)
	if err != nil {
		return err
	}
	hash := scopeHash(scope)

	statePath := CachePath(cacheDir, serverURLOverride) + ".refresh"
	if err := os.MkdirAll(filepath.Dir(statePath), 0o700); err != nil {
		return fmt.Errorf("create feature flag cache directory: %w", err)
	}
	_, unlock, err := tryLock(statePath + ".lock")
	if errors.Is(err, flock.ErrLocked) || (err != nil && isLockUnsupported(err)) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("lock feature flag refresh state: %w", err)
	}
	defer unlock()

	now := nowFn()
	state, stateErr := readRefreshState(statePath, now)
	if stateErr != nil || state.ScopeHash != hash || state.AttemptID != attemptID {
		return nil
	}

	state.LastError = truncateUTF8(refreshErr.Error(), maxLastErrorLen)
	return writeRefreshState(statePath, state)
}

// RefreshOptions configures a background refresh of the feature flag cache.
type RefreshOptions struct {
	Registry          *Registry
	Config            gh.Config
	CacheDir          string
	ServerURLOverride string
	HTTPClient        *http.Client
	LookupEnv         func(string) (string, bool)
	Now               func() time.Time
	// TokenLookup retrieves the stored credential for (host, user). When nil,
	// defaults to a bounded-timeout read-only lookup via stored per-user and
	// legacy host-level credentials (never TokenForUserWithRefresh or env tokens,
	// so a background worker never mutates auth state or spends a rotating
	// refresh token).
	TokenLookup func(ctx context.Context, host, user string) (gh.Credential, error)
}

// Refresh fetches remote feature flags for eligible accounts that are missing
// or stale in the local cache and atomically persists the updated cache file.
// It sends any stored non-expired credential without pre-filtering on token
// prefix, caching HTTP 401/403 rejections for CacheTTL.
func Refresh(ctx context.Context, opts RefreshOptions) error {
	return refresh(ctx, opts, flock.TryLock, flock.IsUnsupported)
}

func refresh(
	ctx context.Context,
	opts RefreshOptions,
	tryLock tryLockFunc,
	isLockUnsupported func(error) bool,
) error {
	lookupEnv := opts.LookupEnv
	if lookupEnv == nil {
		lookupEnv = os.LookupEnv
	}
	if IsCI(lookupEnv) {
		return nil
	}
	if opts.Registry == nil || opts.Config == nil || opts.CacheDir == "" {
		return nil
	}
	flagNames := opts.Registry.RemoteFlagNames()
	if len(flagNames) == 0 {
		return nil
	}
	if opts.ServerURLOverride != "" {
		if _, err := ValidateServerURL(opts.ServerURLOverride); err != nil {
			return err
		}
	}

	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	cacheFile := CachePath(opts.CacheDir, opts.ServerURLOverride)
	cacheDirPath := filepath.Dir(cacheFile)
	if err := os.MkdirAll(cacheDirPath, 0o700); err != nil {
		return fmt.Errorf("create feature flag cache directory: %w", err)
	}
	_, unlock, err := tryLock(cacheFile + ".lock")
	if errors.Is(err, flock.ErrLocked) {
		return nil
	}
	if err != nil && !isLockUnsupported(err) {
		return fmt.Errorf("lock feature flag refresh: %w", err)
	}
	if err == nil {
		defer unlock()
	}

	// Verify we can actually create and remove temporary files in the cache
	// directory before touching credentials or the network. A pre-existing
	// writable lock file inside a read-only directory would otherwise pass
	// TryLock only to fail later on atomicfile.Write.
	if err := verifyDirWritable(cacheDirPath); err != nil {
		return fmt.Errorf("feature flag cache directory is not writable: %w", err)
	}

	resolved := ResolveAccounts(opts.Config, lookupEnv)
	configuredSet := make(map[AccountKey]struct{}, len(resolved.AnyAccounts))
	for _, acct := range resolved.AnyAccounts {
		configuredSet[acct] = struct{}{}
	}

	// Apply the same local override rules as LoadFromCache so inactive accounts'
	// credentials are never read when all ScopeAnyAccount flags are overridden.
	_, evalReport := opts.Registry.Evaluate(EvalInputs{
		LookupEnv:        lookupEnv,
		Config:           opts.Config,
		ActiveHost:       resolved.ActiveHost,
		ActiveConfigHost: resolved.ActiveConfigHost,
		ActiveAccount:    resolved.ActiveAccount,
		AnyAccounts:      resolved.AnyAccounts,
	})

	var candidates []AccountKey
	switch {
	case evalReport.NeedsAnyRemote:
		candidates = slices.Clone(resolved.AnyAccounts)
	case evalReport.NeedsActiveRemote && resolved.ActiveAccount != nil:
		candidates = []AccountKey{*resolved.ActiveAccount}
	}

	existing, existingAttempts, readErr := readCache(cacheFile)
	now := nowFn()
	next := make(map[AccountKey]cachedAccountEntry, len(existing))
	lastAttempted := make(map[string]time.Time, len(existingAttempts))
	dirty := false
	if readErr == nil {
		for key, entry := range existing {
			if _, stillLoggedIn := configuredSet[key]; stillLoggedIn {
				next[key] = entry
			} else {
				dirty = true
			}
		}
		for acct := range configuredSet {
			ak := accountAttemptKey(acct)
			if ts, ok := existingAttempts[ak]; ok && !ts.IsZero() && !ts.After(now) {
				lastAttempted[ak] = ts
			}
		}
		if len(lastAttempted) != len(existingAttempts) {
			dirty = true
		}
	} else {
		// Force replacement of a corrupt cache file once any valid entry is written.
		dirty = len(candidates) > 0
	}

	if len(candidates) == 0 && !dirty {
		return nil
	}

	// Order candidates least-recently-attempted first (never-attempted first) so
	// earlier accounts that repeatedly time out and exhaust the overall budget
	// rotate to the back instead of starving healthy later accounts.
	slices.SortFunc(candidates, func(a, b AccountKey) int {
		ta := lastAttempted[accountAttemptKey(a)]
		tb := lastAttempted[accountAttemptKey(b)]
		if ta.Before(tb) {
			return -1
		}
		if tb.Before(ta) {
			return 1
		}
		if c := cmp.Compare(a.Host, b.Host); c != 0 {
			return c
		}
		return cmp.Compare(a.User, b.User)
	})

	refreshCtx, cancel := context.WithTimeout(ctx, refreshTimeout)
	defer cancel()

	client := opts.HTTPClient
	if client == nil {
		client = NewHTTPClient("")
	}

	var errs []error
	for _, acct := range candidates {
		if err := refreshCtx.Err(); err != nil {
			errs = append(errs, err)
			break
		}

		endpoint, err := EndpointURL(acct.Host, opts.ServerURLOverride)
		if err != nil {
			continue
		}
		if entry, ok := next[acct]; ok && isAccountFresh(entry, endpoint, flagNames, now) {
			continue
		}

		lastAttempted[accountAttemptKey(acct)] = nowFn()
		dirty = true

		rawHost := resolved.RawHostFor(acct)
		lookupCtx, lookupCancel := context.WithTimeout(refreshCtx, tokenLookupTimeout)
		var (
			cred    gh.Credential
			credErr error
		)
		if opts.TokenLookup != nil {
			cred, credErr = opts.TokenLookup(lookupCtx, rawHost, acct.User)
		} else {
			cred, credErr = lookupStoredToken(lookupCtx, opts.Config, lookupEnv, rawHost, acct.Host, acct.User)
		}
		lookupCancel()
		if credErr != nil {
			errs = append(errs, fmt.Errorf("read stored credential for %s/%s: %w", acct.Host, acct.User, credErr))
			continue
		}
		if cred.Token == "" {
			continue
		}

		// Re-read the clock after credential lookup so a token that expired while
		// waiting on the keyring is not sent to the API and falsely cached as a
		// 1-hour auth_rejected entry before a foreground command renews it.
		postLookupNow := nowFn()
		if cred.IsRefreshable() && cred.ExpiresAt != nil && !cred.ExpiresAt.After(postLookupNow) {
			errs = append(errs, fmt.Errorf("stored refreshable credential for %s/%s is expired", acct.Host, acct.User))
			continue
		}

		flags, fetchErr := FetchFlags(refreshCtx, client, endpoint, cred.Token, flagNames)
		fetchedAt := nowFn()
		if fetchErr == nil {
			next[acct] = cachedAccountEntry{
				Host:           acct.Host,
				User:           acct.User,
				Endpoint:       endpoint,
				FetchedAt:      fetchedAt,
				RequestedFlags: slices.Clone(flagNames),
				Status:         AccountStatusOK,
				Flags:          flags,
			}
			dirty = true
			continue
		}
		if errors.Is(fetchErr, ErrAuthRejected) {
			next[acct] = cachedAccountEntry{
				Host:           acct.Host,
				User:           acct.User,
				Endpoint:       endpoint,
				FetchedAt:      fetchedAt,
				RequestedFlags: slices.Clone(flagNames),
				Status:         AccountStatusAuthRejected,
			}
			dirty = true
			continue
		}
		errs = append(errs, sanitizeTokenError(fetchErr, cred.Token))
	}

	if dirty && (len(next) > 0 || len(lastAttempted) > 0 || readErr == nil) {
		if writeErr := writeCache(cacheFile, next, lastAttempted); writeErr != nil {
			errs = append(errs, writeErr)
		}
	}

	return errors.Join(errs...)
}

func verifyDirWritable(dir string) error {
	f, err := os.CreateTemp(dir, ".atomic-probe-*")
	if err != nil {
		return err
	}
	name := f.Name()
	closeErr := f.Close()
	removeErr := os.Remove(name)
	return errors.Join(closeErr, removeErr)
}

func lookupStoredToken(ctx context.Context, cfg gh.Config, lookupEnv func(string) (string, bool), rawHost, normalizedHost, user string) (gh.Credential, error) {
	if err := ctx.Err(); err != nil {
		return gh.Credential{}, err
	}
	type result struct {
		cred gh.Credential
		err  error
	}
	ch := make(chan result, 1)
	go func() {
		cred, err := readStoredCredential(cfg, lookupEnv, rawHost, normalizedHost, user)
		ch <- result{cred: cred, err: err}
	}()
	select {
	case res := <-ch:
		return res.cred, res.err
	case <-ctx.Done():
		return gh.Credential{}, ctx.Err()
	}
}

// readStoredCredential looks up a stored credential without refreshing tokens
// or consulting GH_TOKEN/GITHUB_TOKEN environment variables. It checks per-user
// credentials first, then falls back to legacy host-level keyring or exact
// host-scoped oauth_token entries only when user is the active user for that
// host (never falling back to a top-level global oauth_token).
func readStoredCredential(cfg gh.Config, lookupEnv func(string) (string, bool), rawHost, normalizedHost, user string) (gh.Credential, error) {
	authCfg := cfg.Authentication()
	hostsToTry := []string{rawHost}
	if normalizedHost != "" && normalizedHost != rawHost {
		hostsToTry = append(hostsToTry, normalizedHost)
	}

	var firstErr error
	for _, host := range hostsToTry {
		if host == "" {
			continue
		}
		cred, err := authCfg.TokenForUser(host, user)
		if err == nil && cred.Token != "" {
			return cred, nil
		}
		if firstErr == nil {
			firstErr = err
		}
	}

	// Legacy single-user hosts.yml fallback (no per-user slot): only allowed
	// when user matches the host's active user so secondary accounts never read
	// another user's host-level token.
	globalOpt := cfg.GetOrDefault("", "oauth_token")
	for _, host := range hostsToTry {
		if host == "" {
			continue
		}
		activeUser, err := authCfg.ActiveUser(host)
		if err != nil || strings.TrimSpace(activeUser) != user {
			continue
		}
		if tok, err := authCfg.TokenFromKeyring(host); err == nil && tok != "" {
			return gh.Credential{Source: gh.TokenSourceKeyring, Token: tok}, nil
		}
		if tok, ok := hostScopedOAuthToken(cfg, authCfg, lookupEnv, host, globalOpt); ok {
			return gh.Credential{Source: gh.TokenSourceOAuthToken, Token: tok}, nil
		}
	}

	if firstErr != nil {
		return gh.Credential{}, firstErr
	}
	return gh.Credential{}, fmt.Errorf("no token found for %s", user)
}

// hostScopedOAuthToken returns the host-level oauth_token from hosts.<host>
// without falling back to a top-level global oauth_token or reading env tokens.
func hostScopedOAuthToken(cfg gh.Config, authCfg gh.AuthConfig, lookupEnv func(string) (string, bool), host string, globalOpt interface{ Value() (gh.ConfigEntry, bool) }) (string, bool) {
	hostEntry, ok := cfg.GetOrDefault(host, "oauth_token").Value()
	if !ok || hostEntry.Source != gh.ConfigUserProvided {
		return "", false
	}
	token := strings.TrimSpace(hostEntry.Value)
	if token == "" {
		return "", false
	}
	// GetOrDefault falls back to top-level oauth_token when the host key is absent.
	// If no matching top-level value exists, hostEntry came directly from hosts.<host>.
	globalEntry, hasGlobal := globalOpt.Value()
	if !hasGlobal || globalEntry.Source != gh.ConfigUserProvided || globalEntry.Value != hostEntry.Value {
		return token, true
	}
	// When an identical top-level value also exists and no env token shadows
	// ActiveToken, confirm the host-level key itself is populated (go-gh checks
	// only hosts.<host>.oauth_token and never top-level oauth_token).
	if !HasActiveEnvToken(lookupEnv) {
		cred := authCfg.ActiveToken(host)
		if cred.Source == gh.TokenSourceOAuthToken && strings.TrimSpace(cred.Token) == token {
			return token, true
		}
	}
	return "", false
}

func refreshScope(serverURLOverride string) (string, error) {
	if serverURLOverride == "" {
		return "", nil
	}
	return ValidateServerURL(serverURLOverride)
}

func scopeHash(scope string) string {
	sum := sha256.Sum256([]byte(scope))
	return hex.EncodeToString(sum[:])
}

func newAttemptID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func isAccountFresh(entry cachedAccountEntry, expectedEndpoint string, wantFlags []string, now time.Time) bool {
	if entry.Endpoint != expectedEndpoint {
		return false
	}
	if entry.FetchedAt.IsZero() || entry.FetchedAt.After(now) || now.Sub(entry.FetchedAt) >= CacheTTL {
		return false
	}
	switch entry.Status {
	case AccountStatusAuthRejected:
		return true
	case AccountStatusOK:
		for _, flag := range wantFlags {
			if !slices.Contains(entry.RequestedFlags, flag) {
				return false
			}
		}
		return true
	default:
		return false
	}
}

func readCache(path string) (map[AccountKey]cachedAccountEntry, map[string]time.Time, error) {
	file, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("read feature flag cache: %w", err)
	}
	defer file.Close()

	data, err := readLimited(file, maxCacheSize)
	if err != nil {
		return nil, nil, fmt.Errorf("read feature flag cache: %w", err)
	}

	var doc cacheDocument
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, nil, fmt.Errorf("decode feature flag cache: %w", err)
	}
	if doc.Version != cacheSchemaVersion {
		return nil, nil, fmt.Errorf("unsupported feature flag cache version %d", doc.Version)
	}

	out := make(map[AccountKey]cachedAccountEntry, len(doc.Accounts))
	for _, entry := range doc.Accounts {
		if entry.Host == "" || entry.User == "" || entry.Endpoint == "" {
			return nil, nil, errors.New("feature flag cache entry is missing host, user, or endpoint")
		}
		if entry.FetchedAt.IsZero() {
			return nil, nil, errors.New("feature flag cache entry has an invalid fetch time")
		}
		if entry.Status != AccountStatusOK && entry.Status != AccountStatusAuthRejected {
			return nil, nil, fmt.Errorf("feature flag cache entry has unknown status %q", entry.Status)
		}
		key := AccountKey{Host: entry.Host, User: entry.User}
		if _, dup := out[key]; dup {
			return nil, nil, fmt.Errorf("duplicate feature flag cache entry for %s/%s", entry.Host, entry.User)
		}
		out[key] = entry
	}
	return out, doc.LastAttemptedAt, nil
}

func writeCache(path string, entries map[AccountKey]cachedAccountEntry, lastAttempted map[string]time.Time) error {
	accounts := make([]cachedAccountEntry, 0, len(entries))
	for _, entry := range entries {
		accounts = append(accounts, entry)
	}
	slices.SortFunc(accounts, func(a, b cachedAccountEntry) int {
		if c := cmp.Compare(a.Host, b.Host); c != 0 {
			return c
		}
		return cmp.Compare(a.User, b.User)
	})

	data, err := json.Marshal(cacheDocument{
		Version:         cacheSchemaVersion,
		Accounts:        accounts,
		LastAttemptedAt: lastAttempted,
	})
	if err != nil {
		return fmt.Errorf("encode feature flag cache: %w", err)
	}
	if len(data) > maxCacheSize {
		return fmt.Errorf("feature flag cache exceeds %d byte limit", maxCacheSize)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("create feature flag cache directory: %w", err)
	}
	if err := atomicfile.Write(path, data); err != nil {
		return fmt.Errorf("write feature flag cache: %w", err)
	}
	return nil
}

func readRefreshState(path string, now time.Time) (refreshState, error) {
	file, err := os.Open(path)
	if err != nil {
		return refreshState{}, err
	}
	defer file.Close()

	data, err := readLimited(file, maxRefreshStateSize)
	if err != nil {
		return refreshState{}, fmt.Errorf("read feature flag refresh state: %w", err)
	}

	var state refreshState
	if err := json.Unmarshal(data, &state); err != nil {
		return refreshState{}, fmt.Errorf("decode feature flag refresh state: %w", err)
	}
	if state.ScopeHash == "" || state.AttemptedAt.IsZero() || state.AttemptedAt.After(now) {
		return refreshState{}, errors.New("feature flag refresh state has an invalid timestamp or scope")
	}
	return state, nil
}

func writeRefreshState(path string, state refreshState) error {
	data, err := json.Marshal(state)
	if err != nil {
		return fmt.Errorf("encode feature flag refresh state: %w", err)
	}
	// If JSON escaping expanded LastError past maxRefreshStateSize, trim it so
	// the persisted file never exceeds what readRefreshState accepts.
	for len(data) > maxRefreshStateSize && len(state.LastError) > 0 {
		overflow := len(data) - maxRefreshStateSize
		nextLen := max(len(state.LastError)-max(overflow, 1), 0)
		state.LastError = truncateUTF8(state.LastError, nextLen)
		data, err = json.Marshal(state)
		if err != nil {
			return fmt.Errorf("encode feature flag refresh state: %w", err)
		}
	}
	if len(data) > maxRefreshStateSize {
		return fmt.Errorf("feature flag refresh state exceeds %d byte limit", maxRefreshStateSize)
	}
	if err := atomicfile.Write(path, data); err != nil {
		return fmt.Errorf("write feature flag refresh state: %w", err)
	}
	return nil
}

func truncateUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	// Back up past any UTF-8 continuation bytes so we never split a rune.
	for maxBytes > 0 && (s[maxBytes]&0xc0) == 0x80 {
		maxBytes--
	}
	return s[:maxBytes]
}
