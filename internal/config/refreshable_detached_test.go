package config

import (
	"bytes"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/cli/cli/v2/internal/gh"
	"github.com/stretchr/testify/require"
)

// detachedRefresherStoring returns a runRefresher that emulates the detached refresher: it stores the renewed
// credential directly in authCfg's storage and reports status, err, and warnings the way the hidden command does.
func detachedRefresherStoring(t *testing.T, authCfg *AuthConfig, renewed *gh.Credential, status gh.RefreshStatus, err error, warnings ...string) func(string, string) ([]byte, []byte, bool, error) {
	return func(hostname, username string) ([]byte, []byte, bool, error) {
		if renewed != nil {
			_, storeErr := authCfg.loginRefreshable(hostname, username, *renewed, "https", false)
			require.NoError(t, storeErr)
		}
		var out bytes.Buffer
		// Stray output before the report must not hide it.
		out.WriteString("unrelated output\n")
		require.NoError(t, WriteDetachedRefreshReport(&out, status, err, warnings))
		return out.Bytes(), nil, true, nil
	}
}

func TestTokenForUserWithRefreshDetached(t *testing.T) {
	host := "github.com"
	user := "test-user"
	future := time.Now().Add(time.Hour)
	renewed := gh.Credential{Token: "new-access", RefreshToken: "new-refresh", ExpiresAt: &future}

	t.Run("returns the credential the refresher stored", func(t *testing.T) {
		authCfg := newTestAuthConfig(t)
		refresher := renewingRefresher()
		authCfg.SetTokenRefresher(refresher)
		loginRefreshableWithExpiry(t, authCfg, host, user, "old-access", "old-refresh", time.Now().Add(-time.Hour), false)
		authCfg.runRefresher = detachedRefresherStoring(t, authCfg, &renewed, gh.RefreshStatusDone, nil, "a warning")

		credential, status, err := authCfg.TokenForUserWithRefresh(host, user)

		require.NoError(t, err)
		require.Equal(t, gh.RefreshStatusDone, status)
		require.Equal(t, "new-access", credential.Token)
		require.Equal(t, []string{"a warning"}, authCfg.Warnings())
		require.Empty(t, refresher.RefreshCalls(), "the refresh must not also run in-process")
	})

	t.Run("reports a rejected refresh token as gh.ErrRefreshTokenInvalid", func(t *testing.T) {
		authCfg := newTestAuthConfig(t)
		authCfg.SetTokenRefresher(renewingRefresher())
		loginRefreshableWithExpiry(t, authCfg, host, user, "old-access", "old-refresh", time.Now().Add(-time.Hour), false)
		rejected := fmt.Errorf("token endpoint said no: %w", gh.ErrRefreshTokenInvalid)
		authCfg.runRefresher = detachedRefresherStoring(t, authCfg, nil, gh.RefreshStatusExpired, rejected)

		credential, status, err := authCfg.TokenForUserWithRefresh(host, user)

		require.ErrorIs(t, err, gh.ErrRefreshTokenInvalid)
		require.EqualError(t, err, rejected.Error())
		require.Equal(t, gh.RefreshStatusExpired, status)
		require.Empty(t, credential.Token)
	})

	t.Run("refreshes in-process when the refresher cannot be started", func(t *testing.T) {
		authCfg := newTestAuthConfig(t)
		refresher := renewingRefresher()
		authCfg.SetTokenRefresher(refresher)
		loginRefreshableWithExpiry(t, authCfg, host, user, "old-access", "old-refresh", time.Now().Add(-time.Hour), false)
		authCfg.runRefresher = func(string, string) ([]byte, []byte, bool, error) {
			return nil, nil, false, errors.New("exec failed")
		}

		credential, status, err := authCfg.TokenForUserWithRefresh(host, user)

		require.NoError(t, err)
		require.Equal(t, gh.RefreshStatusDone, status)
		require.Equal(t, "new-access", credential.Token)
		require.Len(t, refresher.RefreshCalls(), 1)
	})

	t.Run("refreshes in-process when forced by the environment", func(t *testing.T) {
		authCfg := newTestAuthConfig(t)
		refresher := renewingRefresher()
		authCfg.SetTokenRefresher(refresher)
		loginRefreshableWithExpiry(t, authCfg, host, user, "old-access", "old-refresh", time.Now().Add(-time.Hour), false)
		authCfg.getenv = func(name string) string {
			if name == inProcessRefreshEnv {
				return "1"
			}
			return ""
		}
		authCfg.runRefresher = func(string, string) ([]byte, []byte, bool, error) {
			t.Fatal("the detached refresher must not run")
			return nil, nil, false, nil
		}

		_, status, err := authCfg.TokenForUserWithRefresh(host, user)

		require.NoError(t, err)
		require.Equal(t, gh.RefreshStatusDone, status)
		require.Len(t, refresher.RefreshCalls(), 1)
	})

	t.Run("warns with what the refresher wrote to standard error", func(t *testing.T) {
		authCfg := newTestAuthConfig(t)
		authCfg.SetTokenRefresher(renewingRefresher())
		loginRefreshableWithExpiry(t, authCfg, host, user, "old-access", "old-refresh", time.Now().Add(-time.Hour), false)
		authCfg.runRefresher = func(string, string) ([]byte, []byte, bool, error) {
			return nil, []byte("failed to read configuration:\n  bad config\n"), true, errors.New("exit status 1")
		}

		_, status, err := authCfg.TokenForUserWithRefresh(host, user)

		require.ErrorContains(t, err, "exit status 1")
		require.Equal(t, gh.RefreshStatusFailed, status)
		warnings := authCfg.Warnings()
		require.Len(t, warnings, 2)
		require.Equal(t, "failed to read configuration:\n  bad config", warnings[0])
	})

	t.Run("refresher exits without a report", func(t *testing.T) {
		tests := []struct {
			name           string
			stored         *gh.Credential
			wantStatus     gh.RefreshStatus
			wantToken      string
			wantErr        bool
			wantWarningsNo int
		}{
			{
				name:       "adopts a renewed credential found in storage",
				stored:     &renewed,
				wantStatus: gh.RefreshStatusUnnecessary,
				wantToken:  "new-access",
			},
			{
				name:           "fails and warns when storage still holds the expiring credential",
				wantStatus:     gh.RefreshStatusFailed,
				wantToken:      "old-access",
				wantErr:        true,
				wantWarningsNo: 1,
			},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				authCfg := newTestAuthConfig(t)
				refresher := renewingRefresher()
				authCfg.SetTokenRefresher(refresher)
				loginRefreshableWithExpiry(t, authCfg, host, user, "old-access", "old-refresh", time.Now().Add(-time.Hour), false)
				authCfg.runRefresher = func(hostname, username string) ([]byte, []byte, bool, error) {
					if tt.stored != nil {
						_, err := authCfg.loginRefreshable(hostname, username, *tt.stored, "https", false)
						require.NoError(t, err)
					}
					return nil, nil, true, errors.New("signal: killed")
				}

				credential, status, err := authCfg.TokenForUserWithRefresh(host, user)

				if tt.wantErr {
					require.ErrorContains(t, err, "signal: killed")
				} else {
					require.NoError(t, err)
				}
				require.Equal(t, tt.wantStatus, status)
				require.Equal(t, tt.wantToken, credential.Token)
				require.Len(t, authCfg.Warnings(), tt.wantWarningsNo)
				require.Empty(t, refresher.RefreshCalls(), "the refresh must not be retried in-process")
			})
		}
	})
}
