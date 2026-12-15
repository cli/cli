package config

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/cli/cli/v2/internal/flock"
	"github.com/cli/cli/v2/internal/gh"
	"github.com/cli/cli/v2/internal/gh/ghtelemetry"
	ghmock "github.com/cli/cli/v2/internal/gh/mock"
	"github.com/cli/cli/v2/internal/keyring"
	"github.com/stretchr/testify/require"
)

// refreshTelemetrySpy captures recorded events and the requested sample rate. The internal/telemetry spies cannot be
// used here because that package imports this one.
type refreshTelemetrySpy struct {
	events     []ghtelemetry.Event
	sampleRate int
}

func (s *refreshTelemetrySpy) Record(event ghtelemetry.Event) {
	s.events = append(s.events, event)
}

func (s *refreshTelemetrySpy) Begin(event ghtelemetry.Event) ghtelemetry.PendingEvent {
	panic("refresh telemetry must record complete events")
}

func (s *refreshTelemetrySpy) SetSampleRate(rate int) {
	s.sampleRate = rate
}

func rejectingRefresher(onRefresh func()) *ghmock.TokenRefresherMock {
	return &ghmock.TokenRefresherMock{
		RefreshFunc: func(refreshToken string, hostname string) (gh.RefreshableCredential, error) {
			if onRefresh != nil {
				onRefresh()
			}
			return gh.RefreshableCredential{}, fmt.Errorf("server rejected token: %w", gh.ErrRefreshTokenInvalid)
		},
	}
}

func TestRefreshTelemetry(t *testing.T) {
	host := "github.com"
	user := "test-user"
	future := time.Now().Add(8 * time.Hour)

	tests := []struct {
		name      string
		secure    bool
		lockErr   error
		whileLock func(t *testing.T)
		// setup runs after the expiring credential is stored.
		setup       func(t *testing.T)
		refresher   func(t *testing.T) gh.TokenRefresher
		wantOutcome string
		wantLock    string
		wantStorage string
		// wantStorageError defaults to "none".
		wantStorageError string
		wantWarning      string
	}{
		{
			name:   "renewed by a peer while waiting for the lock",
			secure: true,
			whileLock: func(t *testing.T) {
				setRefreshableKeyring(t, host, user, gh.Credential{Token: "peer-access", RefreshToken: "peer-refresh", ExpiresAt: &future})
			},
			refresher:   func(*testing.T) gh.TokenRefresher { return renewingRefresher() },
			wantOutcome: "already_fresh",
			wantLock:    "held",
			wantStorage: "keyring",
		},
		{
			name:        "refreshed",
			refresher:   func(*testing.T) gh.TokenRefresher { return renewingRefresher() },
			wantOutcome: "done",
			wantLock:    "held",
			wantStorage: "plaintext",
		},
		{
			name:        "refreshed without the lock after a timeout",
			secure:      true,
			lockErr:     flock.ErrTimeout,
			refresher:   func(*testing.T) gh.TokenRefresher { return renewingRefresher() },
			wantOutcome: "done",
			wantLock:    "timeout",
			wantStorage: "keyring",
		},
		{
			name:    "kept a token that is not about to expire after a lock timeout",
			secure:  true,
			lockErr: flock.ErrTimeout,
			whileLock: func(t *testing.T) {
				soon := time.Now().Add(5 * time.Minute)
				setRefreshableKeyring(t, host, user, gh.Credential{Token: "old-access", RefreshToken: "old-refresh", ExpiresAt: &soon})
			},
			refresher:   func(*testing.T) gh.TokenRefresher { return renewingRefresher() },
			wantOutcome: "lock_timeout_skipped",
			wantLock:    "timeout",
			wantStorage: "keyring",
		},
		{
			name:   "rejected and adopted the peer's credential",
			secure: true,
			refresher: func(t *testing.T) gh.TokenRefresher {
				return rejectingRefresher(func() {
					setRefreshableKeyring(t, host, user, gh.Credential{Token: "peer-access", RefreshToken: "peer-refresh", ExpiresAt: &future})
				})
			},
			wantOutcome: "rejected_adopted",
			wantLock:    "held",
			wantStorage: "keyring",
		},
		{
			name:        "rejected and removed",
			refresher:   func(*testing.T) gh.TokenRefresher { return rejectingRefresher(nil) },
			wantOutcome: "rejected_removed",
			wantLock:    "held",
			wantStorage: "plaintext",
			wantWarning: "The refresh token of account test-user on github.com was rejected, so gh removed the stored credential",
		},
		{
			name: "rejected but removal failed",
			refresher: func(t *testing.T) gh.TokenRefresher {
				return rejectingRefresher(func() {
					require.NoError(t, os.Chmod(filepath.Join(os.Getenv("GH_CONFIG_DIR"), "hosts.yml"), 0400))
				})
			},
			wantOutcome:      "rejected_remove_failed",
			wantLock:         "held",
			wantStorage:      "plaintext",
			wantStorageError: "error",
			wantWarning:      "gh could not remove the stored credential",
		},
		{
			name:   "rejected but the keyring delete failed",
			secure: true,
			setup: func(t *testing.T) {
				stubKeyringDelete(t, errors.New("denied"))
			},
			refresher:        func(*testing.T) gh.TokenRefresher { return rejectingRefresher(nil) },
			wantOutcome:      "rejected_remove_failed",
			wantLock:         "held",
			wantStorage:      "keyring",
			wantStorageError: "error",
			wantWarning:      "gh could not remove the stored credential: denied",
		},
		{
			name:   "rejected and already removed from the keyring",
			secure: true,
			setup: func(t *testing.T) {
				stubKeyringDelete(t, keyring.ErrNotFound)
			},
			refresher:   func(*testing.T) gh.TokenRefresher { return rejectingRefresher(nil) },
			wantOutcome: "rejected_removed",
			wantLock:    "held",
			wantStorage: "keyring",
			wantWarning: "The refresh token of account test-user on github.com was rejected, so gh removed the stored credential",
		},
		{
			name:   "rejected but the keyring silently kept the credential",
			secure: true,
			setup: func(t *testing.T) {
				stubKeyringDelete(t, nil)
			},
			refresher:        func(*testing.T) gh.TokenRefresher { return rejectingRefresher(nil) },
			wantOutcome:      "rejected_remove_failed",
			wantLock:         "held",
			wantStorage:      "keyring",
			wantStorageError: "error",
			wantWarning:      "the credential remained in the keyring",
		},
		{
			name:   "rejected but the removal could not be confirmed",
			secure: true,
			setup: func(t *testing.T) {
				stubKeyringDeleteThenReadError(t, errors.New("locked"))
			},
			refresher:        func(*testing.T) gh.TokenRefresher { return rejectingRefresher(nil) },
			wantOutcome:      "rejected_remove_failed",
			wantLock:         "held",
			wantStorage:      "keyring",
			wantStorageError: "error",
			wantWarning:      "could not confirm the credential was removed from the keyring: locked",
		},
		{
			name:   "rejected but confirming the removal timed out",
			secure: true,
			setup: func(t *testing.T) {
				stubKeyringDeleteThenReadError(t, &keyring.TimeoutError{})
			},
			refresher:        func(*testing.T) gh.TokenRefresher { return rejectingRefresher(nil) },
			wantOutcome:      "rejected_remove_failed",
			wantLock:         "held",
			wantStorage:      "keyring",
			wantStorageError: "timeout",
			wantWarning:      "could not confirm the credential was removed from the keyring",
		},
		{
			name:   "rejected but the keyring delete timed out",
			secure: true,
			setup: func(t *testing.T) {
				stubKeyringDelete(t, &keyring.TimeoutError{})
			},
			refresher:        func(*testing.T) gh.TokenRefresher { return rejectingRefresher(nil) },
			wantOutcome:      "rejected_remove_failed",
			wantLock:         "held",
			wantStorage:      "keyring",
			wantStorageError: "timeout",
			wantWarning:      "gh could not remove the stored credential",
		},
		{
			name: "rejected and removed from the config although the keyring delete timed out",
			setup: func(t *testing.T) {
				stubKeyringDelete(t, &keyring.TimeoutError{})
			},
			refresher:   func(*testing.T) gh.TokenRefresher { return rejectingRefresher(nil) },
			wantOutcome: "rejected_removed",
			wantLock:    "held",
			wantStorage: "plaintext",
			wantWarning: "The refresh token of account test-user on github.com was rejected, so gh removed the stored credential",
		},
		{
			name:        "rejected and kept without the lock",
			lockErr:     syscall.ENOLCK,
			refresher:   func(*testing.T) gh.TokenRefresher { return rejectingRefresher(nil) },
			wantOutcome: "rejected_kept",
			wantLock:    "unavailable",
			wantStorage: "plaintext",
			wantWarning: "The refresh token of account test-user on github.com was rejected, so gh could not authenticate",
		},
		{
			name: "persist failed",
			refresher: func(t *testing.T) gh.TokenRefresher {
				return &ghmock.TokenRefresherMock{
					RefreshFunc: func(string, string) (gh.RefreshableCredential, error) {
						require.NoError(t, os.Chmod(filepath.Join(os.Getenv("GH_CONFIG_DIR"), "hosts.yml"), 0400))
						return renewingRefresher().Refresh("old-refresh", host)
					},
				}
			},
			wantOutcome:      "persist_failed",
			wantLock:         "held",
			wantStorage:      "plaintext",
			wantStorageError: "error",
			wantWarning:      "Refreshed the token of account test-user on github.com but could not store it",
		},
		{
			name:   "storage unwritable",
			secure: true,
			setup: func(t *testing.T) {
				stubKeyringSet(t, &keyring.TimeoutError{})
			},
			refresher:        func(*testing.T) gh.TokenRefresher { return renewingRefresher() },
			wantOutcome:      "storage_unwritable",
			wantLock:         "held",
			wantStorage:      "keyring",
			wantStorageError: "timeout",
			wantWarning:      "Skipped refreshing the token of account test-user on github.com because gh could not store",
		},
		{
			name: "exchange failed",
			refresher: func(*testing.T) gh.TokenRefresher {
				return &ghmock.TokenRefresherMock{
					RefreshFunc: func(string, string) (gh.RefreshableCredential, error) {
						return gh.RefreshableCredential{}, errors.New("token endpoint unreachable")
					},
				}
			},
			wantOutcome: "exchange_failed",
			wantLock:    "held",
			wantStorage: "plaintext",
			wantWarning: "Could not refresh the token of account test-user on github.com: token endpoint unreachable",
		},
		{
			name: "server returned an invalid credential",
			refresher: func(*testing.T) gh.TokenRefresher {
				return &ghmock.TokenRefresherMock{
					RefreshFunc: func(string, string) (gh.RefreshableCredential, error) {
						return gh.RefreshableCredential{RefreshToken: "new-refresh"}, nil
					},
				}
			},
			wantOutcome: "invalid_response",
			wantLock:    "held",
			wantStorage: "plaintext",
			wantWarning: "Could not refresh the token of account test-user on github.com: " +
				"the server returned an invalid credential: access token is empty",
		},
		{
			name:   "reading the credential under the lock failed",
			secure: true,
			whileLock: func(t *testing.T) {
				require.NoError(t, keyring.Set(refreshableServiceName(host), user, "not json"))
			},
			refresher:   func(*testing.T) gh.TokenRefresher { return renewingRefresher() },
			wantOutcome: "read_failed",
			wantLock:    "held",
			wantStorage: "unknown",
			wantWarning: "Could not read the stored token of account test-user on github.com to refresh it: invalid refreshable keyring credentials",
		},
		{
			name:   "credential removed while waiting for the lock",
			secure: true,
			whileLock: func(*testing.T) {
				keyring.MockInit()
			},
			refresher:   func(*testing.T) gh.TokenRefresher { return renewingRefresher() },
			wantOutcome: "read_failed",
			wantLock:    "held",
			wantStorage: "unknown",
		},
		{
			name:        "skipped because the lock file is inaccessible",
			lockErr:     &fs.PathError{Op: "open", Path: refreshLockFile, Err: syscall.EROFS},
			refresher:   func(*testing.T) gh.TokenRefresher { return renewingRefresher() },
			wantOutcome: "skipped",
			wantLock:    "inaccessible",
			wantStorage: "plaintext",
			wantWarning: "Skipped refreshing the token",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			authCfg := newTestAuthConfig(t)
			loginRefreshableWithExpiry(t, authCfg, host, user, "old-access", "old-refresh", time.Now().Add(-time.Hour), tt.secure)
			if tt.setup != nil {
				tt.setup(t)
			}
			authCfg.acquireRefreshLock = func(ctx context.Context, path string) (func(), error) {
				if tt.whileLock != nil {
					tt.whileLock(t)
				}
				return func() {}, tt.lockErr
			}
			authCfg.SetTokenRefresher(tt.refresher(t))
			spy := &refreshTelemetrySpy{}
			authCfg.SetTelemetryRecorder(spy)

			_, _, _ = authCfg.ActiveTokenWithRefresh(host)

			require.Equal(t, ghtelemetry.SAMPLE_ALL, spy.sampleRate)
			require.Len(t, spy.events, 1)
			event := spy.events[0]
			require.Equal(t, "auth_token_refresh", event.Type)
			require.Equal(t, tt.wantOutcome, event.Dimensions["refresh_outcome"])
			require.Equal(t, tt.wantLock, event.Dimensions["refresh_lock"])
			require.Equal(t, tt.wantStorage, event.Dimensions["storage_type"])
			wantStorageError := tt.wantStorageError
			if wantStorageError == "" {
				wantStorageError = "none"
			}
			require.Equal(t, wantStorageError, event.Dimensions["storage_error"])

			if tt.wantWarning == "" {
				require.Empty(t, authCfg.Warnings())
			} else {
				require.Len(t, authCfg.Warnings(), 1)
				require.Contains(t, authCfg.Warnings()[0], tt.wantWarning)
			}
		})
	}
}

// stubKeyringDelete makes keyring deletes return err without deleting anything.
func stubKeyringDelete(t *testing.T, err error) {
	t.Helper()
	original := keyringDelete
	t.Cleanup(func() { keyringDelete = original })
	keyringDelete = func(string, string) error { return err }
}

// stubKeyringSet makes keyring writes return err without storing anything.
func stubKeyringSet(t *testing.T, err error) {
	t.Helper()
	original := keyringSet
	t.Cleanup(func() { keyringSet = original })
	keyringSet = func(string, string, string) error { return err }
}

// stubKeyringDeleteThenReadError makes keyring deletes report success and every later keyring operation fail with err,
// so the read that verifies the removal fails.
func stubKeyringDeleteThenReadError(t *testing.T, err error) {
	t.Helper()
	original := keyringDelete
	t.Cleanup(func() { keyringDelete = original })
	keyringDelete = func(string, string) error {
		keyring.MockInitWithError(err)
		return nil
	}
}

func TestRefreshTelemetryReportsDirectoryOverrides(t *testing.T) {
	authCfg := newTestAuthConfig(t)
	// GH_CONFIG_DIR stays pointed at the temporary directory NewIsolatedTestConfig created, since the refresh writes
	// the configuration there.
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("XDG_STATE_HOME", "/custom/state")
	loginRefreshableWithExpiry(t, authCfg, "github.com", "test-user", "old-access", "old-refresh", time.Now().Add(-time.Hour), false)
	authCfg.SetTokenRefresher(renewingRefresher())
	spy := &refreshTelemetrySpy{}
	authCfg.SetTelemetryRecorder(spy)

	_, _, err := authCfg.ActiveTokenWithRefresh("github.com")

	require.NoError(t, err)
	require.Len(t, spy.events, 1)
	require.Equal(t, "true", spy.events[0].Dimensions["gh_config_dir_set"])
	require.Equal(t, "false", spy.events[0].Dimensions["xdg_config_home_set"])
	require.Equal(t, "true", spy.events[0].Dimensions["xdg_state_home_set"])
}

func TestRefreshTelemetryReportsCommand(t *testing.T) {
	tests := []struct {
		name    string
		command string
		want    string
	}{
		{name: "set", command: "gh auth token", want: "gh auth token"},
		{name: "not set yet", want: "unknown"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			authCfg := newTestAuthConfig(t)
			loginRefreshableWithExpiry(t, authCfg, "github.com", "test-user", "old-access", "old-refresh", time.Now().Add(-time.Hour), false)
			authCfg.SetTokenRefresher(renewingRefresher())
			if tt.command != "" {
				authCfg.SetTelemetryCommand(tt.command)
			}
			spy := &refreshTelemetrySpy{}
			authCfg.SetTelemetryRecorder(spy)

			_, _, err := authCfg.ActiveTokenWithRefresh("github.com")

			require.NoError(t, err)
			require.Len(t, spy.events, 1)
			require.Equal(t, tt.want, spy.events[0].Dimensions["refresh_command"])
		})
	}
}

func TestRefreshTelemetryRecordsUnfinishedAttempts(t *testing.T) {
	t.Run("when reloading the configuration fails", func(t *testing.T) {
		authCfg := newTestAuthConfig(t)
		loginRefreshableWithExpiry(t, authCfg, "github.com", "test-user", "old-access", "old-refresh", time.Now().Add(-time.Hour), false)
		authCfg.reloadConfig = func() error { return errors.New("reload failed") }
		authCfg.SetTokenRefresher(renewingRefresher())
		spy := &refreshTelemetrySpy{}
		authCfg.SetTelemetryRecorder(spy)

		_, _, err := authCfg.ActiveTokenWithRefresh("github.com")

		require.Error(t, err)
		require.Len(t, spy.events, 1)
		require.Equal(t, "reload_failed", spy.events[0].Dimensions["refresh_outcome"])
		require.Len(t, authCfg.Warnings(), 1)
		require.Contains(t, authCfg.Warnings()[0],
			"Could not refresh the token of account test-user on github.com: could not reload configuration: reload failed")
	})

	t.Run("when the refresh panics", func(t *testing.T) {
		authCfg := newTestAuthConfig(t)
		loginRefreshableWithExpiry(t, authCfg, "github.com", "test-user", "old-access", "old-refresh", time.Now().Add(-time.Hour), false)
		authCfg.SetTokenRefresher(&ghmock.TokenRefresherMock{
			RefreshFunc: func(string, string) (gh.RefreshableCredential, error) { panic("boom") },
		})
		spy := &refreshTelemetrySpy{}
		authCfg.SetTelemetryRecorder(spy)

		require.PanicsWithValue(t, "boom", func() { _, _, _ = authCfg.ActiveTokenWithRefresh("github.com") })

		require.Len(t, spy.events, 1)
		require.Equal(t, "incomplete", spy.events[0].Dimensions["refresh_outcome"])
	})
}

func TestRefreshTelemetryNotRecorded(t *testing.T) {
	t.Run("for an enterprise host", func(t *testing.T) {
		host := "ghes.example.com"
		authCfg := newTestAuthConfig(t)
		loginRefreshableWithExpiry(t, authCfg, host, "test-user", "old-access", "old-refresh", time.Now().Add(-time.Hour), false)
		authCfg.SetTokenRefresher(renewingRefresher())
		spy := &refreshTelemetrySpy{}
		authCfg.SetTelemetryRecorder(spy)

		_, status, err := authCfg.ActiveTokenWithRefresh(host)

		require.NoError(t, err)
		require.Equal(t, gh.RefreshStatusDone, status)
		require.Empty(t, spy.events)
		require.Zero(t, spy.sampleRate)
	})

	t.Run("when the token does not need a refresh", func(t *testing.T) {
		host := "github.com"
		authCfg := newTestAuthConfig(t)
		loginRefreshableWithExpiry(t, authCfg, host, "test-user", "old-access", "old-refresh", time.Now().Add(time.Hour), false)
		authCfg.SetTokenRefresher(renewingRefresher())
		spy := &refreshTelemetrySpy{}
		authCfg.SetTelemetryRecorder(spy)

		_, status, err := authCfg.ActiveTokenWithRefresh(host)

		require.NoError(t, err)
		require.Equal(t, gh.RefreshStatusUnnecessary, status)
		require.Empty(t, spy.events)
	})
}
