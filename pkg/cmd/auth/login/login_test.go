package login

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/MakeNowJust/heredoc"
	"github.com/cli/cli/v2/git"
	"github.com/cli/cli/v2/internal/authflow"
	"github.com/cli/cli/v2/internal/browser"
	"github.com/cli/cli/v2/internal/config"
	"github.com/cli/cli/v2/internal/gh"
	"github.com/cli/cli/v2/internal/prompter"
	"github.com/cli/cli/v2/internal/run"
	"github.com/cli/cli/v2/pkg/cmd/auth/shared/gitcredentials"
	"github.com/cli/cli/v2/pkg/cmdutil"
	"github.com/cli/cli/v2/pkg/httpmock"
	"github.com/cli/cli/v2/pkg/iostreams"
	"github.com/google/shlex"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func stubHomeDir(t *testing.T, dir string) {
	homeEnv := "HOME"
	switch runtime.GOOS {
	case "windows":
		homeEnv = "USERPROFILE"
	case "plan9":
		homeEnv = "home"
	}
	t.Setenv(homeEnv, dir)
}

func Test_NewCmdLogin(t *testing.T) {
	const expiringDeprecation = "Flag --expiring has been deprecated, expiring credentials are now the default; use `--no-expiring` to opt out\n"

	tests := []struct {
		name        string
		cli         string
		stdin       string
		stdinTTY    bool
		defaultHost string
		wants       LoginOptions
		wantsErr    bool
		wantStderr  string
	}{
		{
			name:  "nontty, with-token",
			stdin: "abc123\n",
			cli:   "--with-token",
			wants: LoginOptions{
				Hostname: "github.com",
				Token:    "abc123",
			},
		},
		{
			name:        "nontty, with-token, enterprise default host",
			stdin:       "abc123\n",
			cli:         "--with-token",
			defaultHost: "git.example.com",
			wants: LoginOptions{
				Hostname: "git.example.com",
				Token:    "abc123",
			},
		},
		{
			name:     "tty, with-token",
			stdinTTY: true,
			stdin:    "def456",
			cli:      "--with-token",
			wants: LoginOptions{
				Hostname: "github.com",
				Token:    "def456",
			},
		},
		{
			name:     "nontty, hostname",
			stdinTTY: false,
			cli:      "--hostname claire.redfield",
			wants: LoginOptions{
				Hostname: "claire.redfield",
				Token:    "",
			},
		},
		{
			name:     "nontty",
			stdinTTY: false,
			cli:      "",
			wants: LoginOptions{
				Hostname: "github.com",
				Token:    "",
			},
		},
		{
			name:  "nontty, with-token, hostname",
			cli:   "--hostname claire.redfield --with-token",
			stdin: "abc123\n",
			wants: LoginOptions{
				Hostname: "claire.redfield",
				Token:    "abc123",
			},
		},
		{
			name:     "tty, with-token, hostname",
			stdinTTY: true,
			stdin:    "ghi789",
			cli:      "--with-token --hostname brad.vickers",
			wants: LoginOptions{
				Hostname: "brad.vickers",
				Token:    "ghi789",
			},
		},
		{
			name:     "tty, hostname",
			stdinTTY: true,
			cli:      "--hostname barry.burton",
			wants: LoginOptions{
				Hostname:    "barry.burton",
				Token:       "",
				Interactive: true,
			},
		},
		{
			name:     "tty",
			stdinTTY: true,
			cli:      "",
			wants: LoginOptions{
				Hostname:    "",
				Token:       "",
				Interactive: true,
			},
		},
		{
			name:     "tty web and clipboard",
			stdinTTY: true,
			cli:      "--web --clipboard",
			wants: LoginOptions{
				Hostname:    "github.com",
				Web:         true,
				Interactive: true,
				Clipboard:   new(true),
			},
		},
		{
			name: "nontty web and clipboard",
			cli:  "--web --clipboard",
			wants: LoginOptions{
				Hostname:  "github.com",
				Web:       true,
				Clipboard: new(true),
			},
		},
		{
			name: "nontty web and clipboard disabled",
			cli:  "--web --clipboard=false",
			wants: LoginOptions{
				Hostname:  "github.com",
				Web:       true,
				Clipboard: new(false),
			},
		},
		{
			name: "nontty expiring",
			cli:  "--expiring",
			wants: LoginOptions{
				Hostname: "github.com",
			},
			wantStderr: expiringDeprecation,
		},
		{
			name: "nontty deprecated expiring=false is ignored",
			cli:  "--expiring=false",
			wants: LoginOptions{
				Hostname: "github.com",
			},
			wantStderr: expiringDeprecation,
		},
		{
			name: "nontty no-expiring",
			cli:  "--no-expiring",
			wants: LoginOptions{
				Hostname: "github.com",
				Expiring: new(false),
			},
		},
		{
			name: "nontty no-expiring=false",
			cli:  "--no-expiring=false",
			wants: LoginOptions{
				Hostname: "github.com",
				Expiring: new(true),
			},
		},
		{
			name: "deprecated expiring does not override no-expiring",
			cli:  "--no-expiring --expiring",
			wants: LoginOptions{
				Hostname: "github.com",
				Expiring: new(false),
			},
			wantStderr: expiringDeprecation,
		},
		{
			name: "deprecated expiring=false does not override no-expiring=false",
			cli:  "--expiring=false --no-expiring=false",
			wants: LoginOptions{
				Hostname: "github.com",
				Expiring: new(true),
			},
			wantStderr: expiringDeprecation,
		},
		{
			name:     "tty web",
			stdinTTY: true,
			cli:      "--web",
			wants: LoginOptions{
				Hostname:    "github.com",
				Web:         true,
				Interactive: true,
			},
		},
		{
			name: "nontty web",
			cli:  "--web",
			wants: LoginOptions{
				Hostname: "github.com",
				Web:      true,
			},
		},
		{
			name:     "web and with-token",
			cli:      "--web --with-token",
			wantsErr: true,
		},
		{
			name:     "deprecated expiring and with-token",
			cli:      "--expiring --with-token",
			wantsErr: true,
		},
		{
			name:  "deprecated expiring=false and with-token",
			cli:   "--expiring=false --with-token",
			stdin: "abc123\n",
			wants: LoginOptions{
				Hostname: "github.com",
				Token:    "abc123",
			},
			wantStderr: expiringDeprecation,
		},
		{
			name:     "no-expiring=false and with-token",
			cli:      "--no-expiring=false --with-token",
			wantsErr: true,
		},
		{
			name:  "no-expiring and with-token",
			cli:   "--no-expiring --with-token",
			stdin: "abc123\n",
			wants: LoginOptions{
				Hostname: "github.com",
				Token:    "abc123",
				Expiring: new(false),
			},
		},
		{
			name:     "tty one scope",
			stdinTTY: true,
			cli:      "--scopes repo:invite",
			wants: LoginOptions{
				Hostname:    "",
				Scopes:      []string{"repo:invite"},
				Token:       "",
				Interactive: true,
			},
		},
		{
			name:     "tty scopes",
			stdinTTY: true,
			cli:      "--scopes repo:invite,read:public_key",
			wants: LoginOptions{
				Hostname:    "",
				Scopes:      []string{"repo:invite", "read:public_key"},
				Token:       "",
				Interactive: true,
			},
		},
		{
			name:     "tty secure-storage",
			stdinTTY: true,
			cli:      "--secure-storage",
			wants: LoginOptions{
				Interactive: true,
			},
		},
		{
			name: "nontty secure-storage",
			cli:  "--secure-storage",
			wants: LoginOptions{
				Hostname: "github.com",
			},
		},
		{
			name:     "tty insecure-storage",
			stdinTTY: true,
			cli:      "--insecure-storage",
			wants: LoginOptions{
				Interactive:     true,
				InsecureStorage: true,
			},
		},
		{
			name: "nontty insecure-storage",
			cli:  "--insecure-storage",
			wants: LoginOptions{
				Hostname:        "github.com",
				InsecureStorage: true,
			},
		},
		{
			name:     "tty skip-ssh-key",
			stdinTTY: true,
			cli:      "--skip-ssh-key",
			wants: LoginOptions{
				SkipSSHKeyPrompt: true,
				Interactive:      true,
			},
		},
		{
			name: "nontty skip-ssh-key",
			cli:  "--skip-ssh-key",
			wants: LoginOptions{
				Hostname:         "github.com",
				SkipSSHKeyPrompt: true,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Make sure there is a default host set so that
			// the local configuration file never read from.
			if tt.defaultHost == "" {
				tt.defaultHost = "github.com"
			}
			t.Setenv("GH_HOST", tt.defaultHost)

			ios, stdin, _, _ := iostreams.Test()
			f := &cmdutil.Factory{
				IOStreams: ios,
			}

			ios.SetStdoutTTY(true)
			ios.SetStdinTTY(tt.stdinTTY)
			if tt.stdin != "" {
				stdin.WriteString(tt.stdin)
			}

			argv, err := shlex.Split(tt.cli)
			require.NoError(t, err)

			var gotOpts *LoginOptions
			cmd := NewCmdLogin(f, nil, func(opts *LoginOptions) error {
				gotOpts = opts
				return nil
			})
			// TODO cobra hack-around
			cmd.Flags().BoolP("help", "x", false, "")

			cmd.SetArgs(argv)
			cmd.SetIn(&bytes.Buffer{})
			stderr := &bytes.Buffer{}
			cmd.SetOut(stderr)
			cmd.SetErr(stderr)

			_, err = cmd.ExecuteC()
			if tt.wantsErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)

			assert.Equal(t, tt.wants.Token, gotOpts.Token)
			assert.Equal(t, tt.wants.Hostname, gotOpts.Hostname)
			assert.Equal(t, tt.wants.Web, gotOpts.Web)
			assert.Equal(t, tt.wants.Interactive, gotOpts.Interactive)
			assert.Equal(t, tt.wants.Scopes, gotOpts.Scopes)
			assert.Equal(t, tt.wants.Clipboard, gotOpts.Clipboard)
			assert.Equal(t, tt.wants.Expiring, gotOpts.Expiring)
			assert.Equal(t, tt.wantStderr, stderr.String())
		})
	}
}

func Test_loginRun_nontty(t *testing.T) {
	tests := []struct {
		name                    string
		opts                    *LoginOptions
		env                     map[string]string
		httpStubs               func(*httpmock.Registry)
		cfgStubs                func(*testing.T, gh.Config)
		expiringCredentialsCfg  string
		authResult              *authflow.AuthResult
		wantRequestRefreshToken *bool
		wantOAuthScopes         string
		wantHosts               string
		wantErr                 string
		wantStderr              string
		wantSecureToken         string
		wantRefreshToken        string
	}{
		{
			name: "insecure with token",
			opts: &LoginOptions{
				Hostname:        "github.com",
				Token:           "abc123",
				InsecureStorage: true,
			},
			httpStubs: func(reg *httpmock.Registry) {
				reg.Register(httpmock.REST("GET", ""), httpmock.ScopesResponder("repo,read:org"))
				reg.Register(
					httpmock.GraphQL(`query UserCurrent\b`),
					httpmock.StringResponse(`{"data":{"viewer":{"login":"monalisa"}}}`))
			},
			wantHosts: "github.com:\n    users:\n        monalisa:\n            oauth_token: abc123\n    oauth_token: abc123\n    user: monalisa\n",
		},
		{
			name: "insecure with token and https git-protocol",
			opts: &LoginOptions{
				Hostname:        "github.com",
				Token:           "abc123",
				GitProtocol:     "https",
				InsecureStorage: true,
			},
			httpStubs: func(reg *httpmock.Registry) {
				reg.Register(httpmock.REST("GET", ""), httpmock.ScopesResponder("repo,read:org"))
				reg.Register(
					httpmock.GraphQL(`query UserCurrent\b`),
					httpmock.StringResponse(`{"data":{"viewer":{"login":"monalisa"}}}`))
			},
			wantHosts: "github.com:\n    users:\n        monalisa:\n            oauth_token: abc123\n    git_protocol: https\n    oauth_token: abc123\n    user: monalisa\n",
		},
		{
			name: "with token and non-default host",
			opts: &LoginOptions{
				Hostname:        "albert.wesker",
				Token:           "abc123",
				InsecureStorage: true,
			},
			httpStubs: func(reg *httpmock.Registry) {
				reg.Register(httpmock.REST("GET", "api/v3/"), httpmock.ScopesResponder("repo,read:org"))
				reg.Register(
					httpmock.GraphQL(`query UserCurrent\b`),
					httpmock.StringResponse(`{"data":{"viewer":{"login":"monalisa"}}}`))
			},
			wantHosts: "albert.wesker:\n    users:\n        monalisa:\n            oauth_token: abc123\n    oauth_token: abc123\n    user: monalisa\n",
		},
		{
			name: "missing repo scope",
			opts: &LoginOptions{
				Hostname: "github.com",
				Token:    "abc456",
			},
			httpStubs: func(reg *httpmock.Registry) {
				reg.Register(httpmock.REST("GET", ""), httpmock.ScopesResponder("read:org"))
			},
			wantErr: `error validating token: missing required scope 'repo'`,
		},
		{
			name: "missing read scope",
			opts: &LoginOptions{
				Hostname: "github.com",
				Token:    "abc456",
			},
			httpStubs: func(reg *httpmock.Registry) {
				reg.Register(httpmock.REST("GET", ""), httpmock.ScopesResponder("repo"))
			},
			wantErr: `error validating token: missing required scope 'read:org'`,
		},
		{
			name: "has admin scope",
			opts: &LoginOptions{
				Hostname:        "github.com",
				Token:           "abc456",
				InsecureStorage: true,
			},
			httpStubs: func(reg *httpmock.Registry) {
				reg.Register(httpmock.REST("GET", ""), httpmock.ScopesResponder("repo,admin:org"))
				reg.Register(
					httpmock.GraphQL(`query UserCurrent\b`),
					httpmock.StringResponse(`{"data":{"viewer":{"login":"monalisa"}}}`))
			},
			wantHosts: "github.com:\n    users:\n        monalisa:\n            oauth_token: abc456\n    oauth_token: abc456\n    user: monalisa\n",
		},
		{
			name: "github.com token from environment",
			opts: &LoginOptions{
				Hostname: "github.com",
				Token:    "abc456",
			},
			env:     map[string]string{"GH_TOKEN": "value_from_env"},
			wantErr: "SilentError",
			wantStderr: heredoc.Doc(`
                The value of the GH_TOKEN environment variable is being used for authentication.
                To have GitHub CLI store credentials instead, first clear the value from the environment.
            `),
		},
		{
			name: "GHE token from environment",
			opts: &LoginOptions{
				Hostname: "ghe.io",
				Token:    "abc456",
			},
			env:     map[string]string{"GH_ENTERPRISE_TOKEN": "value_from_env"},
			wantErr: "SilentError",
			wantStderr: heredoc.Doc(`
                The value of the GH_ENTERPRISE_TOKEN environment variable is being used for authentication.
                To have GitHub CLI store credentials instead, first clear the value from the environment.
            `),
		},
		{
			name: "with token and secure storage",
			opts: &LoginOptions{
				Hostname: "github.com",
				Token:    "abc123",
			},
			httpStubs: func(reg *httpmock.Registry) {
				reg.Register(httpmock.REST("GET", ""), httpmock.ScopesResponder("repo,read:org"))
				reg.Register(
					httpmock.GraphQL(`query UserCurrent\b`),
					httpmock.StringResponse(`{"data":{"viewer":{"login":"monalisa"}}}`))
			},
			wantHosts:       "github.com:\n    users:\n        monalisa:\n    user: monalisa\n",
			wantSecureToken: "abc123",
		},
		{
			name: "given we are already logged in, and log in as a new user, it is added to the config",
			opts: &LoginOptions{
				Hostname: "github.com",
				Token:    "newUserToken",
			},
			cfgStubs: func(t *testing.T, c gh.Config) {
				_, err := c.Authentication().Login("github.com", "monalisa", "abc123", "https", false)
				require.NoError(t, err)
			},
			httpStubs: func(reg *httpmock.Registry) {
				reg.Register(httpmock.REST("GET", ""), httpmock.ScopesResponder("repo,read:org"))
				reg.Register(
					httpmock.GraphQL(`query UserCurrent\b`),
					httpmock.StringResponse(`{"data":{"viewer":{"login":"newUser"}}}`))
			},
			wantHosts: heredoc.Doc(`
                github.com:
                    users:
                        monalisa:
                            oauth_token: abc123
                        newUser:
                    git_protocol: https
                    user: newUser
            `),
			wantSecureToken: "newUserToken",
		},
		{
			name: "--no-expiring=false overrides disabled configuration",
			opts: &LoginOptions{
				Hostname: "github.com",
				Expiring: new(true),
			},
			expiringCredentialsCfg:  "disabled",
			wantRequestRefreshToken: new(true),
			wantHosts: heredoc.Doc(`
                github.com:
                    users:
                        monalisa:
                    user: monalisa
            `),
			wantStderr:      "✓ Authentication complete.\n! Host did not issue an expiring refreshable token\n✓ Logged in as monalisa\n",
			wantSecureToken: "xyz456",
		},
		{
			name: "--no-expiring overrides enabled configuration",
			opts: &LoginOptions{
				Hostname: "github.com",
				Expiring: new(false),
			},
			expiringCredentialsCfg:  "enabled",
			wantRequestRefreshToken: new(false),
			wantHosts: heredoc.Doc(`
                github.com:
                    users:
                        monalisa:
                    user: monalisa
            `),
			wantStderr:      "✓ Authentication complete.\n✓ Logged in as monalisa\n",
			wantSecureToken: "xyz456",
		},
		{
			name: "default requests a refresh token but accepts a non-expiring token",
			opts: &LoginOptions{
				Hostname: "github.com",
			},
			wantRequestRefreshToken: new(true),
			wantHosts: heredoc.Doc(`
                github.com:
                    users:
                        monalisa:
                    user: monalisa
            `),
			wantStderr:      "✓ Authentication complete.\n! Host did not issue an expiring refreshable token\n✓ Logged in as monalisa\n",
			wantSecureToken: "xyz456",
		},
		{
			name: "default stores a refreshable credential",
			opts: &LoginOptions{
				Hostname: "github.com",
			},
			authResult: &authflow.AuthResult{
				Token:    "xyz456",
				Username: "monalisa",
				Refreshable: &gh.Credential{
					Token:                 "xyz456",
					RefreshToken:          "ghr_refresh",
					ExpiresAt:             new(time.Date(2030, 1, 1, 8, 0, 0, 0, time.UTC)),
					RefreshTokenExpiresAt: new(time.Date(2031, 1, 1, 0, 0, 0, 0, time.UTC)),
				},
			},
			wantRequestRefreshToken: new(true),
			wantHosts: heredoc.Doc(`
                github.com:
                    users:
                        monalisa:
                    user: monalisa
            `),
			wantStderr:       "✓ Authentication complete.\n✓ Received expiring refreshable token\n✓ Logged in as monalisa\n",
			wantRefreshToken: "ghr_refresh",
		},
		{
			name: "enabled configuration requests a refresh token",
			opts: &LoginOptions{
				Hostname: "github.com",
			},
			expiringCredentialsCfg:  "enabled",
			wantRequestRefreshToken: new(true),
			wantHosts: heredoc.Doc(`
                github.com:
                    users:
                        monalisa:
                    user: monalisa
            `),
			wantStderr:      "✓ Authentication complete.\n! Host did not issue an expiring refreshable token\n✓ Logged in as monalisa\n",
			wantSecureToken: "xyz456",
		},
		{
			name: "configured expiring credentials fall back on GHES before 3.23",
			opts: &LoginOptions{
				Hostname:  "github.example.com",
				Clipboard: new(false),
			},
			expiringCredentialsCfg: "enabled",
			httpStubs: func(reg *httpmock.Registry) {
				reg.Register(
					httpmock.WithHost(httpmock.REST("GET", "api/v3/meta"), "github.example.com"),
					httpmock.JSONResponse(map[string]string{"installed_version": "3.19.0"}))
			},
			wantOAuthScopes: "repo read:org gist",
			wantHosts:       "github.example.com:\n    users:\n        monalisa:\n    user: monalisa\n",
			wantSecureToken: "xyz456",
			wantStderr: heredoc.Doc(`
                ! Expiring tokens require GitHub Enterprise Server 3.23 or later. Requesting a non-expiring token instead.

                ! First copy your one-time code: CODE
                Open this URL to continue in your web browser: https://github.example.com/login/device
                ✓ Authentication complete.
                ! Host did not issue an expiring refreshable token
                ✓ Logged in as monalisa
            `),
		},
		{
			name: "disabled configuration does not request a refresh token",
			opts: &LoginOptions{
				Hostname: "github.com",
			},
			expiringCredentialsCfg:  "disabled",
			wantRequestRefreshToken: new(false),
			wantHosts: heredoc.Doc(`
                github.com:
                    users:
                        monalisa:
                    user: monalisa
            `),
			wantStderr:      "✓ Authentication complete.\n✓ Logged in as monalisa\n",
			wantSecureToken: "xyz456",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ios, _, stdout, stderr := iostreams.Test()
			ios.SetStdinTTY(false)
			ios.SetStdoutTTY(false)
			tt.opts.IO = ios

			cfg, readConfigs := config.NewIsolatedTestConfig(t, "")
			if tt.cfgStubs != nil {
				tt.cfgStubs(t, cfg)
			}
			if tt.expiringCredentialsCfg != "" {
				cfg.Set("", "expiring_credentials", tt.expiringCredentialsCfg)
			}
			tt.opts.Config = func() (gh.Config, error) {
				return cfg, nil
			}

			var gotRequestRefreshToken *bool
			if tt.wantRequestRefreshToken != nil {
				tt.opts.AuthFlow = func(_ *http.Client, _ string, _ *iostreams.IOStreams, _ string, _ []string, _ bool, _ browser.Browser, _ bool, requestRefreshToken bool) (*authflow.AuthResult, error) {
					gotRequestRefreshToken = &requestRefreshToken
					if tt.authResult != nil {
						return tt.authResult, nil
					}
					return &authflow.AuthResult{Token: "xyz456", Username: "monalisa"}, nil
				}
			}

			reg := &httpmock.Registry{}
			defer reg.Verify(t)
			tt.opts.HttpClient = func() (*http.Client, error) {
				return &http.Client{Transport: reg}, nil
			}
			tt.opts.PlainHttpClient = func() (*http.Client, error) {
				return &http.Client{Transport: reg}, nil
			}
			if tt.httpStubs != nil {
				tt.httpStubs(reg)
			}
			if tt.wantOAuthScopes != "" {
				reg.Register(
					httpmock.WithHost(httpmock.REST("POST", "login/device/code"), tt.opts.Hostname),
					func(req *http.Request) (*http.Response, error) {
						require.NoError(t, req.ParseForm())
						assert.Equal(t, tt.wantOAuthScopes, req.Form.Get("scope"))
						return httpmock.JSONResponse(map[string]any{
							"device_code":      "DEVICE",
							"user_code":        "CODE",
							"verification_uri": "https://github.example.com/login/device",
							"expires_in":       600,
							"interval":         1,
						})(req)
					})
				reg.Register(
					httpmock.WithHost(httpmock.REST("POST", "login/oauth/access_token"), tt.opts.Hostname),
					httpmock.JSONResponse(map[string]string{"access_token": "xyz456", "token_type": "bearer"}))
				reg.Register(
					httpmock.WithHost(httpmock.GraphQL("query"), tt.opts.Hostname),
					httpmock.StringResponse(`{"data":{"viewer":{"login":"monalisa"}}}`))
			}

			for k, v := range tt.env {
				t.Setenv(k, v)
			}

			tt.opts.helperConfig = &gitcredentials.FakeHelperConfig{
				SelfExecutablePath: "/path/to/gh",
				Helpers:            map[string]gitcredentials.Helper{},
			}

			_, restoreRun := run.Stub()
			defer restoreRun(t)

			err := loginRun(tt.opts)
			if tt.wantErr != "" {
				require.EqualError(t, err, tt.wantErr)
			} else {
				require.NoError(t, err)
			}

			if tt.wantRequestRefreshToken != nil {
				require.NotNil(t, gotRequestRefreshToken, "expected the auth flow to be invoked")
				assert.Equal(t, *tt.wantRequestRefreshToken, *gotRequestRefreshToken)
			}

			mainBuf := bytes.Buffer{}
			hostsBuf := bytes.Buffer{}
			readConfigs(&mainBuf, &hostsBuf)
			secureToken, _ := cfg.Authentication().TokenFromKeyring(tt.opts.Hostname)

			assert.Equal(t, "", stdout.String())
			assert.Equal(t, tt.wantStderr, stderr.String())
			assert.Equal(t, tt.wantHosts, hostsBuf.String())
			assert.Equal(t, tt.wantSecureToken, secureToken)
			if tt.wantRefreshToken != "" {
				credential, err := cfg.Authentication().TokenForUser(tt.opts.Hostname, "monalisa")
				require.NoError(t, err)
				assert.Equal(t, tt.authResult.Token, credential.Token)
				assert.Equal(t, tt.wantRefreshToken, credential.RefreshToken)
			}
		})
	}
}

func Test_loginRun_Survey(t *testing.T) {
	stubHomeDir(t, t.TempDir())

	tests := []struct {
		name               string
		opts               *LoginOptions
		httpStubs          func(*httpmock.Registry)
		prompterStubs      func(*prompter.PrompterMock)
		runStubs           func(*run.CommandStubber)
		cfgStubs           func(*testing.T, gh.Config)
		wantHosts          string
		wantErrOut         *regexp.Regexp
		wantSecureToken    string
		gitCredentials     string
		wantGitCredentials []string
	}{
		{
			name: "hostname set",
			opts: &LoginOptions{
				Hostname:        "rebecca.chambers",
				Interactive:     true,
				InsecureStorage: true,
			},
			wantHosts: heredoc.Doc(`
                rebecca.chambers:
                    users:
                        jillv:
                            oauth_token: def456
                    git_protocol: https
                    oauth_token: def456
                    user: jillv
            `),
			prompterStubs: func(pm *prompter.PrompterMock) {
				pm.SelectFunc = func(prompt, _ string, opts []string) (int, error) {
					switch prompt {
					case "What is your preferred protocol for Git operations on this host?":
						return prompter.IndexFor(opts, "HTTPS")
					case "How would you like to authenticate GitHub CLI?":
						return prompter.IndexFor(opts, "Paste an authentication token")
					}
					return -1, prompter.NoSuchPromptErr(prompt)
				}
			},
			httpStubs: func(reg *httpmock.Registry) {
				reg.Register(httpmock.REST("GET", "api/v3/"), httpmock.ScopesResponder("repo,read:org"))
				reg.Register(
					httpmock.GraphQL(`query UserCurrent\b`),
					httpmock.StringResponse(`{"data":{"viewer":{"login":"jillv"}}}`))
			},
			wantErrOut: regexp.MustCompile("Tip: you can generate a Personal Access Token here https://rebecca.chambers/settings/tokens"),
		},
		{
			name: "choose Other",
			wantHosts: heredoc.Doc(`
                brad.vickers:
                    users:
                        jillv:
                            oauth_token: def456
                    git_protocol: https
                    oauth_token: def456
                    user: jillv
            `),
			opts: &LoginOptions{
				Interactive:     true,
				InsecureStorage: true,
			},
			prompterStubs: func(pm *prompter.PrompterMock) {
				pm.SelectFunc = func(prompt, _ string, opts []string) (int, error) {
					switch prompt {
					case "Where do you use GitHub?":
						return prompter.IndexFor(opts, "Other")
					case "What is your preferred protocol for Git operations on this host?":
						return prompter.IndexFor(opts, "HTTPS")
					case "How would you like to authenticate GitHub CLI?":
						return prompter.IndexFor(opts, "Paste an authentication token")
					}
					return -1, prompter.NoSuchPromptErr(prompt)
				}
				pm.InputHostnameFunc = func() (string, error) {
					return "brad.vickers", nil
				}
			},
			httpStubs: func(reg *httpmock.Registry) {
				reg.Register(httpmock.REST("GET", "api/v3/"), httpmock.ScopesResponder("repo,read:org,read:public_key"))
				reg.Register(
					httpmock.GraphQL(`query UserCurrent\b`),
					httpmock.StringResponse(`{"data":{"viewer":{"login":"jillv"}}}`))
			},
			wantErrOut: regexp.MustCompile("Tip: you can generate a Personal Access Token here https://brad.vickers/settings/tokens"),
		},
		{
			name: "choose github.com",
			wantHosts: heredoc.Doc(`
                github.com:
                    users:
                        jillv:
                            oauth_token: def456
                    git_protocol: https
                    oauth_token: def456
                    user: jillv
            `),
			opts: &LoginOptions{
				Interactive:     true,
				InsecureStorage: true,
			},
			prompterStubs: func(pm *prompter.PrompterMock) {
				pm.SelectFunc = func(prompt, _ string, opts []string) (int, error) {
					switch prompt {
					case "Where do you use GitHub?":
						return prompter.IndexFor(opts, "GitHub.com")
					case "What is your preferred protocol for Git operations on this host?":
						return prompter.IndexFor(opts, "HTTPS")
					case "How would you like to authenticate GitHub CLI?":
						return prompter.IndexFor(opts, "Paste an authentication token")
					}
					return -1, prompter.NoSuchPromptErr(prompt)
				}
			},
			wantErrOut: regexp.MustCompile("Tip: you can generate a Personal Access Token here https://github.com/settings/tokens"),
		},
		{
			name: "sets git_protocol",
			wantHosts: heredoc.Doc(`
                github.com:
                    users:
                        jillv:
                            oauth_token: def456
                    git_protocol: ssh
                    oauth_token: def456
                    user: jillv
            `),
			opts: &LoginOptions{
				Interactive:     true,
				InsecureStorage: true,
			},
			prompterStubs: func(pm *prompter.PrompterMock) {
				pm.SelectFunc = func(prompt, _ string, opts []string) (int, error) {
					switch prompt {
					case "Where do you use GitHub?":
						return prompter.IndexFor(opts, "GitHub.com")
					case "What is your preferred protocol for Git operations on this host?":
						return prompter.IndexFor(opts, "SSH")
					case "How would you like to authenticate GitHub CLI?":
						return prompter.IndexFor(opts, "Paste an authentication token")
					}
					return -1, prompter.NoSuchPromptErr(prompt)
				}
			},
			wantErrOut: regexp.MustCompile("Tip: you can generate a Personal Access Token here https://github.com/settings/tokens"),
		},
		{
			name: "secure storage",
			opts: &LoginOptions{
				Hostname:    "github.com",
				Interactive: true,
			},
			prompterStubs: func(pm *prompter.PrompterMock) {
				pm.SelectFunc = func(prompt, _ string, opts []string) (int, error) {
					switch prompt {
					case "What is your preferred protocol for Git operations on this host?":
						return prompter.IndexFor(opts, "HTTPS")
					case "How would you like to authenticate GitHub CLI?":
						return prompter.IndexFor(opts, "Paste an authentication token")
					}
					return -1, prompter.NoSuchPromptErr(prompt)
				}
			},
			wantHosts: heredoc.Doc(`
                github.com:
                    git_protocol: https
                    users:
                        jillv:
                    user: jillv
            `),
			wantErrOut:      regexp.MustCompile("Logged in as jillv"),
			wantSecureToken: "def456",
		},
		{
			name: "adding an account preserves another account's Git credential",
			opts: &LoginOptions{
				Hostname:        "github.com",
				Interactive:     true,
				InsecureStorage: true,
				GitProtocol:     "https",
			},
			prompterStubs: func(pm *prompter.PrompterMock) {
				pm.SelectFunc = func(prompt, _ string, options []string) (int, error) {
					if prompt == "How would you like to authenticate GitHub CLI?" {
						return prompter.IndexFor(options, "Paste an authentication token")
					}
					return -1, prompter.NoSuchPromptErr(prompt)
				}
				pm.ConfirmFunc = func(prompt string, _ bool) (bool, error) {
					return prompt == "Authenticate Git with your GitHub credentials?", nil
				}
			},
			cfgStubs: func(t *testing.T, c gh.Config) {
				_, err := c.Authentication().Login("github.com", "monalisa", "abc123", "https", false)
				require.NoError(t, err)
			},
			gitCredentials: "https://monalisa:abc123@github.com\n",
			wantGitCredentials: []string{
				"https://monalisa:abc123@github.com",
				"https://jillv:def456@github.com",
			},
			wantHosts: heredoc.Doc(`
                github.com:
                    users:
                        monalisa:
                            oauth_token: abc123
                        jillv:
                            oauth_token: def456
                    git_protocol: https
                    user: jillv
                    oauth_token: def456
            `),
			wantErrOut: regexp.MustCompile("Logged in as jillv"),
		},
		{
			name: "logging in again replaces only that account's Git credential",
			opts: &LoginOptions{
				Hostname:        "github.com",
				Interactive:     true,
				InsecureStorage: true,
				GitProtocol:     "https",
			},
			prompterStubs: func(pm *prompter.PrompterMock) {
				pm.SelectFunc = func(prompt, _ string, options []string) (int, error) {
					if prompt == "How would you like to authenticate GitHub CLI?" {
						return prompter.IndexFor(options, "Paste an authentication token")
					}
					return -1, prompter.NoSuchPromptErr(prompt)
				}
				pm.ConfirmFunc = func(prompt string, _ bool) (bool, error) {
					return prompt == "Authenticate Git with your GitHub credentials?", nil
				}
			},
			cfgStubs: func(t *testing.T, c gh.Config) {
				_, err := c.Authentication().Login("github.com", "monalisa", "abc123", "https", false)
				require.NoError(t, err)
				_, err = c.Authentication().Login("github.com", "jillv", "old-token", "https", false)
				require.NoError(t, err)
			},
			gitCredentials: "https://monalisa:abc123@github.com\n" +
				"https://jillv:old-token@github.com\n",
			wantGitCredentials: []string{
				"https://monalisa:abc123@github.com",
				"https://jillv:def456@github.com",
			},
			wantHosts: heredoc.Doc(`
                github.com:
                    users:
                        monalisa:
                            oauth_token: abc123
                        jillv:
                            oauth_token: def456
                    git_protocol: https
                    user: jillv
                    oauth_token: def456
            `),
			wantErrOut: regexp.MustCompile("Logged in as jillv"),
		},
		{
			name: "given we log in as a user that is already in the config, we get an informational message",
			opts: &LoginOptions{
				Hostname:        "github.com",
				Interactive:     true,
				InsecureStorage: true,
			},
			prompterStubs: func(pm *prompter.PrompterMock) {
				pm.SelectFunc = func(prompt, _ string, opts []string) (int, error) {
					switch prompt {
					case "What is your preferred protocol for Git operations on this host?":
						return prompter.IndexFor(opts, "HTTPS")
					case "How would you like to authenticate GitHub CLI?":
						return prompter.IndexFor(opts, "Paste an authentication token")
					}
					return -1, prompter.NoSuchPromptErr(prompt)
				}
			},
			cfgStubs: func(t *testing.T, c gh.Config) {
				_, err := c.Authentication().Login("github.com", "monalisa", "abc123", "https", false)
				require.NoError(t, err)
			},
			httpStubs: func(reg *httpmock.Registry) {
				reg.Register(httpmock.REST("GET", ""), httpmock.ScopesResponder("repo,read:org"))
				reg.Register(
					httpmock.GraphQL(`query UserCurrent\b`),
					httpmock.StringResponse(`{"data":{"viewer":{"login":"monalisa"}}}`))
			},
			wantHosts: heredoc.Doc(`
            github.com:
                users:
                    monalisa:
                        oauth_token: def456
                git_protocol: https
                user: monalisa
                oauth_token: def456
            `),
			wantErrOut: regexp.MustCompile(`! You were already logged in to this account`),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.opts == nil {
				tt.opts = &LoginOptions{}
			}
			ios, _, stdout, stderr := iostreams.Test()

			ios.SetStdinTTY(true)
			ios.SetStderrTTY(true)
			ios.SetStdoutTTY(true)

			tt.opts.IO = ios

			cfg, readConfigs := config.NewIsolatedTestConfig(t, "")
			if tt.cfgStubs != nil {
				tt.cfgStubs(t, cfg)
			}
			tt.opts.Config = func() (gh.Config, error) {
				return cfg, nil
			}

			reg := &httpmock.Registry{}
			tt.opts.HttpClient = func() (*http.Client, error) {
				return &http.Client{Transport: reg}, nil
			}
			tt.opts.PlainHttpClient = func() (*http.Client, error) {
				return &http.Client{Transport: reg}, nil
			}
			if tt.httpStubs != nil {
				tt.httpStubs(reg)
			} else {
				reg.Register(httpmock.REST("GET", ""), httpmock.ScopesResponder("repo,read:org,read:public_key"))
				reg.Register(
					httpmock.GraphQL(`query UserCurrent\b`),
					httpmock.StringResponse(`{"data":{"viewer":{"login":"jillv"}}}`))
			}

			pm := &prompter.PrompterMock{}
			pm.ConfirmFunc = func(_ string, _ bool) (bool, error) {
				return false, nil
			}
			pm.AuthTokenFunc = func() (string, error) {
				return "def456", nil
			}
			if tt.prompterStubs != nil {
				tt.prompterStubs(pm)
			}
			tt.opts.Prompter = pm

			tt.opts.GitClient = &git.Client{GitPath: "some/path/git"}

			helperConfig := &gitcredentials.FakeHelperConfig{
				SelfExecutablePath: "/path/to/gh",
				Helpers:            map[string]gitcredentials.Helper{},
			}
			tt.opts.helperConfig = helperConfig
			var credentialsFile string
			if tt.gitCredentials != "" {
				git.IsolateConfig(t)
				t.Chdir(t.TempDir())
				credentialsFile = filepath.Join(t.TempDir(), "credentials")
				require.NoError(t, os.WriteFile(credentialsFile, []byte(tt.gitCredentials), 0600))
				tt.opts.GitClient = &git.Client{}
				cmd, err := tt.opts.GitClient.Command(context.Background(), "config", "--global", "credential.helper",
					fmt.Sprintf("store --file=%q", filepath.ToSlash(credentialsFile)))
				require.NoError(t, err)
				require.NoError(t, cmd.Run())
				helperConfig.Helpers["credential.helper"] = gitcredentials.Helper{Cmd: "store"}
			} else {
				rs, restoreRun := run.Stub()
				defer restoreRun(t)
				if tt.runStubs != nil {
					tt.runStubs(rs)
				}
			}

			err := loginRun(tt.opts)
			if err != nil {
				t.Fatalf("unexpected error: %s", err)
			}
			require.Empty(t, stdout.String())
			if credentialsFile != "" {
				got, err := os.ReadFile(credentialsFile)
				require.NoError(t, err)
				require.ElementsMatch(t, tt.wantGitCredentials, strings.Fields(string(got)))
			}

			mainBuf := bytes.Buffer{}
			hostsBuf := bytes.Buffer{}
			readConfigs(&mainBuf, &hostsBuf)
			secureToken, _ := cfg.Authentication().TokenFromKeyring(tt.opts.Hostname)

			assert.Equal(t, tt.wantHosts, hostsBuf.String())
			assert.Equal(t, tt.wantSecureToken, secureToken)
			if tt.wantErrOut == nil {
				assert.Equal(t, "", stderr.String())
			} else {
				assert.Regexp(t, tt.wantErrOut, stderr.String())
			}
			reg.Verify(t)
		})
	}
}

func Test_promptForHostname(t *testing.T) {
	tests := []struct {
		name          string
		options       []string
		selectedIndex int
		// This is so we can test that the options in the function don't change
		expectedSelection string
		inputHostname     string
		expect            string
	}{
		{
			name:              "select 'GitHub.com'",
			selectedIndex:     0,
			expectedSelection: "GitHub.com",
			expect:            "github.com",
		},
		{
			name:              "select 'Other'",
			selectedIndex:     1,
			expectedSelection: "Other",
			inputHostname:     "github.enterprise.com",
			expect:            "github.enterprise.com",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			promptMock := &prompter.PrompterMock{
				SelectFunc: func(_ string, _ string, options []string) (int, error) {
					if options[tt.selectedIndex] != tt.expectedSelection {
						return 0, fmt.Errorf("expected %s at index %d, but got %s", tt.expectedSelection, tt.selectedIndex, options[tt.selectedIndex])
					}
					return tt.selectedIndex, nil
				},
				InputHostnameFunc: func() (string, error) {
					return tt.inputHostname, nil
				},
			}
			opts := &LoginOptions{
				Prompter: promptMock,
			}
			hostname, err := promptForHostname(opts)
			require.NoError(t, err)
			require.Equal(t, tt.expect, hostname)
		})
	}
}
