package config

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	"github.com/cli/cli/v2/internal/debug"
	"github.com/cli/cli/v2/internal/flock"
	"github.com/cli/cli/v2/internal/gh"
	"github.com/cli/cli/v2/internal/keyring"
	ghConfig "github.com/cli/go-gh/v2/pkg/config"
)

// refreshableTokenKey is the config and keyring field that holds a refreshable
// credential record, kept separate from the non-expiring oauth_token so that neither
// old readers nor go-gh mistake the record for a bare token string.
const refreshableTokenKey = "refreshable_oauth_token"

// errRefreshableNotFound reports that no refreshable credential exists for the
// requested slot. It is distinct from other errors so callers can fall back to
// non-expiring credentials without masking real read failures.
var errRefreshableNotFound = errors.New("no refreshable credentials found")

// timeNow returns the current time. It is a package-level indirection so tests can pin the clock when exercising
// expiry-based refresh decisions.
var timeNow = time.Now

// keyringDelete removes a keyring secret during the login purges and the removal of a rejected credential. It is a
// package-level indirection so tests can simulate a delete that silently leaves the secret in place, which the keyring
// mock cannot express.
var keyringDelete = keyring.Delete

// keyringSet stores a refreshable credential, or the probe of checkCredentialStorageWritable, in the keyring. It is a
// package-level indirection so tests can simulate a keyring that can be read but not written, which the keyring mock
// cannot express.
var keyringSet = keyring.Set

// writeCheckKeyringService and writeCheckKeyringUser name the keyring entry checkCredentialStorageWritable writes.
// The service is not of the "gh:<hostname>" form, so it cannot collide with a stored credential.
const (
	writeCheckKeyringService = "gh:_write_check"
	writeCheckKeyringUser    = "gh"
)

// refreshLockFile names the cross-process lock, in the state directory, that serializes credential-store
// read-modify-writes so they cannot race a token refresh. The name is refresh-centric because protecting the
// single-use rotating refresh token from concurrent spending is why the lock exists, but any credential mutation that
// must not race a refresh acquires it. See withFreshConfigForRefresh for the operations that take it. It lives in the
// state directory rather than the config directory because the config directory can be read-only (for example under
// nix home-manager), and a lock file is transient runtime state.
const refreshLockFile = "refresh.lock"

// refreshLockTimeout bounds how long withFreshConfigForRefresh waits for the cross-process lock before giving up and
// proceeding without it. It is long enough to outlast a normal concurrent refresh yet short enough that a stuck or
// unsupported lock cannot wedge gh indefinitely.
const refreshLockTimeout = 60 * time.Second

// flockRefreshLock acquires the cross-process refresh lock with flock, creating the lock file's directory first. It is
// the production implementation used when AuthConfig.acquireRefreshLock is nil. Creating the directory here, behind the
// seam, keeps every filesystem effect of locking out of tests that stub the seam.
func flockRefreshLock(ctx context.Context, path string) (unlock func(), err error) {
	if err := os.MkdirAll(filepath.Dir(path), 0771); err != nil {
		return nil, err
	}
	_, unlock, err = flock.Lock(ctx, path)
	return unlock, err
}

// isRefreshLockInaccessible reports whether err, returned while acquiring the refresh lock, shows that the lock file
// or its directory cannot be created or opened because the filesystem denies the write. That is the case when gh runs
// in a sandbox that makes its state directory read-only, which also prevents persisting a refreshed credential.
//
// Only *fs.PathError values qualify, which is what directory creation and opening the lock file return. Errors from
// the locking syscall itself (for example a filesystem without advisory locking) and lock contention timeouts are
// bare errors, so they are deliberately not classified as inaccessible.
func isRefreshLockInaccessible(err error) bool {
	var pathErr *fs.PathError
	if !errors.As(err, &pathErr) {
		return false
	}
	return errors.Is(pathErr.Err, fs.ErrPermission) || errors.Is(pathErr.Err, syscall.EROFS)
}

// withFreshConfigForRefresh runs fn, a credential-store read-modify-write (a token refresh, or a logout that must not
// race one), while holding both an in-process mutex and a cross-process advisory lock, and reloads the configuration
// from disk before running fn so it observes any credential another process persisted. The mutex serializes goroutines
// sharing this AuthConfig; the file lock serializes separate gh processes. Together they prevent concurrent refreshes
// from each spending a rotating refresh token based on stale state, and ensure logout cannot be overwritten by a
// refresh that finishes after it. fn runs with both locks held and should perform the credential read and write as one
// unit.
//
// The file lock is best effort: fn still runs so a filesystem limitation never blocks the user. This tolerates both
// being unable to create the state directory that holds the lock file (for example a read-only mount) and being
// unable to acquire the lock itself (a filesystem without advisory locking, or another process holding it past
// refreshLockTimeout). fn receives lockErr, the error from acquiring the cross-process lock, which is nil when the lock
// is held. fn can use it to skip destructive cleanup that is only safe when peers are serialized, or to skip work that
// cannot succeed when the lock file is inaccessible; see refreshCredentialForUser for both.
//
// The reload refreshes the shared configuration in place, so any config changes not yet written to disk are discarded.
// That is acceptable on the refresh path because mutations are persisted as they happen.
func (c *AuthConfig) withFreshConfigForRefresh(fn func(lockErr error) error) error {
	return c.withRefreshLock(func(lockErr error) error {
		if err := c.reload(); err != nil {
			return fmt.Errorf("could not reload configuration: %w", err)
		}
		return fn(lockErr)
	})
}

// withRefreshLock runs fn while holding the locks described in withFreshConfigForRefresh, without reloading the
// configuration. refreshCredentialForUser uses it so it can log the start of an attempt before reloading.
func (c *AuthConfig) withRefreshLock(fn func(lockErr error) error) error {
	c.refreshMu.Lock()
	defer c.refreshMu.Unlock()

	// Best-effort cross-process lock; see the godoc. We proceed without it rather than fail the caller when the state
	// directory cannot be created or the lock cannot be acquired. lockErr then lets fn decide what is unsafe or futile
	// without serialized peers. The residual risk without the lock is two processes refreshing at once and spending a
	// rotating token twice.
	unlock := func() {}
	ctx, cancel := context.WithTimeout(context.Background(), refreshLockTimeout)
	defer cancel()

	acquire := c.acquireRefreshLock
	if acquire == nil {
		acquire = flockRefreshLock
	}

	// Put the lock in the state directory, not the config directory. The config directory can be read-only: under nix
	// home-manager and similar setups, managed config files are symlinked into the immutable nix store, so creating a
	// lock file there always fails. The state directory is XDG's location for writable runtime state, home-manager
	// leaves it writable, and gh already writes state there (state.yml, telemetry), so it is the safer bet.
	u, lockErr := acquire(ctx, filepath.Join(ghConfig.StateDir(), refreshLockFile))
	if lockErr == nil {
		unlock = u
	}
	defer unlock()

	return fn(lockErr)
}

// reload re-reads the config from disk into the shared config, using the reloadConfig seam when set and the real
// ghConfig.Reload otherwise. The production fallback passes fallbackConfig so a config file deleted between reads is
// restored to gh's defaults, matching NewConfig.
func (c *AuthConfig) reload() error {
	if c.reloadConfig != nil {
		return c.reloadConfig()
	}
	return ghConfig.Reload(fallbackConfig())
}

// LoginRefreshable stores a refreshable credential for the user, sets the git protocol, and activates the user. It
// mirrors Login: secure storage is preferred and the insecure configuration is used as a fallback, reported via the
// returned bool. Any non-expiring credential for the user is removed so it cannot outrank the refreshable record. It
// runs under the cross-process refresh lock and reloads the configuration first, so it cannot interleave with a
// concurrent configuration read-modify-write in another gh process.
func (c *AuthConfig) LoginRefreshable(hostname, username string, credential gh.Credential, gitProtocol string, secureStorage bool) (bool, error) {
	var insecureStorageUsed bool
	err := c.withFreshConfigForRefresh(func(lockErr error) error {
		var err error
		insecureStorageUsed, err = c.loginRefreshable(hostname, username, credential, gitProtocol, secureStorage)
		return err
	})
	return insecureStorageUsed, err
}

func (c *AuthConfig) loginRefreshable(hostname, username string, credential gh.Credential, gitProtocol string, secureStorage bool) (bool, error) {
	if hostname == "" || username == "" {
		return false, errors.New("hostname and username are required")
	}
	if err := validateRefreshableCredential(credential); err != nil {
		return false, err
	}

	insecureStorageUsed := false
	var setErr error
	if secureStorage {
		setErr = c.setRefreshableInKeyring(hostname, username, credential)
		if setErr == nil {
			_ = c.cfg.Remove(refreshablePath(hostname, username))
		}
	}
	if !secureStorage || setErr != nil {
		c.setRefreshableInConfig(hostname, username, credential)
		_ = keyring.Delete(refreshableServiceName(hostname), username)
		insecureStorageUsed = true
	}

	// Remove any non-expiring credential for this user so a stale token cannot be resolved in preference to the
	// refreshable record. Verify the removal: the ordinary keyring is now resolved before the refreshable credential,
	// so a silently failed delete would let a stale token outrank this login.
	if err := c.purgeNonExpiringForRefreshableLogin(hostname, username); err != nil {
		return insecureStorageUsed, err
	}

	return insecureStorageUsed, c.completeLogin(hostname, username, gitProtocol)
}

// purgeRefreshableForLogin removes any refreshable credential for the user during a non-refreshable login so the two
// credential forms cannot coexist. A surviving refreshable record outranks the freshly stored token during
// activation, so a removal that silently failed would let login report success while the old credential stays active.
//
// Rather than infer success from the delete error (which an OS keyring reports inconsistently), it verifies the
// post-condition by re-reading. Surfacing must not break environments without a working keyring, where a delete
// reports the keyring is unavailable even though nothing is stored: an unavailable keyring resolves to
// errRefreshableNotFound here, so the check stays silent exactly where a delete error would be spurious. Only a record
// that genuinely survives removal resolves without error and is surfaced.
func (c *AuthConfig) purgeRefreshableForLogin(hostname, username string) error {
	// Best-effort removal in both stores, matching loginRefreshable's symmetric cleanup.
	_ = c.cfg.Remove(refreshablePath(hostname, username))
	_ = keyringDelete(refreshableServiceName(hostname), username)

	if _, _, err := c.refreshableForUser(hostname, username); err == nil {
		return errors.New("could not remove the existing refreshable credential, which would shadow this login")
	}
	return nil
}

// purgeNonExpiringForRefreshableLogin removes any non-expiring credential for the user during a refreshable login so
// the two credential forms cannot coexist. The ordinary keyring is now resolved before the refreshable credential, so
// a surviving non-expiring token would outrank the freshly stored refreshable one; a removal that silently failed
// would let login report success while the stale token keeps winning.
//
// Like purgeRefreshableForLogin, it verifies the post-condition by re-reading rather than trusting the delete error,
// which an OS keyring reports inconsistently. An unavailable keyring makes the read fail too, which reads here as "not
// present", so the check stays silent exactly where a delete error would be spurious. Only a token that genuinely
// survives removal is surfaced.
func (c *AuthConfig) purgeNonExpiringForRefreshableLogin(hostname, username string) error {
	// Best-effort removal in both stores, matching login's symmetric cleanup.
	_ = c.cfg.Remove([]string{hostsKey, hostname, usersKey, username, oauthTokenKey})
	_ = keyringDelete(keyringServiceName(hostname), username)

	if _, err := keyring.Get(keyringServiceName(hostname), username); err == nil {
		return errors.New("could not remove the existing non-expiring credential, which would shadow this login")
	}
	if _, err := c.cfg.Get([]string{hostsKey, hostname, usersKey, username, oauthTokenKey}); err == nil {
		return errors.New("could not remove the existing non-expiring credential, which would shadow this login")
	}
	return nil
}

// refreshableForUser returns the refreshable credential stored for the user along with whether it came from secure
// storage. It prefers the secure keyring and falls back to the insecure configuration record, returning
// errRefreshableNotFound when neither exists.
func (c *AuthConfig) refreshableForUser(hostname, username string) (gh.Credential, bool, error) {
	// Consult the secure keyring first, matching TokenForUser. The two storage forms are mutually exclusive, so this
	// never changes which credential is returned in practice, but keeping the precedence identical avoids confusing
	// bugs if a misconfiguration ever left records in both places. Preferring the keyring also means the refresh
	// tokens survive a corrupted or tampered config file.
	credential, err := refreshableFromKeyring(hostname, username)
	if err == nil {
		return credential, true, nil
	}
	if !errors.Is(err, errRefreshableNotFound) {
		return gh.Credential{}, true, err
	}

	// The keyring holds no record, so fall back to the insecure configuration.
	path := refreshablePath(hostname, username)
	if _, err := c.cfg.Get(path); err != nil {
		// A missing config file yields an empty config, so c.cfg.Get returns a KeyNotFoundError rather than a real
		// read failure. Treat that as "no record anywhere" and report it as not found.
		if isKeyNotFound(err) {
			return gh.Credential{}, false, errRefreshableNotFound
		}
		return gh.Credential{}, false, err
	}
	credential, err = c.refreshableFromConfig(path)
	return credential, false, err
}

func (c *AuthConfig) refreshableFromConfig(path []string) (gh.Credential, error) {
	var record refreshableTokenRecord
	var err error
	if record.AccessToken, err = c.cfg.Get(append(path, "access_token")); err != nil {
		return gh.Credential{}, err
	}
	if record.RefreshToken, err = c.cfg.Get(append(path, "refresh_token")); err != nil {
		return gh.Credential{}, err
	}
	if record.ExpiresIn, err = c.optionalSeconds(append(path, "expires_in")); err != nil {
		return gh.Credential{}, err
	}
	if record.ExpiresAt, err = c.optionalTimestamp(append(path, "expires_at")); err != nil {
		return gh.Credential{}, err
	}
	if record.RefreshTokenExpiresIn, err = c.optionalSeconds(append(path, "refresh_token_expires_in")); err != nil {
		return gh.Credential{}, err
	}
	if record.RefreshTokenExpiresAt, err = c.optionalTimestamp(append(path, "refresh_token_expires_at")); err != nil {
		return gh.Credential{}, err
	}
	credential := record.credential(gh.TokenSourceRefreshableOAuthToken)
	return credential, validateRefreshableCredential(credential)
}

// optionalSeconds reads a raw lifetime in seconds (an ExpiresIn field) from config, returning 0 when the key is absent
// so a credential without the value is still valid.
func (c *AuthConfig) optionalSeconds(path []string) (int, error) {
	value, err := c.cfg.Get(path)
	if isKeyNotFound(err) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	seconds, err := strconv.Atoi(value)
	if err != nil {
		return 0, errors.New("invalid refreshable credential expiration seconds")
	}
	return seconds, nil
}

func (c *AuthConfig) optionalTimestamp(path []string) (*time.Time, error) {
	value, err := c.cfg.Get(path)
	if isKeyNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	timestamp, err := time.Parse(time.RFC3339Nano, value)
	if err != nil {
		return nil, errors.New("invalid refreshable credential expiration timestamp")
	}
	return &timestamp, nil
}

func refreshableFromKeyring(hostname, username string) (gh.Credential, error) {
	data, err := keyring.Get(refreshableServiceName(hostname), username)
	if err != nil {
		// A missing record and an unavailable keyring are both reported as not found
		// so resolution can fall back to a non-expiring credential, matching how non-expiring
		// keyring reads are treated during activation.
		return gh.Credential{}, errRefreshableNotFound
	}
	var record refreshableTokenRecord
	if err := json.Unmarshal([]byte(data), &record); err != nil {
		return gh.Credential{}, errors.New("invalid refreshable keyring credentials")
	}
	credential := record.credential(gh.TokenSourceKeyring)
	return credential, validateRefreshableCredential(credential)
}

func (c *AuthConfig) setRefreshableInKeyring(hostname, username string, credential gh.Credential) error {
	data, err := json.Marshal(normalizeToUTC(recordFromCredential(credential)))
	if err != nil {
		return errors.New("could not encode refreshable credentials")
	}
	return keyringSet(refreshableServiceName(hostname), username, string(data))
}

func (c *AuthConfig) setRefreshableInConfig(hostname, username string, credential gh.Credential) {
	path := refreshablePath(hostname, username)
	// Clear the mapping first so an omitted field does not retain a stale value.
	_ = c.cfg.Remove(path)
	record := normalizeToUTC(recordFromCredential(credential))
	c.cfg.Set(append(path, "access_token"), record.AccessToken)
	c.cfg.Set(append(path, "refresh_token"), record.RefreshToken)
	if record.ExpiresIn != 0 {
		c.cfg.Set(append(path, "expires_in"), strconv.Itoa(record.ExpiresIn))
	}
	if record.ExpiresAt != nil {
		c.cfg.Set(append(path, "expires_at"), record.ExpiresAt.Format(time.RFC3339Nano))
	}
	if record.RefreshTokenExpiresIn != 0 {
		c.cfg.Set(append(path, "refresh_token_expires_in"), strconv.Itoa(record.RefreshTokenExpiresIn))
	}
	if record.RefreshTokenExpiresAt != nil {
		c.cfg.Set(append(path, "refresh_token_expires_at"), record.RefreshTokenExpiresAt.Format(time.RFC3339Nano))
	}
}

// refreshExpiryLeeway is how far ahead of an access token's expiry gh proactively refreshes it, so a token
// on the verge of expiring is renewed before it can fail an in-flight request.
const refreshExpiryLeeway = 10 * time.Minute

// lockTimeoutRefreshLeeway is how close to expiry an access token must be for gh to refresh it after timing out on the
// refresh lock. A lock held that long most likely belongs to a process stuck in its own exchange of the same refresh
// token, so a token that is still valid for longer is used as is rather than spending the refresh token a second time.
// A token closer to expiry is still refreshed, so gh keeps working when the lock holder never finishes.
const lockTimeoutRefreshLeeway = 2 * time.Minute

// accessTokenNeedsRefresh reports whether the credential's access token has expired or falls within refreshExpiryLeeway
// of expiring as of now. A credential with no recorded expiry is treated as needing a refresh, since gh cannot prove
// the token is still valid. A debug lifetime override is anchored at the token's original issuance.
func accessTokenNeedsRefresh(credential gh.Credential, now time.Time) bool {
	return accessTokenExpiresWithin(credential, now, refreshExpiryLeeway)
}

// accessTokenExpiresWithin reports whether the credential's access token has expired or expires within leeway of now,
// following the rules of accessTokenNeedsRefresh.
func accessTokenExpiresWithin(credential gh.Credential, now time.Time, leeway time.Duration) bool {
	if credential.ExpiresAt == nil {
		return true
	}
	expiresAt := *credential.ExpiresAt
	if lifetime, ok := debug.Config().AccessTokenExpiresIn.Value(); ok {
		issuedAt := credential.ExpiresAt.Add(-time.Duration(credential.ExpiresIn) * time.Second)
		expiresAt = issuedAt.Add(lifetime)
	}
	return !now.Add(leeway).Before(expiresAt)
}

// simulateRefreshTokenExpired simulates refresh token expiry when a debug lifetime override is set.
// The override is anchored at issuance, computed from the stored expiry and lifetime.
// Without an override it always returns false; real expiry is detected from the server's rejection.
func simulateRefreshTokenExpired(credential gh.Credential, now time.Time) bool {
	if lifetime, ok := debug.Config().RefreshTokenExpiresIn.Value(); ok && credential.RefreshTokenExpiresAt != nil {
		issuedAt := credential.RefreshTokenExpiresAt.Add(-time.Duration(credential.RefreshTokenExpiresIn) * time.Second)
		expiresAt := issuedAt.Add(lifetime)
		return !now.Before(expiresAt)
	}
	return false
}

// credentialFromRefreshable projects a renewed RefreshableCredential onto the universal gh.Credential shape, tagging it
// with the given source. Timestamps are cloned so the result never aliases the input's *time.Time values.
func credentialFromRefreshable(renewed gh.RefreshableCredential, source string) gh.Credential {
	return gh.Credential{
		Source:                source,
		Token:                 renewed.AccessToken,
		RefreshToken:          renewed.RefreshToken,
		ExpiresIn:             renewed.ExpiresIn,
		RefreshTokenExpiresIn: renewed.RefreshTokenExpiresIn,
		ExpiresAt:             cloneTime(renewed.ExpiresAt),
		RefreshTokenExpiresAt: cloneTime(renewed.RefreshTokenExpiresAt),
	}
}

// refreshCredentialForUser renews the given refreshable credential when its access token is expiring and persists the
// renewal to the same storage the credential already lives in. The caller supplies the already-resolved credential. It
// returns the credential to use and the outcome: RefreshStatusUnnecessary when the token is still valid, another
// process replaced the stored credential (see credentialRotatedByPeer), or the refresh lock timed out while the token
// remains valid beyond lockTimeoutRefreshLeeway, RefreshStatusInapplicable when no refresher is
// configured, RefreshStatusExpired when the server rejected the refresh token and no replacement was stored (in which
// case the user's stored credential is removed so re-authentication is required) or when the renewed credential could
// not be stored (in which case the error also wraps gh.ErrRefreshedCredentialNotStored), RefreshStatusFailed
// when the exchange fails for a transient reason, RefreshStatusSkipped when the refresh lock file is
// inaccessible (see isRefreshLockInaccessible) or the credential cannot be stored, and RefreshStatusDone when a renewed
// credential was stored. The re-read, token exchange, and write run as one unit under the cross-process refresh lock so
// concurrent gh processes cannot each spend the rotating refresh token.
func (c *AuthConfig) refreshCredentialForUser(hostname, username string, credential gh.Credential) (gh.Credential, gh.RefreshStatus, error) {
	if !accessTokenNeedsRefresh(credential, timeNow()) {
		return credential, gh.RefreshStatusUnnecessary, nil
	}
	if c.refresher == nil {
		return credential, gh.RefreshStatusInapplicable, nil
	}

	result := credential
	status := gh.RefreshStatusFailed

	attempt := refreshAttempt{
		outcome:      refreshOutcomeIncomplete,
		lock:         refreshLockStateUnknown,
		storage:      refreshStorageUnknown,
		storageError: refreshStorageErrorNone,
	}
	releaseSignals := func() {}
	defer func() { releaseSignals() }()
	defer func() { c.recordRefreshAttempt(hostname, attempt) }()
	started := time.Now()

	err := c.withRefreshLock(func(lockErr error) (err error) {
		attempt.lockWait = time.Since(started)
		attempt.lock = refreshLockState(lockErr)
		lockHeld := lockErr == nil
		c.startRefreshLog(credential.ExpiresAt, lockErr, attempt.lockWait)
		defer func() { c.endRefreshLog(attempt, err) }()
		// Reload only after logging the start, so a failed reload still leaves a complete attempt in the log.
		if err = c.reload(); err != nil {
			attempt.outcome = refreshOutcomeReloadFailed
			err = fmt.Errorf("could not reload configuration: %w", err)
			c.warnRefreshFailed(hostname, username, err)
			return err
		}
		// Re-read under the lock: another gh process may have refreshed the credential while we waited for it.
		current, secure, err := c.refreshableForUser(hostname, username)
		if err != nil {
			attempt.outcome = refreshOutcomeReadFailed
			// A missing credential means it was removed in the meantime, for example after a rejected refresh token,
			// and whatever removed it is responsible for telling the user. An unavailable keyring also reads as
			// missing, but it would have hidden the credential from the caller too, so it rarely gets this far.
			if !errors.Is(err, errRefreshableNotFound) {
				c.addWarning(fmt.Sprintf(
					"Could not read the stored token of account %s on %s to refresh it: %v. "+
						"The token has expired or is about to expire, so requests may fail. "+
						"If this persists, run `gh auth login -h %s` to sign in again.",
					username, hostname, err, hostname))
			}
			return err
		}
		attempt.storage = refreshStorageType(secure)
		if !accessTokenNeedsRefresh(current, timeNow()) {
			attempt.outcome = refreshOutcomeAlreadyFresh
			result = current
			status = gh.RefreshStatusUnnecessary
			return nil
		}
		// A lock held past refreshLockTimeout most likely belongs to a process stuck in its own exchange of this refresh
		// token. Spending it again could only race that process, so keep presenting a token that is still valid for a
		// while. See lockTimeoutRefreshLeeway.
		if errors.Is(lockErr, flock.ErrTimeout) && !accessTokenExpiresWithin(current, timeNow(), lockTimeoutRefreshLeeway) {
			attempt.outcome = refreshOutcomeLockTimeoutSkipped
			result = current
			status = gh.RefreshStatusUnnecessary
			return nil
		}
		// A lock file we are not allowed to create means the state directory is not writable, as in a sandbox that
		// mounts it read-only. The refreshed credential could then most likely not be persisted either, yet the
		// server would already have rotated the refresh token, leaving the stored credential unusable. So do not
		// attempt the exchange and keep presenting the current access token. Even if it looks expired, the server
		// may still accept it (for example under clock skew), so let the server decide.
		if isRefreshLockInaccessible(lockErr) {
			attempt.outcome = refreshOutcomeSkipped
			result = current
			status = gh.RefreshStatusSkipped
			c.addWarning(fmt.Sprintf(
				"Skipped refreshing the token of account %s on %s because gh's state directory (%s) is not writable. "+
					"The token has expired or is about to expire. To fix this, grant gh write access to that directory. "+
					"If gh is running in a sandbox, you may need to run `gh auth status` outside of it.",
				username, hostname, ghConfig.StateDir()))
			return fmt.Errorf("skipped token refresh because the state directory is not writable: %w", lockErr)
		}
		if simulateRefreshTokenExpired(current, timeNow()) {
			// Simulate server rejection under the debug override, mirroring the ErrRefreshTokenInvalid
			// handling below, including gating destructive cleanup on lockHeld.
			result = gh.Credential{}
			status = gh.RefreshStatusExpired
			attempt.outcome = refreshOutcomeRejectedKept
			if lockHeld {
				c.removeRejectedCredential(hostname, username, secure, &attempt)
			} else {
				c.warnRejectedKept(hostname, username)
			}
			return gh.ErrRefreshTokenInvalid
		}
		// Check that a credential can be stored before spending the refresh token. The server rotates the refresh token
		// on exchange, so a renewed credential that cannot be stored leaves the stored one unusable. Storage that refuses
		// a write, such as a keyring a sandbox denies access to, would most likely refuse the renewed credential too, so
		// keep presenting the current access token instead, for the same reasons as the inaccessible lock above.
		preflightStarted := time.Now()
		err = checkCredentialStorageWritable(secure)
		attempt.preflight = time.Since(preflightStarted)
		c.appendRefreshLog(refreshLogEntry{
			Event:    refreshLogEventPreflight,
			Duration: refreshLogMillis(attempt.preflight),
			Error:    refreshLogError(err),
		})
		if err != nil {
			attempt.outcome = refreshOutcomeStorageUnwritable
			attempt.storageError = refreshStorageErrorKind(err)
			result = current
			status = gh.RefreshStatusSkipped
			storageKind := "plaintext"
			if secure {
				storageKind = "keyring"
			}
			c.addWarning(fmt.Sprintf(
				"Skipped refreshing the token of account %s on %s because gh could not store credentials (%s): %v. "+
					"The token has expired or is about to expire. If gh is running in a sandbox, it may not be allowed "+
					"to write to the system keyring or gh's configuration directory; run the command outside of it.",
				username, hostname, storageKind, err))
			return fmt.Errorf("skipped token refresh because the credential could not be stored: %w", err)
		}
		// From here on the refresh token may be spent, so a renewed credential must be stored before gh exits. Waiting
		// for the lock stays interruptible, since nothing is lost by exiting then.
		releaseSignals = ignoreTerminationSignals(c.errOut)
		c.appendRefreshLog(refreshLogEntry{Event: refreshLogEventExchangeStart})
		exchangeStarted := time.Now()
		renewed, err := c.refresher.Refresh(current.RefreshToken, hostname)
		attempt.exchange = time.Since(exchangeStarted)
		// Round(0) strips the monotonic reading, so this difference follows the wall clock.
		attempt.exchangeWall = time.Now().Round(0).Sub(exchangeStarted.Round(0))
		c.appendRefreshLog(refreshLogEntry{
			Event:        refreshLogEventExchange,
			Duration:     refreshLogMillis(attempt.exchange),
			WallDuration: refreshLogMillis(attempt.exchangeWall),
			Error:        refreshLogError(err),
		})
		if err != nil {
			result = current
			// A refresh token the server rejects can never succeed on retry, so classify it distinctly from a
			// transient failure to let callers advise re-authentication instead of a pointless retry.
			if !errors.Is(err, gh.ErrRefreshTokenInvalid) {
				attempt.outcome = refreshOutcomeExchangeFailed
				// Some causes need action from the user, such as an unverified primary email address, which the server
				// reports in the error message.
				c.warnRefreshFailed(hostname, username, err)
				return err
			}

			// A rejection does not prove the stored credential is dead. Another gh process may have spent the same
			// refresh token moments earlier and stored its replacement, even though we held the lock: processes that
			// resolve different state directories (for example, a different XDG_STATE_HOME or HOME) take different
			// lock files while sharing the same keyring or hosts.yml. Re-read the store before giving up, and adopt
			// a credential whose refresh token differs from the rejected one instead of deleting it. Its access token
			// was just issued, so it is used as is, and the server decides whether it is still valid.
			recheckStarted := time.Now()
			rotated, ok := c.credentialRotatedByPeer(hostname, username, current.RefreshToken)
			attempt.recheck = time.Since(recheckStarted)
			if ok {
				attempt.outcome = refreshOutcomeRejectedAdopted
				result = rotated
				status = gh.RefreshStatusUnnecessary
				return nil
			}

			status = gh.RefreshStatusExpired
			// The credential is now useless: we only reach a refresh because the access token is expiring or
			// already expired, and the refresh token that could renew it has just been rejected, so no future
			// call can revive it. Remove this user's stored credential so subsequent *WithRefresh callers
			// resolve no refresh token and stop re-sending a request the server will always reject, which could
			// otherwise hammer the token endpoint on every gh invocation.
			//
			// We deliberately wipe only this user's records and leave the active-user pointer and the rest of
			// the host configuration alone, rather than reusing Logout. On a multi-user host Logout would
			// silently switch the active account to a different user as a side effect of a token refresh, so a
			// subsequent request would be sent as someone else entirely. That is a surprising and potentially
			// dangerous behaviour. Leaving a dangling active user with no token is a deliberately broken state:
			// gh treats it as unauthenticated and the user must run 'gh auth login' again before using gh.
			//
			// The removal only runs when the cross-process lock was held. Without the lock a rejection is
			// ambiguous: a peer may have already spent this same single-use refresh token and be about to
			// persist the replacement. Deleting here could race that peer and discard its valid credential,
			// forcing a needless re-authentication. When the lock is unavailable we therefore leave storage
			// untouched and let the peer's write stand, while still reporting the rejection so the caller can
			// advise re-authentication. Removal is best effort even when attempted: a failure does not change
			// the reported status, and we return an empty credential because the stored one is being discarded. A
			// failed removal is still surfaced as a warning, since the stale credential would keep being presented.
			result = gh.Credential{}
			attempt.outcome = refreshOutcomeRejectedKept
			if lockHeld {
				c.removeRejectedCredential(hostname, username, secure, &attempt)
			} else {
				c.warnRejectedKept(hostname, username)
			}
			return err
		}
		newCredential := credentialFromRefreshable(renewed, current.Source)
		if err := validateRefreshableCredential(newCredential); err != nil {
			attempt.outcome = refreshOutcomeInvalidResponse
			result = current
			err = fmt.Errorf("the server returned an invalid credential: %w", err)
			c.warnRefreshFailed(hostname, username, err)
			return err
		}
		c.appendRefreshLog(refreshLogEntry{Event: refreshLogEventPersistStart})
		persistStarted := time.Now()
		err = c.persistRefreshedCredential(hostname, username, newCredential, secure)
		attempt.persist = time.Since(persistStarted)
		c.appendRefreshLog(refreshLogEntry{
			Event:    refreshLogEventPersist,
			Duration: refreshLogMillis(attempt.persist),
			Error:    refreshLogError(err),
		})
		if err != nil {
			attempt.outcome = refreshOutcomePersistFailed
			attempt.storageError = refreshStorageErrorKind(err)
			// This is a dead end: the server rotated the refresh token, so the stored credential can no longer be
			// refreshed, and its access token stops working too. Report it like a rejected refresh token so callers
			// advise re-authentication instead of presenting a credential that is bound to fail. The renewed
			// credential is not returned either, since nothing could refresh it once it expires.
			//
			// The renewed credential is also dropped from memory, where an insecure write may have already put it
			// before writing the file failed, so later calls in this process do not pick up a credential that was
			// never stored. Storage itself is left untouched, since a write that reported failure may have
			// succeeded after all, for example a keyring write that timed out, and removing the stored credential
			// could then discard a usable one.
			_ = c.cfg.Remove(refreshablePath(hostname, username))
			result = gh.Credential{}
			status = gh.RefreshStatusExpired
			c.addWarning(fmt.Sprintf(
				"Refreshed the token of account %s on %s but could not store it: %v. "+
					"The stored token can no longer be refreshed, so run `gh auth login -h %s` to sign in again. "+
					"If gh is running in a sandbox, it may not be allowed to write to the system keyring or gh's "+
					"configuration directory; run the command outside of it.",
				username, hostname, err, hostname))
			return fmt.Errorf("%w: %w: %w", gh.ErrRefreshTokenInvalid, gh.ErrRefreshedCredentialNotStored, err)
		}
		attempt.outcome = refreshOutcomeDone
		result = newCredential
		status = gh.RefreshStatusDone
		return nil
	})
	return result, status, err
}

// warnRefreshFailed warns that refreshing the expiring token failed with err and the current token is used as is.
// Callers of the refreshing token methods drop the returned error, so without it the user would only see the generic
// HTTP 401 the stale token eventually earns.
func (c *AuthConfig) warnRefreshFailed(hostname, username string, err error) {
	c.addWarning(fmt.Sprintf(
		"Could not refresh the token of account %s on %s: %v. "+
			"The token has expired or is about to expire, so requests may fail until a refresh succeeds.",
		username, hostname, err))
}

// refreshRejectionRecheckDelays are the pauses before each re-read in credentialRotatedByPeer. The first re-read is
// immediate; the later ones give a peer that spent the same refresh token moments earlier time to finish storing its
// replacement, since a keyring write takes tens of milliseconds and can occasionally take much longer.
var refreshRejectionRecheckDelays = []time.Duration{0, 250 * time.Millisecond, 750 * time.Millisecond}

// credentialRotatedByPeer re-reads the user's stored refreshable credential after the server rejected
// rejectedRefreshToken, and returns it when its refresh token differs, which means another process (or a new login)
// replaced the credential. Each attempt reloads the configuration from disk first, so a replacement written to
// hosts.yml by another process is observed, not just one written to the keyring. It must run under
// withFreshConfigForRefresh, whose in-place reload contract it relies on.
func (c *AuthConfig) credentialRotatedByPeer(hostname, username, rejectedRefreshToken string) (gh.Credential, bool) {
	sleep := c.sleep
	if sleep == nil {
		sleep = time.Sleep
	}
	for _, delay := range refreshRejectionRecheckDelays {
		sleep(delay)
		// A failed reload still leaves the keyring readable, so carry on with the in-memory configuration.
		_ = c.reload()
		stored, _, err := c.refreshableForUser(hostname, username)
		if err == nil && stored.RefreshToken != rejectedRefreshToken {
			return stored, true
		}
	}
	return gh.Credential{}, false
}

// warnRejectedKept warns that the server rejected the refresh token while gh did not hold the refresh lock, so the
// stored credential was kept and the caller receives no token. Without the lock the rejection may only mean that a peer
// spent the same refresh token first, so the advice to sign in again is conditional.
func (c *AuthConfig) warnRejectedKept(hostname, username string) {
	c.addWarning(fmt.Sprintf(
		"The refresh token of account %s on %s was rejected, so gh could not authenticate as that account. gh kept the "+
			"stored credential because another gh process may have renewed it at the same time. "+
			"If this persists, run `gh auth login -h %s` to sign in again.",
		username, hostname, hostname))
}

// removeRejectedCredential removes the user's stored credential after the server rejected its refresh token, and
// records the outcome on attempt. secure tells whether the credential was read from the keyring.
//
// It deliberately returns no error. The removal is cleanup on a path that has already failed: the refresh reports the
// rejection either way, and the user has to sign in again whether or not the removal succeeds, so a removal error must
// not replace the rejection the caller acts on. Callers of the refreshing token methods also drop returned errors, so
// the error would never reach the user anyway. Instead, the outcome is recorded in telemetry and surfaced as a warning
// either way. After a successful removal, the next request goes out unauthenticated and may fail in a way that does not
// point at the lost credential. After a failed removal, the rejected credential keeps being presented without the user
// knowing why.
func (c *AuthConfig) removeRejectedCredential(hostname, username string, secure bool, attempt *refreshAttempt) {
	err := c.removeCredentialForUser(hostname, username, secure)
	if err == nil {
		attempt.outcome = refreshOutcomeRejectedRemoved
		c.addWarning(fmt.Sprintf(
			"The refresh token of account %s on %s was rejected, so gh removed the stored credential. "+
				"Run `gh auth login -h %s` to sign in again.",
			username, hostname, hostname))
		return
	}
	attempt.outcome = refreshOutcomeRejectedRemoveFailed
	attempt.storageError = refreshStorageErrorKind(err)
	c.addWarning(fmt.Sprintf(
		"The refresh token of account %s on %s was rejected, and gh could not remove the stored credential: %v. "+
			"Run `gh auth login -h %s` to sign in again. If gh is running in a sandbox, it may not be allowed to "+
			"modify the system keyring or gh's configuration directory; run the command outside of it.",
		username, hostname, err, hostname))
}

// removeCredentialForUser deletes every stored credential record for the user on the host, covering both the
// refreshable and the non-expiring forms in both the keyring and the insecure config, then writes the config. It
// intentionally leaves the active-user pointer and the rest of the host configuration untouched, so it neither
// switches accounts nor removes the host; the caller is responsible for whatever locking the write requires (it is
// called under the refresh lock). Each delete is best effort so a missing record or unavailable keyring does not stop
// the others.
//
// Only the store that held the credential, as told by secure, is checked. The keyring delete errors are otherwise
// meaningless: a missing record or an unavailable keyring fails the delete although nothing is stored, and a hung
// keyring times out for a plaintext user whose credential was never there. For a keyring credential the delete error
// is trusted, since the credential was just read from that keyring, so any error other than a missing record means the
// credential survived. A successful delete is verified by re-reading, because a dismissed Secret Service prompt reports
// success although nothing was deleted.
func (c *AuthConfig) removeCredentialForUser(hostname, username string, secure bool) error {
	refreshableErr := keyringDelete(refreshableServiceName(hostname), username)
	_ = keyringDelete(keyringServiceName(hostname), username)
	_ = c.cfg.Remove(refreshablePath(hostname, username))
	_ = c.cfg.Remove([]string{hostsKey, hostname, usersKey, username, oauthTokenKey})
	if err := ghConfig.Write(c.cfg); err != nil {
		return err
	}
	if !secure || errors.Is(refreshableErr, keyring.ErrNotFound) {
		return nil
	}
	if refreshableErr != nil {
		return refreshableErr
	}
	// Only a missing record confirms the removal; any other read error leaves it unconfirmed.
	_, err := keyring.Get(refreshableServiceName(hostname), username)
	if err == nil {
		return errors.New("the credential remained in the keyring")
	}
	if errors.Is(err, keyring.ErrNotFound) {
		return nil
	}
	return fmt.Errorf("could not confirm the credential was removed from the keyring: %w", err)
}

// checkCredentialStorageWritable reports whether gh can write to the storage that holds the user's credential, so a
// renewed credential could be stored. It never writes the credential itself, so it can neither alter the stored
// credential nor race another process storing one. secure tells whether the credential lives in the keyring;
// otherwise it lives in hosts.yml. The check is best effort: it catches storage that refuses writes outright, such as
// a read-only file system or a keyring a sandbox denies access to, but a passing check does not guarantee the renewed
// credential can be stored.
func checkCredentialStorageWritable(secure bool) error {
	if secure {
		// A single entry, shared by all hosts and accounts, is overwritten on every check and deliberately left in
		// place. Its value is a timestamp so every write changes it. It is never read back, since a concurrent check
		// may have overwritten it.
		return keyringSet(writeCheckKeyringService, writeCheckKeyringUser, time.Now().UTC().Format(time.RFC3339Nano))
	}
	// The configuration is written in place, so being able to open hosts.yml for writing is what matters. Without
	// O_TRUNC and with nothing written, the file is left untouched. O_APPEND is avoided because it requests narrower
	// access than the truncating write that stores the configuration, for example on Windows.
	f, err := os.OpenFile(filepath.Join(ghConfig.ConfigDir(), "hosts.yml"), os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	// Nothing was written, so a close error says nothing about writability.
	_ = f.Close()
	return nil
}

// persistRefreshedCredential writes a renewed refreshable credential back to the storage form it already lived in.
// Refreshable credentials are resolved per-user via the active user key, so there is no host-level active copy to keep
// in sync.
func (c *AuthConfig) persistRefreshedCredential(hostname, username string, credential gh.Credential, secure bool) error {
	if secure {
		if err := c.setRefreshableInKeyring(hostname, username, credential); err != nil {
			return err
		}
	} else {
		c.setRefreshableInConfig(hostname, username, credential)
	}

	return ghConfig.Write(c.cfg)
}

// refreshableTokenRecord is the on-disk and keyring JSON shape of a refreshable credential. It exists solely so the
// storage helpers can marshal and unmarshal the persisted fields; it never crosses an AuthConfig method boundary,
// where gh.Credential is the currency instead. Its json tags also match the OAuth token endpoint field names.
type refreshableTokenRecord struct {
	AccessToken           string     `json:"access_token"`
	RefreshToken          string     `json:"refresh_token"`
	ExpiresIn             int        `json:"expires_in,omitempty"`
	RefreshTokenExpiresIn int        `json:"refresh_token_expires_in,omitempty"`
	ExpiresAt             *time.Time `json:"expires_at,omitempty"`
	RefreshTokenExpiresAt *time.Time `json:"refresh_token_expires_at,omitempty"`
}

// credential projects the stored record onto the universal gh.Credential shape, tagging it with the given source
// (the access token becomes Token). Refresh metadata is carried verbatim, cloning the timestamps so the result never
// aliases the record's *time.Time values.
func (r refreshableTokenRecord) credential(source string) gh.Credential {
	return gh.Credential{
		Source:                source,
		Token:                 r.AccessToken,
		RefreshToken:          r.RefreshToken,
		ExpiresIn:             r.ExpiresIn,
		RefreshTokenExpiresIn: r.RefreshTokenExpiresIn,
		ExpiresAt:             cloneTime(r.ExpiresAt),
		RefreshTokenExpiresAt: cloneTime(r.RefreshTokenExpiresAt),
	}
}

// recordFromCredential projects a gh.Credential onto the persisted record shape, dropping the runtime-only Source and
// carrying the access token as AccessToken. It clones the timestamps so the record never aliases the credential's
// *time.Time values.
func recordFromCredential(credential gh.Credential) refreshableTokenRecord {
	return refreshableTokenRecord{
		AccessToken:           credential.Token,
		RefreshToken:          credential.RefreshToken,
		ExpiresIn:             credential.ExpiresIn,
		RefreshTokenExpiresIn: credential.RefreshTokenExpiresIn,
		ExpiresAt:             cloneTime(credential.ExpiresAt),
		RefreshTokenExpiresAt: cloneTime(credential.RefreshTokenExpiresAt),
	}
}

// cloneTime returns a pointer to a copy of t, or nil when t is nil, so callers moving timestamps between the record
// and gh.Credential never share the underlying *time.Time.
func cloneTime(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	return new(*t)
}

// normalizeToUTC returns a copy of the record with any expiration timestamps converted to UTC, so stored records use
// a single canonical timezone regardless of how the caller constructed them.
func normalizeToUTC(record refreshableTokenRecord) refreshableTokenRecord {
	if record.ExpiresAt != nil {
		utc := record.ExpiresAt.UTC()
		record.ExpiresAt = &utc
	}
	if record.RefreshTokenExpiresAt != nil {
		utc := record.RefreshTokenExpiresAt.UTC()
		record.RefreshTokenExpiresAt = &utc
	}
	return record
}

func validateRefreshableCredential(credential gh.Credential) error {
	if credential.Token == "" {
		return errors.New("access token is empty")
	}
	if credential.RefreshToken == "" {
		return errors.New("refresh token is empty")
	}
	return nil
}

func refreshablePath(hostname, username string) []string {
	path := []string{hostsKey, hostname}
	if username != "" {
		path = append(path, usersKey, username)
	}
	return append(path, refreshableTokenKey)
}

func refreshableServiceName(hostname string) string {
	// The "refreshable" marker is prefixed with an underscore, which is not a valid hostname character under the LDH
	// rule, so the segment can never collide with the plain token service of a host literally named "refreshable".
	return "gh:_refreshable:" + hostname
}

func isKeyNotFound(err error) bool {
	var keyNotFound *ghConfig.KeyNotFoundError
	return errors.As(err, &keyNotFound)
}

var (
	notifySignals = signal.Notify
	stopSignals   = signal.Stop
)

// ignoreTerminationSignals ignores SIGINT, SIGTERM and SIGHUP until release is called, so killing gh or closing its
// terminal in the middle of a token exchange does not discard a renewed credential the server has already committed to
// by rotating the refresh token. The exchange timeout in internal/authflow and the storage timeouts bound how long that
// lasts. The first signal prints a notice to notice, unless it is nil. Signals that cannot be caught, such as SIGKILL, are unaffected.
//
// SIGPIPE is held too, so writing the notice or anything else to a stderr or stdout whose reader has gone away fails
// instead of killing gh. Go only does that for unhandled SIGPIPE on those file descriptors.
//
// This is deliberately kept simple for now: captured signals are dropped rather than replayed after release, to avoid
// unexpected behaviour such as exiting halfway through a command, and to avoid breaking deferred actions that may be
// added in the future.
func ignoreTerminationSignals(notice io.Writer) (release func()) {
	ch := make(chan os.Signal, 1)
	done := make(chan struct{})
	stopped := make(chan struct{})
	pipeCh := make(chan os.Signal, 1)
	notifySignals(ch, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	notifySignals(pipeCh, syscall.SIGPIPE)
	go func() {
		defer close(stopped)
		select {
		case <-ch:
			if notice != nil {
				fmt.Fprintln(notice, "! Ignoring interrupts until a token refresh finishes, so the stored credential is not lost.")
			}
		case <-done:
		}
	}()
	return func() {
		stopSignals(ch)
		stopSignals(pipeCh)
		close(done)
		<-stopped
	}
}
