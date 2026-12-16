package status

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MakeNowJust/heredoc"
	"github.com/cli/cli/v2/internal/config"
	"github.com/cli/cli/v2/internal/gh"
	ghmock "github.com/cli/cli/v2/internal/gh/mock"
	"github.com/cli/cli/v2/internal/keyring"
	"github.com/cli/cli/v2/pkg/cmdutil"
	"github.com/cli/cli/v2/pkg/httpmock"
	"github.com/cli/cli/v2/pkg/iostreams"
	"github.com/cli/cli/v2/pkg/jsonfieldstest"
	"github.com/google/shlex"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func Test_NewCmdStatus(t *testing.T) {
	tests := []struct {
		name  string
		cli   string
		wants StatusOptions
	}{
		{
			name:  "no arguments",
			cli:   "",
			wants: StatusOptions{},
		},
		{
			name: "hostname set",
			cli:  "--hostname ellie.williams",
			wants: StatusOptions{
				Hostname: "ellie.williams",
			},
		},
		{
			name: "show token",
			cli:  "--show-token",
			wants: StatusOptions{
				ShowToken: true,
			},
		},
		{
			name: "active",
			cli:  "--active",
			wants: StatusOptions{
				Active: true,
			},
		},
		{
			name: "no refresh",
			cli:  "--no-refresh",
			wants: StatusOptions{
				NoRefresh: true,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := &cmdutil.Factory{}

			argv, err := shlex.Split(tt.cli)
			assert.NoError(t, err)

			var gotOpts *StatusOptions
			cmd := NewCmdStatus(f, func(opts *StatusOptions) error {
				gotOpts = opts
				return nil
			})

			// TODO cobra hack-around
			cmd.Flags().BoolP("help", "x", false, "")

			cmd.SetArgs(argv)
			cmd.SetIn(&bytes.Buffer{})
			cmd.SetOut(&bytes.Buffer{})
			cmd.SetErr(&bytes.Buffer{})

			_, err = cmd.ExecuteC()
			assert.NoError(t, err)

			assert.Equal(t, tt.wants.Hostname, gotOpts.Hostname)
			assert.Equal(t, tt.wants.ShowToken, gotOpts.ShowToken)
			assert.Equal(t, tt.wants.Active, gotOpts.Active)
			assert.Equal(t, tt.wants.NoRefresh, gotOpts.NoRefresh)
		})
	}
}

func TestJSONFields(t *testing.T) {
	jsonfieldstest.ExpectCommandToSupportJSONFields(t, NewCmdStatus, []string{
		"hosts",
	})
}

func Test_statusRun(t *testing.T) {
	tests := []struct {
		name       string
		opts       StatusOptions
		jsonFields []string
		env        map[string]string
		now        time.Time
		httpStubs  func(*httpmock.Registry)
		cfgStubs   func(*testing.T, gh.Config)
		wantErr    error
		wantOut    string
		wantErrOut string
	}{
		{
			name: "timeout error",
			opts: StatusOptions{
				Hostname: "github.com",
			},
			cfgStubs: func(t *testing.T, c gh.Config) {
				login(t, c, "github.com", "monalisa", "abc123", "https")
			},
			httpStubs: func(reg *httpmock.Registry) {
				reg.Register(httpmock.REST("GET", ""), func(req *http.Request) (*http.Response, error) {
					// timeout error
					return nil, context.DeadlineExceeded
				})
			},
			wantErr: cmdutil.SilentError,
			wantErrOut: heredoc.Doc(`
				github.com
				  X Timeout trying to log in to github.com account monalisa (GH_CONFIG_DIR/hosts.yml)
				  - Active account: true
				  - Error: Get "https://api.github.com/": context deadline exceeded
			`),
		},
		{
			name: "hostname set",
			opts: StatusOptions{
				Hostname: "ghe.io",
			},
			cfgStubs: func(t *testing.T, c gh.Config) {
				login(t, c, "github.com", "monalisa", "gho_abc123", "https")
				login(t, c, "ghe.io", "monalisa-ghe", "gho_abc123", "https")
			},
			httpStubs: func(reg *httpmock.Registry) {
				// mocks for HeaderHasMinimumScopes api requests to a non-github.com host
				reg.Register(httpmock.REST("GET", "api/v3/"), httpmock.ScopesResponder("repo,read:org"))
			},
			wantOut: heredoc.Doc(`
				ghe.io
				  ✓ Logged in to ghe.io account monalisa-ghe (GH_CONFIG_DIR/hosts.yml)
				  - Active account: true
				  - Git operations protocol: https
				  - Token: gho_******
				  - Token scopes: 'repo', 'read:org'
			`),
		},
		{
			name: "missing scope",
			opts: StatusOptions{},
			cfgStubs: func(t *testing.T, c gh.Config) {
				login(t, c, "ghe.io", "monalisa-ghe", "gho_abc123", "https")
			},
			httpStubs: func(reg *httpmock.Registry) {
				// mocks for HeaderHasMinimumScopes api requests to a non-github.com host
				reg.Register(httpmock.REST("GET", "api/v3/"), httpmock.ScopesResponder("repo"))
			},
			wantOut: heredoc.Doc(`
				ghe.io
				  ✓ Logged in to ghe.io account monalisa-ghe (GH_CONFIG_DIR/hosts.yml)
				  - Active account: true
				  - Git operations protocol: https
				  - Token: gho_******
				  - Token scopes: 'repo'
				  ! Missing required token scopes: 'read:org'
				  - To request missing scopes, run: gh auth refresh -h ghe.io
			`),
		},
		{
			name: "bad token",
			opts: StatusOptions{},
			cfgStubs: func(t *testing.T, c gh.Config) {
				login(t, c, "ghe.io", "monalisa-ghe", "gho_abc123", "https")
			},
			httpStubs: func(reg *httpmock.Registry) {
				// mock for HeaderHasMinimumScopes api requests to a non-github.com host
				reg.Register(httpmock.REST("GET", "api/v3/"), httpmock.StatusStringResponse(400, "no bueno"))
			},
			wantErr: cmdutil.SilentError,
			wantErrOut: heredoc.Doc(`
				ghe.io
				  X Failed to log in to ghe.io account monalisa-ghe (GH_CONFIG_DIR/hosts.yml)
				  - Active account: true
				  - The token in GH_CONFIG_DIR/hosts.yml is invalid.
				  - To re-authenticate, run: gh auth refresh -h ghe.io
				  - To forget about this account, run: gh auth logout -h ghe.io -u monalisa-ghe
				  - Error: HTTP 400 (https://ghe.io/api/v3/)
			`),
		},
		{
			name: "bad token on other host",
			opts: StatusOptions{
				Hostname: "ghe.io",
			},
			cfgStubs: func(t *testing.T, c gh.Config) {
				login(t, c, "github.com", "monalisa", "gho_abc123", "https")
				login(t, c, "ghe.io", "monalisa-ghe", "gho_abc123", "https")
			},
			httpStubs: func(reg *httpmock.Registry) {
				// mocks for HeaderHasMinimumScopes api requests to a non-github.com host
				reg.Register(httpmock.REST("GET", "api/v3/"), httpmock.WithHeader(httpmock.ScopesResponder("repo,read:org"), "X-Oauth-Scopes", "repo, read:org"))
			},
			wantOut: heredoc.Doc(`
				ghe.io
				  ✓ Logged in to ghe.io account monalisa-ghe (GH_CONFIG_DIR/hosts.yml)
				  - Active account: true
				  - Git operations protocol: https
				  - Token: gho_******
				  - Token scopes: 'repo', 'read:org'
			`),
		},
		{
			name: "bad token on selected host",
			opts: StatusOptions{
				Hostname: "ghe.io",
			},
			cfgStubs: func(t *testing.T, c gh.Config) {
				login(t, c, "github.com", "monalisa", "gho_abc123", "https")
				login(t, c, "ghe.io", "monalisa-ghe", "gho_abc123", "https")
			},
			httpStubs: func(reg *httpmock.Registry) {
				// mocks for HeaderHasMinimumScopes api requests to a non-github.com host
				reg.Register(httpmock.REST("GET", "api/v3/"), httpmock.StatusStringResponse(400, "no bueno"))
			},
			wantErr: cmdutil.SilentError,
			wantErrOut: heredoc.Doc(`
				ghe.io
				  X Failed to log in to ghe.io account monalisa-ghe (GH_CONFIG_DIR/hosts.yml)
				  - Active account: true
				  - The token in GH_CONFIG_DIR/hosts.yml is invalid.
				  - To re-authenticate, run: gh auth refresh -h ghe.io
				  - To forget about this account, run: gh auth logout -h ghe.io -u monalisa-ghe
				  - Error: HTTP 400 (https://ghe.io/api/v3/)
			`),
		},
		{
			name: "all good",
			opts: StatusOptions{},
			cfgStubs: func(t *testing.T, c gh.Config) {
				login(t, c, "github.com", "monalisa", "gho_abc123", "https")
				login(t, c, "ghe.io", "monalisa-ghe", "gho_abc123", "ssh")
			},
			httpStubs: func(reg *httpmock.Registry) {
				// mocks for HeaderHasMinimumScopes api requests to github.com
				reg.Register(
					httpmock.REST("GET", ""),
					httpmock.WithHeader(httpmock.ScopesResponder("repo,read:org"), "X-Oauth-Scopes", "repo, read:org"))
				// mocks for HeaderHasMinimumScopes api requests to a non-github.com host
				reg.Register(
					httpmock.REST("GET", "api/v3/"),
					httpmock.WithHeader(httpmock.ScopesResponder("repo,read:org"), "X-Oauth-Scopes", ""))
			},
			wantOut: heredoc.Doc(`
				github.com
				  ✓ Logged in to github.com account monalisa (GH_CONFIG_DIR/hosts.yml)
				  - Active account: true
				  - Git operations protocol: https
				  - Token: gho_******
				  - Token scopes: 'repo', 'read:org'

				ghe.io
				  ✓ Logged in to ghe.io account monalisa-ghe (GH_CONFIG_DIR/hosts.yml)
				  - Active account: true
				  - Git operations protocol: ssh
				  - Token: gho_******
				  - Token scopes: none
			`),
		},
		{
			name: "refreshes an expiring token",
			opts: StatusOptions{},
			now:  time.Date(2099, 1, 1, 20, 4, 5, 0, time.UTC),
			cfgStubs: func(t *testing.T, c gh.Config) {
				past := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
				rtPast := time.Date(2000, 6, 1, 0, 0, 0, 0, time.UTC)
				loginRefreshable(t, c, "github.com", "monalisa", "gho_stale", "ghr_abc", &past, &rtPast)
				future := time.Date(2099, 1, 2, 3, 4, 5, 0, time.UTC)
				rtFuture := time.Date(2099, 1, 11, 20, 4, 5, 0, time.UTC)
				setRefresher(t, c, &ghmock.TokenRefresherMock{
					RefreshFunc: func(string, string) (gh.RefreshableCredential, error) {
						return gh.RefreshableCredential{
							AccessToken:           "gho_fresh",
							RefreshToken:          "ghr_abc",
							ExpiresAt:             &future,
							RefreshTokenExpiresAt: &rtFuture,
						}, nil
					},
				})
			},
			httpStubs: func(reg *httpmock.Registry) {
				reg.Register(
					httpmock.REST("GET", ""),
					httpmock.WithHeader(httpmock.ScopesResponder("repo,read:org"), "X-Oauth-Scopes", "repo, read:org"))
			},
			wantOut: heredoc.Doc(`
				github.com
				  ✓ Logged in to github.com account monalisa (GH_CONFIG_DIR/hosts.yml)
				  - Active account: true
				  - Git operations protocol: https
				  - Token: gho_*****
				  - Expiring token that gh refreshes automatically
				  - Token expires: 2099-01-02T03:04:05Z (in about 7 hours)
				  - Refresh token expires: 2099-01-11T20:04:05Z (in about 10 days)
				  - Token refreshed just now
				  - Token scopes: 'repo', 'read:org'
			`),
		},
		{
			name: "no-refresh leaves an expiring token untouched",
			opts: StatusOptions{NoRefresh: true},
			now:  time.Date(2000, 1, 3, 0, 0, 0, 0, time.UTC),
			cfgStubs: func(t *testing.T, c gh.Config) {
				past := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
				rtFuture := time.Date(2000, 1, 13, 0, 0, 0, 0, time.UTC)
				loginRefreshable(t, c, "github.com", "monalisa", "gho_stale", "ghr_abc", &past, &rtFuture)
				setRefresher(t, c, &ghmock.TokenRefresherMock{
					RefreshFunc: func(string, string) (gh.RefreshableCredential, error) {
						t.Error("refresher must not be called when --no-refresh is set")
						return gh.RefreshableCredential{}, nil
					},
				})
			},
			httpStubs: func(reg *httpmock.Registry) {
				reg.Register(
					httpmock.REST("GET", ""),
					httpmock.WithHeader(httpmock.ScopesResponder("repo,read:org"), "X-Oauth-Scopes", "repo, read:org"))
			},
			wantOut: heredoc.Doc(`
				github.com
				  ✓ Logged in to github.com account monalisa (GH_CONFIG_DIR/hosts.yml)
				  - Active account: true
				  - Git operations protocol: https
				  - Token: gho_*****
				  - Expiring token that gh refreshes automatically
				  - Token expires: 2000-01-01T00:00:00Z (expired about 2 days ago)
				  - Refresh token expires: 2000-01-13T00:00:00Z (in about 10 days)
				  - Token scopes: 'repo', 'read:org'
			`),
		},
		{
			name: "no-refresh hints at refreshing an expired expiring token",
			opts: StatusOptions{NoRefresh: true},
			now:  time.Date(2000, 1, 3, 0, 0, 0, 0, time.UTC),
			cfgStubs: func(t *testing.T, c gh.Config) {
				past := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
				rtFuture := time.Date(2000, 1, 13, 0, 0, 0, 0, time.UTC)
				loginRefreshable(t, c, "github.com", "monalisa", "gho_stale", "ghr_abc", &past, &rtFuture)
			},
			httpStubs: func(reg *httpmock.Registry) {
				reg.Register(httpmock.REST("GET", ""), httpmock.StatusStringResponse(401, "Bad credentials"))
			},
			wantErr: cmdutil.SilentError,
			wantErrOut: heredoc.Doc(`
				github.com
				  X Token for github.com account monalisa (GH_CONFIG_DIR/hosts.yml) has expired
				  - Active account: true
				  - Expiring token that gh refreshes automatically
				  - Token expires: 2000-01-01T00:00:00Z (expired about 2 days ago)
				  - Refresh token expires: 2000-01-13T00:00:00Z (in about 10 days)
				  - To refresh it, run gh auth status (without --no-refresh)
				  - Error: HTTP 401 (https://api.github.com/)
			`),
		},
		{
			name: "no-refresh suggests logging in when the refresh token has also expired",
			opts: StatusOptions{NoRefresh: true},
			now:  time.Date(2000, 1, 3, 0, 0, 0, 0, time.UTC),
			cfgStubs: func(t *testing.T, c gh.Config) {
				past := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
				rtPast := time.Date(2000, 1, 2, 0, 0, 0, 0, time.UTC)
				loginRefreshable(t, c, "github.com", "monalisa", "gho_stale", "ghr_abc", &past, &rtPast)
			},
			httpStubs: func(reg *httpmock.Registry) {
				reg.Register(httpmock.REST("GET", ""), httpmock.StatusStringResponse(401, "Bad credentials"))
			},
			wantErr: cmdutil.SilentError,
			wantErrOut: heredoc.Doc(`
				github.com
				  X Token for github.com account monalisa (GH_CONFIG_DIR/hosts.yml) has expired
				  - Active account: true
				  - Expiring token that gh refreshes automatically
				  - Token expires: 2000-01-01T00:00:00Z (expired about 2 days ago)
				  - Refresh token expires: 2000-01-02T00:00:00Z (expired about 1 day ago)
				  - To re-authenticate, run: gh auth login -h github.com
				  - Error: HTTP 401 (https://api.github.com/)
			`),
		},
		{
			name: "no-refresh does not hint at expiry for an expired expiring token that fails with a non-401 error",
			opts: StatusOptions{NoRefresh: true},
			now:  time.Date(2000, 1, 3, 0, 0, 0, 0, time.UTC),
			cfgStubs: func(t *testing.T, c gh.Config) {
				past := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
				rtFuture := time.Date(2000, 1, 13, 0, 0, 0, 0, time.UTC)
				loginRefreshable(t, c, "github.com", "monalisa", "gho_stale", "ghr_abc", &past, &rtFuture)
			},
			httpStubs: func(reg *httpmock.Registry) {
				reg.Register(httpmock.REST("GET", ""), httpmock.StatusStringResponse(503, "Service Unavailable"))
			},
			wantErr: cmdutil.SilentError,
			wantErrOut: heredoc.Doc(`
				github.com
				  X Failed to log in to github.com account monalisa (GH_CONFIG_DIR/hosts.yml)
				  - Active account: true
				  - The token in GH_CONFIG_DIR/hosts.yml is invalid.
				  - To re-authenticate, run: gh auth refresh -h github.com
				  - To forget about this account, run: gh auth logout -h github.com -u monalisa
				  - Error: HTTP 503 (https://api.github.com/)
			`),
		},
		{
			name: "no-refresh reports an unexpired expiring token that fails as invalid",
			opts: StatusOptions{NoRefresh: true},
			now:  time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC),
			cfgStubs: func(t *testing.T, c gh.Config) {
				future := time.Date(2000, 1, 1, 8, 0, 0, 0, time.UTC)
				loginRefreshable(t, c, "github.com", "monalisa", "gho_revoked", "ghr_abc", &future, nil)
			},
			httpStubs: func(reg *httpmock.Registry) {
				reg.Register(httpmock.REST("GET", ""), httpmock.StatusStringResponse(401, "Bad credentials"))
			},
			wantErr: cmdutil.SilentError,
			wantErrOut: heredoc.Doc(`
				github.com
				  X Failed to log in to github.com account monalisa (GH_CONFIG_DIR/hosts.yml)
				  - Active account: true
				  - The token in GH_CONFIG_DIR/hosts.yml is invalid.
				  - To re-authenticate, run: gh auth refresh -h github.com
				  - To forget about this account, run: gh auth logout -h github.com -u monalisa
				  - Error: HTTP 401 (https://api.github.com/)
			`),
		},
		{
			name: "omits the refresh token expiry line when its lifetime is unknown",
			opts: StatusOptions{NoRefresh: true},
			now:  time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC),
			cfgStubs: func(t *testing.T, c gh.Config) {
				future := time.Date(2000, 1, 1, 8, 0, 0, 0, time.UTC)
				loginRefreshable(t, c, "github.com", "monalisa", "gho_fresh", "ghr_abc", &future, nil)
			},
			httpStubs: func(reg *httpmock.Registry) {
				reg.Register(
					httpmock.REST("GET", ""),
					httpmock.WithHeader(httpmock.ScopesResponder("repo,read:org"), "X-Oauth-Scopes", "repo, read:org"))
			},
			wantOut: heredoc.Doc(`
				github.com
				  ✓ Logged in to github.com account monalisa (GH_CONFIG_DIR/hosts.yml)
				  - Active account: true
				  - Git operations protocol: https
				  - Token: gho_*****
				  - Expiring token that gh refreshes automatically
				  - Token expires: 2000-01-01T08:00:00Z (in about 8 hours)
				  - Token scopes: 'repo', 'read:org'
			`),
		},
		{
			name: "rejected refresh token surfaces a clear error without a scope request",
			opts: StatusOptions{},
			cfgStubs: func(t *testing.T, c gh.Config) {
				past := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
				loginRefreshable(t, c, "github.com", "monalisa", "gho_stale", "ghr_abc", &past, nil)
				setRefresher(t, c, &ghmock.TokenRefresherMock{
					RefreshFunc: func(string, string) (gh.RefreshableCredential, error) {
						return gh.RefreshableCredential{}, fmt.Errorf("server rejected token: %w", gh.ErrRefreshTokenInvalid)
					},
				})
			},
			wantErr: cmdutil.SilentError,
			wantErrOut: heredoc.Doc(`
				github.com
				  X Refresh token for github.com account monalisa was rejected
				  - Active account: true
				  - The stored expiring credential was removed because its refresh token is no longer valid.
				  - To re-authenticate, run: gh auth login -h github.com
				  - Error: refresh token for github.com was rejected; the stored credential was removed
			`),
		},
		{
			name: "refreshed token that could not be stored surfaces the storage error",
			opts: StatusOptions{},
			cfgStubs: func(t *testing.T, c gh.Config) {
				past := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
				_, err := c.Authentication().(*config.AuthConfig).LoginRefreshable("github.com", "monalisa", gh.Credential{
					Token:        "gho_stale",
					RefreshToken: "ghr_abc",
					ExpiresAt:    &past,
				}, "https", true)
				require.NoError(t, err)
				setRefresher(t, c, &ghmock.TokenRefresherMock{
					RefreshFunc: func(string, string) (gh.RefreshableCredential, error) {
						// Fail the keyring write only after the preflight check, once the refresh token has been spent.
						keyring.MockInitWithError(errors.New("denied"))
						return gh.RefreshableCredential{AccessToken: "gho_new", RefreshToken: "ghr_new"}, nil
					},
				})
			},
			wantErr: cmdutil.SilentError,
			wantErrOut: heredoc.Doc(`
				github.com
				  X Could not store the refreshed token for github.com account monalisa
				  - Active account: true
				  - The stored expiring credential can no longer be refreshed.
				  - To re-authenticate, run: gh auth login -h github.com
				  - Error: refresh token is invalid or expired: the refreshed credential could not be stored: denied
			`),
		},
		{
			name:     "token from env",
			opts:     StatusOptions{},
			env:      map[string]string{"GH_TOKEN": "gho_abc123"},
			cfgStubs: func(t *testing.T, c gh.Config) {},
			httpStubs: func(reg *httpmock.Registry) {
				reg.Register(
					httpmock.REST("GET", ""),
					httpmock.ScopesResponder(""))
				reg.Register(
					httpmock.GraphQL(`query UserCurrent\b`),
					httpmock.StringResponse(`{"data":{"viewer":{"login":"monalisa"}}}`))
			},
			wantOut: heredoc.Doc(`
				github.com
				  ✓ Logged in to github.com account monalisa (GH_TOKEN)
				  - Active account: true
				  - Git operations protocol: https
				  - Token: gho_******
				  - Token scopes: none
			`),
		},
		{
			name: "server-to-server token",
			opts: StatusOptions{},
			cfgStubs: func(t *testing.T, c gh.Config) {
				login(t, c, "github.com", "monalisa", "ghs_abc123", "https")
			},
			httpStubs: func(reg *httpmock.Registry) {
				// mocks for HeaderHasMinimumScopes api requests to github.com
				reg.Register(
					httpmock.REST("GET", ""),
					httpmock.ScopesResponder(""))
			},
			wantOut: heredoc.Doc(`
				github.com
				  ✓ Logged in to github.com account monalisa (GH_CONFIG_DIR/hosts.yml)
				  - Active account: true
				  - Git operations protocol: https
				  - Token: ghs_******
			`),
		},
		{
			name: "PAT V2 token",
			opts: StatusOptions{},
			cfgStubs: func(t *testing.T, c gh.Config) {
				login(t, c, "github.com", "monalisa", "github_pat_abc_123456", "https")
			},
			httpStubs: func(reg *httpmock.Registry) {
				// mocks for HeaderHasMinimumScopes api requests to github.com
				reg.Register(
					httpmock.REST("GET", ""),
					httpmock.ScopesResponder(""))
			},
			wantOut: heredoc.Doc(`
				github.com
				  ✓ Logged in to github.com account monalisa (GH_CONFIG_DIR/hosts.yml)
				  - Active account: true
				  - Git operations protocol: https
				  - Token: github_pat_**********
			`),
		},
		{
			name: "show token",
			opts: StatusOptions{
				ShowToken: true,
			},
			cfgStubs: func(t *testing.T, c gh.Config) {
				login(t, c, "github.com", "monalisa", "gho_abc123", "https")
				login(t, c, "ghe.io", "monalisa-ghe", "gho_xyz456", "https")
			},
			httpStubs: func(reg *httpmock.Registry) {
				// mocks for HeaderHasMinimumScopes on a non-github.com host
				reg.Register(httpmock.REST("GET", "api/v3/"), httpmock.ScopesResponder("repo,read:org"))
				// mocks for HeaderHasMinimumScopes on github.com
				reg.Register(httpmock.REST("GET", ""), httpmock.ScopesResponder("repo,read:org"))
			},
			wantOut: heredoc.Doc(`
				github.com
				  ✓ Logged in to github.com account monalisa (GH_CONFIG_DIR/hosts.yml)
				  - Active account: true
				  - Git operations protocol: https
				  - Token: gho_abc123
				  - Token scopes: 'repo', 'read:org'

				ghe.io
				  ✓ Logged in to ghe.io account monalisa-ghe (GH_CONFIG_DIR/hosts.yml)
				  - Active account: true
				  - Git operations protocol: https
				  - Token: gho_xyz456
				  - Token scopes: 'repo', 'read:org'
			`),
		},
		{
			name: "missing hostname",
			opts: StatusOptions{
				Hostname: "github.example.com",
			},
			cfgStubs: func(t *testing.T, c gh.Config) {
				login(t, c, "github.com", "monalisa", "abc123", "https")
			},
			httpStubs:  func(reg *httpmock.Registry) {},
			wantErr:    cmdutil.SilentError,
			wantErrOut: "You are not logged into any accounts on github.example.com\n",
		},
		{
			name: "multiple accounts on a host",
			opts: StatusOptions{},
			cfgStubs: func(t *testing.T, c gh.Config) {
				login(t, c, "github.com", "monalisa", "gho_abc123", "https")
				login(t, c, "github.com", "monalisa-2", "gho_abc123", "https")
			},
			httpStubs: func(reg *httpmock.Registry) {
				reg.Register(httpmock.REST("GET", ""), httpmock.ScopesResponder("repo,read:org"))
				reg.Register(httpmock.REST("GET", ""), httpmock.ScopesResponder("repo,read:org,project:read"))
			},
			wantOut: heredoc.Doc(`
				github.com
				  ✓ Logged in to github.com account monalisa-2 (GH_CONFIG_DIR/hosts.yml)
				  - Active account: true
				  - Git operations protocol: https
				  - Token: gho_******
				  - Token scopes: 'repo', 'read:org'

				  ✓ Logged in to github.com account monalisa (GH_CONFIG_DIR/hosts.yml)
				  - Active account: false
				  - Git operations protocol: https
				  - Token: gho_******
				  - Token scopes: 'repo', 'read:org', 'project:read'
			`),
		},
		{
			name: "multiple hosts with multiple accounts with environment tokens and with errors",
			opts: StatusOptions{},
			env:  map[string]string{"GH_ENTERPRISE_TOKEN": "gho_abc123"}, // monalisa-ghe-2
			cfgStubs: func(t *testing.T, c gh.Config) {
				login(t, c, "github.com", "monalisa", "gho_def456", "https")
				login(t, c, "github.com", "monalisa-2", "gho_ghi789", "https")
				login(t, c, "ghe.io", "monalisa-ghe", "gho_xyz123", "ssh")
			},
			httpStubs: func(reg *httpmock.Registry) {
				// Get scopes for monalisa-2
				reg.Register(httpmock.REST("GET", ""), httpmock.ScopesResponder("repo,read:org"))
				// Get scopes for monalisa
				reg.Register(httpmock.REST("GET", ""), httpmock.ScopesResponder("repo"))
				// Get scopes for monalisa-ghe-2
				reg.Register(httpmock.REST("GET", "api/v3/"), httpmock.ScopesResponder("repo,read:org"))
				// Error getting scopes for monalisa-ghe
				reg.Register(httpmock.REST("GET", "api/v3/"), httpmock.StatusStringResponse(404, "{}"))
				// Get username for monalisa-ghe-2
				reg.Register(
					httpmock.GraphQL(`query UserCurrent\b`),
					httpmock.StringResponse(`{"data":{"viewer":{"login":"monalisa-ghe-2"}}}`))
			},
			wantErr: cmdutil.SilentError,
			wantErrOut: heredoc.Doc(`
				github.com
				  ✓ Logged in to github.com account monalisa-2 (GH_CONFIG_DIR/hosts.yml)
				  - Active account: true
				  - Git operations protocol: https
				  - Token: gho_******
				  - Token scopes: 'repo', 'read:org'

				  ✓ Logged in to github.com account monalisa (GH_CONFIG_DIR/hosts.yml)
				  - Active account: false
				  - Git operations protocol: https
				  - Token: gho_******
				  - Token scopes: 'repo'
				  ! Missing required token scopes: 'read:org'
				  - To request missing scopes, run: gh auth refresh -h github.com

				ghe.io
				  ✓ Logged in to ghe.io account monalisa-ghe-2 (GH_ENTERPRISE_TOKEN)
				  - Active account: true
				  - Git operations protocol: ssh
				  - Token: gho_******
				  - Token scopes: 'repo', 'read:org'

				  X Failed to log in to ghe.io account monalisa-ghe (GH_CONFIG_DIR/hosts.yml)
				  - Active account: false
				  - The token in GH_CONFIG_DIR/hosts.yml is invalid.
				  - To re-authenticate, run: gh auth refresh -h ghe.io
				  - To forget about this account, run: gh auth logout -h ghe.io -u monalisa-ghe
				  - Error: HTTP 404 (https://ghe.io/api/v3/)
			`),
		},
		{
			name: "multiple accounts on a host, only active users",
			opts: StatusOptions{
				Active: true,
			},
			cfgStubs: func(t *testing.T, c gh.Config) {
				login(t, c, "github.com", "monalisa", "gho_abc123", "https")
				login(t, c, "github.com", "monalisa-2", "gho_abc123", "https")
			},
			httpStubs: func(reg *httpmock.Registry) {
				reg.Register(httpmock.REST("GET", ""), httpmock.ScopesResponder("repo,read:org"))
			},
			wantOut: heredoc.Doc(`
				github.com
				  ✓ Logged in to github.com account monalisa-2 (GH_CONFIG_DIR/hosts.yml)
				  - Active account: true
				  - Git operations protocol: https
				  - Token: gho_******
				  - Token scopes: 'repo', 'read:org'
			`),
		},
		{
			name: "multiple hosts with multiple accounts, only active users",
			opts: StatusOptions{
				Active: true,
			},
			cfgStubs: func(t *testing.T, c gh.Config) {
				login(t, c, "github.com", "monalisa", "gho_abc123", "https")
				login(t, c, "github.com", "monalisa-2", "gho_abc123", "https")
				login(t, c, "ghe.io", "monalisa-ghe", "gho_abc123", "ssh")
				login(t, c, "ghe.io", "monalisa-ghe-2", "gho_abc123", "ssh")
			},
			httpStubs: func(reg *httpmock.Registry) {
				// Get scopes for monalisa-2
				reg.Register(httpmock.REST("GET", ""), httpmock.ScopesResponder("repo,read:org"))
				// Get scopes for monalisa-ghe-2
				reg.Register(httpmock.REST("GET", "api/v3/"), httpmock.ScopesResponder("repo,read:org"))
			},
			wantOut: heredoc.Doc(`
				github.com
				  ✓ Logged in to github.com account monalisa-2 (GH_CONFIG_DIR/hosts.yml)
				  - Active account: true
				  - Git operations protocol: https
				  - Token: gho_******
				  - Token scopes: 'repo', 'read:org'

				ghe.io
				  ✓ Logged in to ghe.io account monalisa-ghe-2 (GH_CONFIG_DIR/hosts.yml)
				  - Active account: true
				  - Git operations protocol: ssh
				  - Token: gho_******
				  - Token scopes: 'repo', 'read:org'
			`),
		},
		{
			name: "multiple hosts with multiple accounts, only active users with errors",
			opts: StatusOptions{
				Active: true,
			},
			cfgStubs: func(t *testing.T, c gh.Config) {
				login(t, c, "github.com", "monalisa", "gho_abc123", "https")
				login(t, c, "github.com", "monalisa-2", "gho_abc123", "https")
				login(t, c, "ghe.io", "monalisa-ghe", "gho_abc123", "ssh")
				login(t, c, "ghe.io", "monalisa-ghe-2", "gho_abc123", "ssh")
			},
			httpStubs: func(reg *httpmock.Registry) {
				// Get scopes for monalisa-2
				reg.Register(httpmock.REST("GET", ""), httpmock.ScopesResponder("repo,read:org"))
				// Error getting scopes for monalisa-ghe-2
				reg.Register(httpmock.REST("GET", "api/v3/"), httpmock.StatusStringResponse(404, "{}"))
			},
			wantErr: cmdutil.SilentError,
			wantErrOut: heredoc.Doc(`
				github.com
				  ✓ Logged in to github.com account monalisa-2 (GH_CONFIG_DIR/hosts.yml)
				  - Active account: true
				  - Git operations protocol: https
				  - Token: gho_******
				  - Token scopes: 'repo', 'read:org'

				ghe.io
				  X Failed to log in to ghe.io account monalisa-ghe-2 (GH_CONFIG_DIR/hosts.yml)
				  - Active account: true
				  - The token in GH_CONFIG_DIR/hosts.yml is invalid.
				  - To re-authenticate, run: gh auth refresh -h ghe.io
				  - To forget about this account, run: gh auth logout -h ghe.io -u monalisa-ghe-2
				  - Error: HTTP 404 (https://ghe.io/api/v3/)
			`),
		},
		{
			name:       "json, no tokens",
			opts:       StatusOptions{},
			jsonFields: []string{"hosts"},
			wantOut:    "{\"hosts\":{}}\n",
			wantErrOut: "You are not logged into any GitHub hosts. To log in, run: gh auth login\n",
			wantErr:    nil, // should not return error in machine-readable mode
		},
		{
			name: "json, no token for given --hostname",
			opts: StatusOptions{
				Hostname: "foo.com",
			},
			jsonFields: []string{"hosts"},
			cfgStubs: func(t *testing.T, c gh.Config) {
				login(t, c, "github.com", "monalisa", "gho_abc123", "https")
			},
			wantOut:    "{\"hosts\":{}}\n",
			wantErrOut: "You are not logged into any accounts on foo.com\n",
			wantErr:    nil, // should not return error in machine-readable mode
		},
		{
			name:       "json, all valid tokens",
			opts:       StatusOptions{},
			jsonFields: []string{"hosts"},
			cfgStubs: func(t *testing.T, c gh.Config) {
				login(t, c, "github.com", "monalisa", "gho_abc123", "https")
				login(t, c, "github.com", "monalisa2", "gho_abc123", "https")
				login(t, c, "ghe.io", "monalisa-ghe", "gho_abc123", "https")
			},
			httpStubs: func(reg *httpmock.Registry) {
				// mock for HeaderHasMinimumScopes api requests to github.com
				reg.Register(
					httpmock.REST("GET", ""),
					httpmock.WithHeader(httpmock.ScopesResponder("repo,read:org"), "X-Oauth-Scopes", "repo, read:org"))
				reg.Register(
					httpmock.REST("GET", ""),
					httpmock.WithHeader(httpmock.ScopesResponder("repo,read:org"), "X-Oauth-Scopes", "repo, read:org"))

				// mock for HeaderHasMinimumScopes api requests to a non-github.com host
				reg.Register(
					httpmock.REST("GET", "api/v3/"),
					httpmock.WithHeader(httpmock.ScopesResponder("repo,read:org"), "X-Oauth-Scopes", "repo, read:org"))
			},
			wantOut: `{"hosts":{"ghe.io":[{"state":"success","active":true,"host":"ghe.io","login":"monalisa-ghe","tokenSource":"GH_CONFIG_DIR/hosts.yml","scopes":"repo, read:org","gitProtocol":"https"}],"github.com":[{"state":"success","active":true,"host":"github.com","login":"monalisa2","tokenSource":"GH_CONFIG_DIR/hosts.yml","scopes":"repo, read:org","gitProtocol":"https"},{"state":"success","active":false,"host":"github.com","login":"monalisa","tokenSource":"GH_CONFIG_DIR/hosts.yml","scopes":"repo, read:org","gitProtocol":"https"}]}}` + "\n",
		},
		{
			name:       "json, refreshable token",
			opts:       StatusOptions{},
			jsonFields: []string{"hosts"},
			cfgStubs: func(t *testing.T, c gh.Config) {
				future := time.Date(2099, 1, 2, 3, 4, 5, 0, time.UTC)
				rtFuture := time.Date(2099, 6, 7, 8, 9, 10, 0, time.UTC)
				authCfg := c.Authentication().(*config.AuthConfig)
				_, err := authCfg.LoginRefreshable("github.com", "monalisa", gh.Credential{
					Token:                 "gho_abc123",
					RefreshToken:          "ghr_abc",
					ExpiresAt:             &future,
					RefreshTokenExpiresAt: &rtFuture,
				}, "https", false)
				require.NoError(t, err)
			},
			httpStubs: func(reg *httpmock.Registry) {
				reg.Register(
					httpmock.REST("GET", ""),
					httpmock.WithHeader(httpmock.ScopesResponder("repo,read:org"), "X-Oauth-Scopes", "repo, read:org"))
			},
			wantOut: `{"hosts":{"github.com":[{"state":"success","active":true,"host":"github.com","login":"monalisa","tokenSource":"GH_CONFIG_DIR/hosts.yml","scopes":"repo, read:org","gitProtocol":"https","refreshable":true,"tokenExpiresAt":"2099-01-02T03:04:05Z","refreshTokenExpiresAt":"2099-06-07T08:09:10Z"}]}}` + "\n",
		},
		{
			name:       "json, refreshable token with unknown refresh token expiry",
			opts:       StatusOptions{},
			jsonFields: []string{"hosts"},
			cfgStubs: func(t *testing.T, c gh.Config) {
				future := time.Date(2099, 1, 2, 3, 4, 5, 0, time.UTC)
				loginRefreshable(t, c, "github.com", "monalisa", "gho_abc123", "ghr_abc", &future, nil)
			},
			httpStubs: func(reg *httpmock.Registry) {
				reg.Register(
					httpmock.REST("GET", ""),
					httpmock.WithHeader(httpmock.ScopesResponder("repo,read:org"), "X-Oauth-Scopes", "repo, read:org"))
			},
			wantOut: `{"hosts":{"github.com":[{"state":"success","active":true,"host":"github.com","login":"monalisa","tokenSource":"GH_CONFIG_DIR/hosts.yml","scopes":"repo, read:org","gitProtocol":"https","refreshable":true,"tokenExpiresAt":"2099-01-02T03:04:05Z"}]}}` + "\n",
		},
		{
			name: "json, all valid tokens with hostname",
			opts: StatusOptions{
				Hostname: "github.com",
			},
			jsonFields: []string{"hosts"},
			cfgStubs: func(t *testing.T, c gh.Config) {
				login(t, c, "github.com", "monalisa", "gho_abc123", "https")
				login(t, c, "github.com", "monalisa2", "gho_abc123", "https")
				login(t, c, "ghe.io", "monalisa-ghe", "gho_abc123", "https")
			},
			httpStubs: func(reg *httpmock.Registry) {
				// mocks for HeaderHasMinimumScopes api requests to github.com
				reg.Register(
					httpmock.REST("GET", ""),
					httpmock.WithHeader(httpmock.ScopesResponder("repo,read:org"), "X-Oauth-Scopes", "repo, read:org"))
				reg.Register(
					httpmock.REST("GET", ""),
					httpmock.WithHeader(httpmock.ScopesResponder("repo,read:org"), "X-Oauth-Scopes", "repo, read:org"))
			},
			wantOut: `{"hosts":{"github.com":[{"state":"success","active":true,"host":"github.com","login":"monalisa2","tokenSource":"GH_CONFIG_DIR/hosts.yml","scopes":"repo, read:org","gitProtocol":"https"},{"state":"success","active":false,"host":"github.com","login":"monalisa","tokenSource":"GH_CONFIG_DIR/hosts.yml","scopes":"repo, read:org","gitProtocol":"https"}]}}` + "\n",
		},
		{
			name: "json, all valid tokens with active",
			opts: StatusOptions{
				Active: true,
			},
			jsonFields: []string{"hosts"},
			cfgStubs: func(t *testing.T, c gh.Config) {
				login(t, c, "github.com", "monalisa", "gho_abc123", "https")
				login(t, c, "github.com", "monalisa2", "gho_abc123", "https")
				login(t, c, "ghe.io", "monalisa-ghe", "gho_abc123", "https")
			},
			httpStubs: func(reg *httpmock.Registry) {
				// mocks for HeaderHasMinimumScopes api requests to github.com
				reg.Register(
					httpmock.REST("GET", ""),
					httpmock.WithHeader(httpmock.ScopesResponder("repo,read:org"), "X-Oauth-Scopes", "repo, read:org"))
				reg.Register(
					httpmock.REST("GET", "api/v3/"),
					httpmock.WithHeader(httpmock.ScopesResponder("repo,read:org"), "X-Oauth-Scopes", "repo, read:org"))
			},
			wantOut: `{"hosts":{"ghe.io":[{"state":"success","active":true,"host":"ghe.io","login":"monalisa-ghe","tokenSource":"GH_CONFIG_DIR/hosts.yml","scopes":"repo, read:org","gitProtocol":"https"}],"github.com":[{"state":"success","active":true,"host":"github.com","login":"monalisa2","tokenSource":"GH_CONFIG_DIR/hosts.yml","scopes":"repo, read:org","gitProtocol":"https"}]}}` + "\n",
		},
		{
			name:       "json, token from env",
			opts:       StatusOptions{},
			jsonFields: []string{"hosts"},
			env:        map[string]string{"GH_TOKEN": "gho_abc123"},
			httpStubs: func(reg *httpmock.Registry) {
				reg.Register(
					httpmock.REST("GET", ""),
					httpmock.ScopesResponder(""))
				reg.Register(
					httpmock.GraphQL(`query UserCurrent\b`),
					httpmock.StringResponse(`{"data":{"viewer":{"login":"monalisa"}}}`))
			},
			wantOut: `{"hosts":{"github.com":[{"state":"success","active":true,"host":"github.com","login":"monalisa","tokenSource":"GH_TOKEN","gitProtocol":"https"}]}}` + "\n",
		},
		{
			name:       "json, bad token",
			opts:       StatusOptions{},
			jsonFields: []string{"hosts"},
			cfgStubs: func(t *testing.T, c gh.Config) {
				login(t, c, "ghe.io", "monalisa-ghe", "gho_abc123", "https")
			},
			httpStubs: func(reg *httpmock.Registry) {
				// mock for HeaderHasMinimumScopes api requests to a non-github.com host
				reg.Register(httpmock.REST("GET", "api/v3/"), httpmock.StatusStringResponse(400, "no bueno"))
			},
			wantOut: `{"hosts":{"ghe.io":[{"state":"error","error":"HTTP 400 (https://ghe.io/api/v3/)","active":true,"host":"ghe.io","login":"monalisa-ghe","tokenSource":"GH_CONFIG_DIR/hosts.yml","gitProtocol":"https"}]}}` + "\n",
			wantErr: nil, // should not return error in machine-readable mode
		},
		{
			name:       "json, bad token from env",
			opts:       StatusOptions{},
			jsonFields: []string{"hosts"},
			env:        map[string]string{"GH_TOKEN": "gho_abc123"},
			httpStubs: func(reg *httpmock.Registry) {
				// mock for HeaderHasMinimumScopes api requests to a non-github.com host
				reg.Register(
					httpmock.GraphQL(`query UserCurrent\b`),
					httpmock.StatusStringResponse(400, `no bueno`))
			},
			wantOut: `{"hosts":{"github.com":[{"state":"error","error":"non-200 OK status code:  body: \"no bueno\"","active":true,"host":"github.com","login":"","tokenSource":"GH_TOKEN","gitProtocol":"https"}]}}` + "\n",
			wantErr: nil, // should not return error in machine-readable mode
		},
		{
			name: "json, timeout error",
			opts: StatusOptions{
				Hostname: "github.com",
			},
			jsonFields: []string{"hosts"},
			cfgStubs: func(t *testing.T, c gh.Config) {
				login(t, c, "github.com", "monalisa", "abc123", "https")
			},
			httpStubs: func(reg *httpmock.Registry) {
				reg.Register(httpmock.REST("GET", ""), func(req *http.Request) (*http.Response, error) {
					// timeout error
					return nil, context.DeadlineExceeded
				})
			},
			wantOut: `{"hosts":{"github.com":[{"state":"timeout","error":"Get \"https://api.github.com/\": context deadline exceeded","active":true,"host":"github.com","login":"monalisa","tokenSource":"GH_CONFIG_DIR/hosts.yml","gitProtocol":"https"}]}}` + "\n",
			wantErr: nil, // should not return error in machine-readable mode
		},
		{
			name: "json, rejected refresh token",
			opts: StatusOptions{
				Hostname: "github.com",
			},
			jsonFields: []string{"hosts"},
			cfgStubs: func(t *testing.T, c gh.Config) {
				past := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
				loginRefreshable(t, c, "github.com", "monalisa", "gho_stale", "ghr_abc", &past, nil)
				setRefresher(t, c, &ghmock.TokenRefresherMock{
					RefreshFunc: func(string, string) (gh.RefreshableCredential, error) {
						return gh.RefreshableCredential{}, fmt.Errorf("server rejected token: %w", gh.ErrRefreshTokenInvalid)
					},
				})
			},
			wantOut: `{"hosts":{"github.com":[{"state":"refresh_expired","error":"refresh token for github.com was rejected; the stored credential was removed","active":true,"host":"github.com","login":"monalisa","tokenSource":"","gitProtocol":"https"}]}}` + "\n",
			wantErr: nil, // should not return error in machine-readable mode
		},
		{
			name: "json, with show token",
			opts: StatusOptions{
				Hostname:  "github.com",
				ShowToken: true,
			},
			jsonFields: []string{"hosts"},
			cfgStubs: func(t *testing.T, c gh.Config) {
				login(t, c, "github.com", "monalisa", "abc123", "https")
			},
			httpStubs: func(reg *httpmock.Registry) {
				// mocks for HeaderHasMinimumScopes api requests to github.com
				reg.Register(
					httpmock.REST("GET", ""),
					httpmock.WithHeader(httpmock.ScopesResponder("repo,read:org"), "X-Oauth-Scopes", "repo, read:org"))
			},
			wantOut: `{"hosts":{"github.com":[{"state":"success","active":true,"host":"github.com","login":"monalisa","tokenSource":"GH_CONFIG_DIR/hosts.yml","token":"abc123","scopes":"repo, read:org","gitProtocol":"https"}]}}` + "\n",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if !tt.now.IsZero() {
				timeNow = func() time.Time { return tt.now }
				t.Cleanup(func() { timeNow = time.Now })
			}
			ios, _, stdout, stderr := iostreams.Test()
			ios.SetStdinTTY(true)
			ios.SetStderrTTY(true)
			ios.SetStdoutTTY(true)
			tt.opts.IO = ios

			cfg, _ := config.NewIsolatedTestConfig(t, "")
			if tt.cfgStubs != nil {
				tt.cfgStubs(t, cfg)
			}
			tt.opts.Config = func() (gh.Config, error) {
				return cfg, nil
			}

			reg := &httpmock.Registry{}
			defer reg.Verify(t)
			tt.opts.HttpClient = func() (*http.Client, error) {
				return &http.Client{Transport: reg}, nil
			}
			if tt.httpStubs != nil {
				tt.httpStubs(reg)
			}

			if tt.jsonFields != nil {
				jsonExporter := cmdutil.NewJSONExporter()
				jsonExporter.SetFields(tt.jsonFields)
				tt.opts.Exporter = jsonExporter
			}

			for k, v := range tt.env {
				t.Setenv(k, v)
			}

			err := statusRun(&tt.opts)
			if tt.wantErr != nil {
				require.Equal(t, err, tt.wantErr)
			} else {
				require.NoError(t, err)
			}

			output := replaceAll(stdout.String(), config.ConfigDir()+string(filepath.Separator), "GH_CONFIG_DIR/")
			errorOutput := replaceAll(stderr.String(), config.ConfigDir()+string(filepath.Separator), "GH_CONFIG_DIR/")

			require.Equal(t, tt.wantErrOut, errorOutput)
			require.Equal(t, tt.wantOut, output)
		})
	}
}

func Test_statusRun_errorDiagnostic(t *testing.T) {
	tests := []struct {
		name      string
		responder httpmock.Responder
		wantError string
	}{
		{
			name:      "unauthorized",
			responder: httpmock.StatusStringResponse(401, "Bad credentials"),
			wantError: `non-200 OK status code:  body: "Bad credentials"`,
		},
		{
			name:      "rate limit",
			responder: httpmock.StatusStringResponse(403, "API rate limit exceeded"),
			wantError: `non-200 OK status code:  body: "API rate limit exceeded"`,
		},
		{
			name:      "server error",
			responder: httpmock.StatusStringResponse(503, "Service Unavailable"),
			wantError: `non-200 OK status code:  body: "Service Unavailable"`,
		},
		{
			name: "network error",
			responder: func(*http.Request) (*http.Response, error) {
				return nil, fmt.Errorf("dial tcp: no such host")
			},
			wantError: `Post "https://api.github.com/graphql": dial tcp: no such host`,
		},
		{
			name:      "GraphQL rate limit",
			responder: httpmock.StringResponse(`{"errors":[{"type":"RATE_LIMIT","message":"API rate limit exceeded"}]}`),
			wantError: "GraphQL: API rate limit exceeded",
		},
	}

	for _, tt := range tests {
		for _, stderrTTY := range []bool{false, true} {
			for _, stdoutTTY := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/stderrTTY=%t/stdoutTTY=%t", tt.name, stderrTTY, stdoutTTY), func(t *testing.T) {
					cfg, _ := config.NewIsolatedTestConfig(t, "")
					t.Setenv("GH_TOKEN", "gho_abc123")
					ios, _, stdout, stderr := iostreams.Test()
					ios.SetStdinTTY(false)
					ios.SetStdoutTTY(stdoutTTY)
					ios.SetStderrTTY(stderrTTY)
					reg := &httpmock.Registry{}
					defer reg.Verify(t)
					reg.Register(httpmock.GraphQL(`query UserCurrent\b`), tt.responder)
					opts := &StatusOptions{
						IO:     ios,
						Config: func() (gh.Config, error) { return cfg, nil },
						HttpClient: func() (*http.Client, error) {
							return &http.Client{Transport: reg}, nil
						},
					}

					require.ErrorIs(t, statusRun(opts), cmdutil.SilentError)
					assert.Empty(t, stdout.String())
					wantErrOut := heredoc.Doc(`
						github.com
						  X Failed to log in to github.com using token (GH_TOKEN)
						  - Active account: true
						  - The token in GH_TOKEN is invalid.
					`)
					wantErrOut += fmt.Sprintf("  - Error: %s\n", tt.wantError)
					assert.Equal(t, wantErrOut, stderr.String())
				})
			}
		}
	}
}

func login(t *testing.T, c gh.Config, hostname, username, token, protocol string) {
	t.Helper()
	_, err := c.Authentication().Login(hostname, username, token, protocol, false)
	require.NoError(t, err)
}

func loginRefreshable(t *testing.T, c gh.Config, hostname, username, accessToken, refreshToken string, expiresAt, refreshTokenExpiresAt *time.Time) {
	t.Helper()
	authCfg := c.Authentication().(*config.AuthConfig)
	_, err := authCfg.LoginRefreshable(hostname, username, gh.Credential{
		Token:                 accessToken,
		RefreshToken:          refreshToken,
		ExpiresAt:             expiresAt,
		RefreshTokenExpiresAt: refreshTokenExpiresAt,
	}, "https", false)
	require.NoError(t, err)
}

func setRefresher(t *testing.T, c gh.Config, r gh.TokenRefresher) {
	t.Helper()
	c.Authentication().(*config.AuthConfig).SetTokenRefresher(r)
}

// replaceAll replaces all instances of old with new in s, as well as all instances
// of the JSON-escaped version of old with the JSON-escaped version of new.
// This is because when the test is run on Windows the paths will have backslashes
// escaped in JSON and a simple strings.ReplaceAll won't catch them.
func replaceAll(s string, old string, new string) string {
	jsonEscapedOld, _ := json.Marshal(old)
	jsonEscapedOld = jsonEscapedOld[1 : len(jsonEscapedOld)-1]

	jsonEscapedNew, _ := json.Marshal(new)
	jsonEscapedNew = jsonEscapedNew[1 : len(jsonEscapedNew)-1]

	replaced := strings.ReplaceAll(s, string(jsonEscapedOld), string(jsonEscapedNew))
	replaced = strings.ReplaceAll(replaced, old, new)
	return replaced
}

func TestMaskToken(t *testing.T) {
	tests := []struct {
		name  string
		token string
		want  string
	}{
		{
			name:  "empty token",
			token: "",
			want:  "",
		},
		{
			name:  "classic personal access token",
			token: "ghp_abc123",
			want:  "ghp_******",
		},
		{
			name:  "oauth token",
			token: "gho_abc123",
			want:  "gho_******",
		},
		{
			name:  "user-to-server token",
			token: "ghu_abc123",
			want:  "ghu_******",
		},
		{
			name:  "server-to-server token",
			token: "ghs_abc123",
			want:  "ghs_******",
		},
		{
			name:  "refresh token",
			token: "ghr_abc123",
			want:  "ghr_******",
		},
		{
			name:  "fine-grained personal access token with internal underscore",
			token: "github_pat_abc_123456",
			want:  "github_pat_**********",
		},
		{
			name:  "token with multiple internal underscores masks everything after prefix",
			token: "ghs_aaa_bbb_ccc",
			want:  "ghs_***********",
		},
		{
			name:  "unknown prefix is fully masked",
			token: "unknown_abc123",
			want:  "**************",
		},
		{
			name:  "token without underscore is fully masked",
			token: "abc123",
			want:  "******",
		},
		{
			name:  "token equal to known prefix has nothing to mask",
			token: "gho_",
			want:  "gho_",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, maskToken(tt.token))
		})
	}
}
