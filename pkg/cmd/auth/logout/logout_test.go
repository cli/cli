package logout

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/cli/cli/v2/git"
	"github.com/cli/cli/v2/internal/config"
	"github.com/cli/cli/v2/internal/gh"
	ghmock "github.com/cli/cli/v2/internal/gh/mock"
	"github.com/cli/cli/v2/internal/identity"
	"github.com/cli/cli/v2/internal/prompter"
	"github.com/cli/cli/v2/internal/run"
	"github.com/cli/cli/v2/pkg/cmdutil"
	"github.com/cli/cli/v2/pkg/httpmock"
	"github.com/cli/cli/v2/pkg/iostreams"
	"github.com/google/shlex"
	"github.com/stretchr/testify/require"
)

func Test_NewCmdLogout(t *testing.T) {
	tests := []struct {
		name  string
		cli   string
		wants LogoutOptions
		tty   bool
	}{
		{
			name:  "nontty no arguments",
			cli:   "",
			wants: LogoutOptions{},
		},
		{
			name:  "tty no arguments",
			tty:   true,
			cli:   "",
			wants: LogoutOptions{},
		},
		{
			name: "tty with hostname",
			tty:  true,
			cli:  "--hostname github.com",
			wants: LogoutOptions{
				Hostname: "github.com",
			},
		},
		{
			name: "nontty with hostname",
			cli:  "--hostname github.com",
			wants: LogoutOptions{
				Hostname: "github.com",
			},
		},
		{
			name: "tty with user",
			tty:  true,
			cli:  "--user monalisa",
			wants: LogoutOptions{
				Username: "monalisa",
			},
		},
		{
			name: "nontty with user",
			cli:  "--user monalisa",
			wants: LogoutOptions{
				Username: "monalisa",
			},
		},
		{
			name: "tty with hostname and user",
			tty:  true,
			cli:  "--hostname github.com --user monalisa",
			wants: LogoutOptions{
				Hostname: "github.com",
				Username: "monalisa",
			},
		},
		{
			name: "nontty with hostname and user",
			cli:  "--hostname github.com --user monalisa",
			wants: LogoutOptions{
				Hostname: "github.com",
				Username: "monalisa",
			},
		},
		{
			name:  "local-only logout",
			cli:   "--no-revoke",
			wants: LogoutOptions{NoRevoke: true},
		},
		{
			name: "local-only logout with selected account",
			cli:  "--hostname github.com --user monalisa --no-revoke",
			wants: LogoutOptions{
				Hostname: "github.com", Username: "monalisa", NoRevoke: true,
			},
		},
		{
			name:  "explicit default revocation",
			cli:   "--no-revoke=false",
			wants: LogoutOptions{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ios, _, _, _ := iostreams.Test()
			f := &cmdutil.Factory{
				IOStreams: ios,
				GitClient: &git.Client{GitPath: "some/path/git"},
			}
			ios.SetStdinTTY(tt.tty)
			ios.SetStdoutTTY(tt.tty)

			argv, err := shlex.Split(tt.cli)
			require.NoError(t, err)

			var gotOpts *LogoutOptions
			cmd := NewCmdLogout(f, func(opts *LogoutOptions) error {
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
			require.NoError(t, err)

			require.Equal(t, tt.wants.Hostname, gotOpts.Hostname)
			require.Equal(t, tt.wants.Username, gotOpts.Username)
			require.Equal(t, tt.wants.NoRevoke, gotOpts.NoRevoke)
			require.Same(t, f.GitClient, gotOpts.GitClient)
		})
	}
}

type user struct {
	name  string
	token string
}

type hostUsers struct {
	host  string
	users []user
}

type tokenAssertion func(t *testing.T, cfg gh.Config)

const logoutRetryHint = "\nLocal credentials were kept.\nRetry, or log out locally without revoking:\n  gh auth logout --hostname github.com --user monalisa --no-revoke"

func Test_logoutRun_tty(t *testing.T) {
	tests := []struct {
		name          string
		opts          *LogoutOptions
		prompterStubs func(*prompter.PrompterMock)
		cfgHosts      []hostUsers
		secureStorage bool
		wantHosts     string
		assertToken   tokenAssertion
		wantErrOut    *regexp.Regexp
		wantErr       string
		httpStatus    int
		httpErr       error
		wantHTTPHost  string
		wantHTTPToken string
		wantStderr    string
		retain        bool
		setupConfig   func(*testing.T, gh.Config)
		gitHostname   string
		gitExitStatus int
	}{
		{
			name: "logs out prompted user when multiple known hosts with one user each",
			opts: &LogoutOptions{},
			cfgHosts: []hostUsers{
				{"ghe.io", []user{
					{"monalisa-ghe", "abc123"},
				}},
				{"github.com", []user{
					{"monalisa", "abc123"},
				}},
			},
			prompterStubs: func(pm *prompter.PrompterMock) {
				pm.SelectFunc = func(_, _ string, opts []string) (int, error) {
					return prompter.IndexFor(opts, "monalisa (github.com)")
				}
			},
			assertToken: hasNoToken("github.com"),
			wantHosts:   "ghe.io:\n    users:\n        monalisa-ghe:\n            oauth_token: abc123\n    git_protocol: ssh\n    oauth_token: abc123\n    user: monalisa-ghe\n",
			wantErrOut:  regexp.MustCompile(`Logged out of github.com account monalisa`),
		},
		{
			name: "logs out prompted user when multiple known hosts with multiple users each",
			opts: &LogoutOptions{},
			cfgHosts: []hostUsers{
				{"ghe.io", []user{
					{"monalisa-ghe", "abc123"},
					{"monalisa-ghe2", "abc123"},
				}},
				{"github.com", []user{
					{"monalisa", "monalisa-token"},
					{"monalisa2", "monalisa2-token"},
				}},
			},
			prompterStubs: func(pm *prompter.PrompterMock) {
				pm.SelectFunc = func(_, _ string, opts []string) (int, error) {
					return prompter.IndexFor(opts, "monalisa (github.com)")
				}
			},
			assertToken: hasActiveToken("github.com", "monalisa2-token"),
			wantHosts:   "ghe.io:\n    users:\n        monalisa-ghe:\n            oauth_token: abc123\n        monalisa-ghe2:\n            oauth_token: abc123\n    git_protocol: ssh\n    user: monalisa-ghe2\n    oauth_token: abc123\ngithub.com:\n    users:\n        monalisa2:\n            oauth_token: monalisa2-token\n    git_protocol: ssh\n    user: monalisa2\n    oauth_token: monalisa2-token\n",
			wantErrOut:  regexp.MustCompile(`Logged out of github.com account monalisa`),
		},
		{
			name: "logs out only logged in user",
			opts: &LogoutOptions{},
			cfgHosts: []hostUsers{
				{"github.com", []user{
					{"monalisa", "abc123"},
				}},
			},
			wantHosts:   "{}\n",
			assertToken: hasNoToken("github.com"),
			wantErrOut:  regexp.MustCompile(`Logged out of github.com account monalisa`),
		},
		{
			name: "logs out prompted user when one known host with multiple users",
			opts: &LogoutOptions{},
			cfgHosts: []hostUsers{
				{"github.com", []user{
					{"monalisa", "monalisa-token"},
					{"monalisa2", "monalisa2-token"},
				}},
			},
			prompterStubs: func(pm *prompter.PrompterMock) {
				pm.SelectFunc = func(_, _ string, opts []string) (int, error) {
					return prompter.IndexFor(opts, "monalisa (github.com)")
				}
			},
			wantHosts:   "github.com:\n    users:\n        monalisa2:\n            oauth_token: monalisa2-token\n    git_protocol: ssh\n    user: monalisa2\n    oauth_token: monalisa2-token\n",
			assertToken: hasActiveToken("github.com", "monalisa2-token"),
			wantErrOut:  regexp.MustCompile(`Logged out of github.com account monalisa`),
		},
		{
			name: "logs out specified user when multiple known hosts with one user each",
			opts: &LogoutOptions{
				Hostname: "ghe.io",
				Username: "monalisa-ghe",
			},
			cfgHosts: []hostUsers{
				{"ghe.io", []user{
					{"monalisa-ghe", "abc123"},
				}},
				{"github.com", []user{
					{"monalisa", "abc123"},
				}},
			},
			wantHosts:   "github.com:\n    users:\n        monalisa:\n            oauth_token: abc123\n    git_protocol: ssh\n    oauth_token: abc123\n    user: monalisa\n",
			assertToken: hasNoToken("ghe.io"),
			wantErrOut:  regexp.MustCompile(`Logged out of ghe.io account monalisa-ghe`),
			gitHostname: "ghe.io",
		},
		{
			name:          "logs out specified user that is using secure storage",
			secureStorage: true,
			opts: &LogoutOptions{
				Hostname: "github.com",
				Username: "monalisa",
			},
			cfgHosts: []hostUsers{
				{"github.com", []user{
					{"monalisa", "abc123"},
				}},
			},
			wantHosts:   "{}\n",
			assertToken: hasNoToken("github.com"),
			wantErrOut:  regexp.MustCompile(`Logged out of github.com account monalisa`),
		},
		{
			name:    "errors when no known hosts",
			opts:    &LogoutOptions{},
			wantErr: `not logged in to any hosts`,
		},
		{
			name: "errors when specified host is not a known host",
			opts: &LogoutOptions{
				Hostname: "ghe.io",
				Username: "monalisa-ghe",
			},
			cfgHosts: []hostUsers{
				{"github.com", []user{
					{"monalisa", "abc123"},
				}},
			},
			wantErr: "not logged in to ghe.io",
		},
		{
			name: "errors when specified user is not logged in on specified host",
			opts: &LogoutOptions{
				Hostname: "ghe.io",
				Username: "unknown-user",
			},
			cfgHosts: []hostUsers{
				{"ghe.io", []user{
					{"monalisa-ghe", "abc123"},
				}},
			},
			wantErr: "not logged in to ghe.io account unknown-user",
		},
		{
			name: "errors when user is specified but doesn't exist on any host",
			opts: &LogoutOptions{
				Username: "unknown-user",
			},
			cfgHosts: []hostUsers{
				{"ghe.io", []user{
					{"monalisa-ghe", "abc123"},
				}},
				{"github.com", []user{
					{"monalisa", "abc123"},
				}},
			},
			wantErr: "no accounts matched that criteria",
		},
		{
			name: "switches user if there is another one available",
			opts: &LogoutOptions{
				Hostname: "github.com",
				Username: "monalisa2",
			},
			cfgHosts: []hostUsers{
				{"github.com", []user{
					{"monalisa", "monalisa-token"},
					{"monalisa2", "monalisa2-token"},
				}},
			},
			wantHosts:   "github.com:\n    users:\n        monalisa:\n            oauth_token: monalisa-token\n    git_protocol: ssh\n    user: monalisa\n    oauth_token: monalisa-token\n",
			assertToken: hasActiveToken("github.com", "monalisa-token"),
			wantErrOut:  regexp.MustCompile("✓ Switched active account for github.com to monalisa"),
		},
		{
			name: "revokes the prompted inactive account",
			opts: &LogoutOptions{},
			cfgHosts: []hostUsers{
				{"github.com", []user{{"monalisa", "gho_selected"}, {"hubot", "ghp_other"}}},
			},
			prompterStubs: func(pm *prompter.PrompterMock) {
				pm.SelectFunc = func(_, _ string, options []string) (int, error) {
					return prompter.IndexFor(options, "monalisa (github.com)")
				}
			},
			httpStatus:    204,
			wantHTTPHost:  "api.github.com",
			wantHTTPToken: "gho_selected",
			wantHosts:     "github.com:\n    users:\n        hubot:\n            oauth_token: ghp_other\n    git_protocol: ssh\n    user: hubot\n    oauth_token: ghp_other\n",
			assertToken:   hasActiveToken("github.com", "ghp_other"),
			wantStderr:    "✓ Revoked GitHub CLI OAuth token for monalisa (github.com)\n✓ Logged out of github.com account monalisa\n",
		},
		{
			name: "no-revoke still warns without constructing a client",
			opts: &LogoutOptions{NoRevoke: true},
			cfgHosts: []hostUsers{
				{"github.com", []user{{"monalisa", "gho_saved"}}},
			},
			wantHosts:   "{}\n",
			assertToken: hasNoToken("github.com"),
			wantStderr:  "✓ Logged out of github.com account monalisa\n! Authentication token was not revoked.\n",
		},
		{
			name:          "credential helper failure warns after local-only logout",
			opts:          &LogoutOptions{NoRevoke: true},
			cfgHosts:      []hostUsers{{"github.com", []user{{"monalisa", "gho_saved"}}}},
			gitExitStatus: 1,
			wantHosts:     "{}\n",
			assertToken:   hasNoToken("github.com"),
			wantStderr:    "! Failed to remove credentials from git credential helper: failed to run git: git credential reject exited with status 1\n✓ Logged out of github.com account monalisa\n! Authentication token was not revoked.\n",
		},
		{
			name: "not found retains the keyring credential",
			opts: &LogoutOptions{},
			cfgHosts: []hostUsers{
				{"github.com", []user{{"monalisa", "gho_saved"}}},
			},
			secureStorage: true,
			httpStatus:    404,
			wantHTTPHost:  "api.github.com",
			wantHTTPToken: "gho_saved",
			retain:        true,
			assertToken:   hasActiveToken("github.com", "gho_saved"),
			wantErr:       "failed to revoke GitHub CLI OAuth token: HTTP 404 (Not Found)" + logoutRetryHint,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, readConfigs := config.NewIsolatedTestConfig(t, "")

			for _, hostUsers := range tt.cfgHosts {
				for _, user := range hostUsers.users {
					_, err := cfg.Authentication().Login(
						string(hostUsers.host),
						user.name,
						user.token, "ssh", tt.secureStorage,
					)
					require.NoError(t, err)
				}
			}
			if tt.setupConfig != nil {
				tt.setupConfig(t, cfg)
			}
			var before bytes.Buffer
			readConfigs(io.Discard, &before)

			tt.opts.Config = func() (gh.Config, error) {
				return cfg, nil
			}

			ios, _, stdout, stderr := iostreams.Test()
			ios.SetStdinTTY(true)
			ios.SetStdoutTTY(true)
			tt.opts.IO = ios

			pm := &prompter.PrompterMock{}
			if tt.prompterStubs != nil {
				tt.prompterStubs(pm)
			}
			tt.opts.Prompter = pm
			tt.opts.Context = context.Background()
			reg := &httpmock.Registry{}
			defer reg.Verify(t)
			requests := 0
			if tt.wantHTTPHost != "" {
				reg.Register(httpmock.MatchAny, func(req *http.Request) (*http.Response, error) {
					defer req.Body.Close()
					requests++
					require.Equal(t, http.MethodDelete, req.Method)
					require.Equal(t, tt.wantHTTPHost, req.URL.Host)
					require.True(t, strings.HasSuffix(req.URL.Path, "/token"))
					body, err := io.ReadAll(req.Body)
					require.NoError(t, err)
					require.JSONEq(t, fmt.Sprintf(`{"access_token":%q}`, tt.wantHTTPToken), string(body))
					if tt.httpErr != nil {
						return nil, tt.httpErr
					}
					return &http.Response{
						StatusCode: tt.httpStatus, Header: http.Header{"Content-Type": {"application/json"}},
						Body: io.NopCloser(strings.NewReader(`{"message":"Not Found"}`)), Request: req,
					}, nil
				})
			}
			tt.opts.OAuthAppHttpClient = func() (*http.Client, error) {
				require.NotEmpty(t, tt.wantHTTPHost, "unexpected revocation client construction")
				return &http.Client{Transport: reg}, nil
			}
			gitHostname := ""
			if tt.wantErr == "" {
				gitHostname = tt.gitHostname
				if gitHostname == "" {
					gitHostname = "github.com"
				}
			}
			tt.opts.GitClient = stubCredentialReject(t, gitHostname, tt.gitExitStatus, func() {
				var hosts bytes.Buffer
				readConfigs(io.Discard, &hosts)
				require.Equal(t, tt.wantHosts, hosts.String(), "local logout must precede Git credential rejection")
			})

			err := logoutRun(tt.opts)
			require.Empty(t, stdout.String())
			if tt.wantHTTPHost != "" {
				require.Equal(t, 1, requests)
			}
			if tt.wantErr != "" {
				require.EqualError(t, err, tt.wantErr)
				if tt.retain {
					var after bytes.Buffer
					readConfigs(io.Discard, &after)
					require.Equal(t, before.String(), after.String())
					require.Empty(t, stderr.String())
					if tt.assertToken != nil {
						tt.assertToken(t, cfg)
					}
				}
				if tt.wantStderr != "" {
					require.Equal(t, tt.wantStderr, stderr.String())
				}
				return
			} else {
				require.NoError(t, err)
			}

			if tt.wantStderr != "" {
				require.Equal(t, tt.wantStderr, stderr.String())
			} else if tt.wantErrOut == nil {
				require.Equal(t, "", stderr.String())
			} else {
				require.True(t, tt.wantErrOut.MatchString(stderr.String()), stderr.String())
			}

			hostsBuf := bytes.Buffer{}
			readConfigs(io.Discard, &hostsBuf)

			require.Equal(t, tt.wantHosts, hostsBuf.String())

			if tt.assertToken != nil {
				tt.assertToken(t, cfg)
			}
		})
	}
}

func Test_logoutRun_nontty(t *testing.T) {
	tests := []struct {
		name          string
		opts          *LogoutOptions
		cfgHosts      []hostUsers
		secureStorage bool
		wantHosts     string
		assertToken   tokenAssertion
		wantErrOut    *regexp.Regexp
		wantErr       string
		wantErrMatch  *regexp.Regexp
		httpStatus    int
		httpErr       error
		wantHTTPHost  string
		wantHTTPToken string
		wantStderr    string
		retain        bool
		setupConfig   func(*testing.T, gh.Config)
		initialConfig string
		clientErr     error
		lockErr       error
		retryStatus   int
		refreshStatus int
		refreshBody   string
		refreshErr    error
		saveFails     bool
		gitHostname   string
		gitExitStatus int
	}{
		{
			name: "logs out specified user when one known host",
			opts: &LogoutOptions{
				Hostname: "github.com",
				Username: "monalisa",
			},
			cfgHosts: []hostUsers{
				{"github.com", []user{
					{"monalisa", "abc123"},
				}},
			},
			wantHosts:   "{}\n",
			assertToken: hasNoToken("github.com"),
			wantErrOut:  regexp.MustCompile(`Logged out of github.com account monalisa`),
		},
		{
			name: "logs out specified user when multiple known hosts",
			opts: &LogoutOptions{
				Hostname: "github.com",
				Username: "monalisa",
			},
			cfgHosts: []hostUsers{
				{"github.com", []user{
					{"monalisa", "abc123"},
				}},
				{"ghe.io", []user{
					{"monalisa-ghe", "abc123"},
				}},
			},
			wantHosts:   "ghe.io:\n    users:\n        monalisa-ghe:\n            oauth_token: abc123\n    git_protocol: ssh\n    oauth_token: abc123\n    user: monalisa-ghe\n",
			assertToken: hasNoToken("github.com"),
			wantErrOut:  regexp.MustCompile(`Logged out of github.com account monalisa`),
		},
		{
			name:          "logs out specified user that is using secure storage",
			secureStorage: true,
			opts: &LogoutOptions{
				Hostname: "github.com",
				Username: "monalisa",
			},
			cfgHosts: []hostUsers{
				{"github.com", []user{
					{"monalisa", "abc123"},
				}},
			},
			wantHosts:   "{}\n",
			assertToken: hasNoToken("github.com"),
			wantErrOut:  regexp.MustCompile(`Logged out of github.com account monalisa`),
		},
		{
			name: "errors when no known hosts",
			opts: &LogoutOptions{
				Hostname: "github.com",
				Username: "monalisa",
			},
			wantErr: `not logged in to any hosts`,
		},
		{
			name: "errors when specified host is not a known host",
			opts: &LogoutOptions{
				Hostname: "ghe.io",
				Username: "monalisa-ghe",
			},
			cfgHosts: []hostUsers{
				{"github.com", []user{
					{"monalisa", "abc123"},
				}},
			},
			wantErr: "not logged in to ghe.io",
		},
		{
			name: "errors when specified user is not logged in on specified host",
			opts: &LogoutOptions{
				Hostname: "ghe.io",
				Username: "unknown-user",
			},
			cfgHosts: []hostUsers{
				{"ghe.io", []user{
					{"monalisa-ghe", "abc123"},
				}},
			},
			wantErr: "not logged in to ghe.io account unknown-user",
		},
		{
			name: "errors when host is specified but user is ambiguous",
			opts: &LogoutOptions{
				Hostname: "ghe.io",
			},
			cfgHosts: []hostUsers{
				{"ghe.io", []user{
					{"monalisa-ghe", "abc123"},
					{"monalisa-ghe2", "abc123"},
				}},
			},
			wantErr: "unable to determine which account to log out of, please specify `--hostname` and `--user`",
		},
		{
			name: "errors when user is specified but host is ambiguous",
			opts: &LogoutOptions{
				Username: "monalisa",
			},
			cfgHosts: []hostUsers{
				{"github.com", []user{
					{"monalisa", "abc123"},
				}},
				{"ghe.io", []user{
					{"monalisa", "abc123"},
				}},
			},
			wantErr: "unable to determine which account to log out of, please specify `--hostname` and `--user`",
		},
		{
			name: "switches user if there is another one available",
			opts: &LogoutOptions{
				Hostname: "github.com",
				Username: "monalisa2",
			},
			cfgHosts: []hostUsers{
				{"github.com", []user{
					{"monalisa", "monalisa-token"},
					{"monalisa2", "monalisa2-token"},
				}},
			},
			wantHosts:   "github.com:\n    users:\n        monalisa:\n            oauth_token: monalisa-token\n    git_protocol: ssh\n    user: monalisa\n    oauth_token: monalisa-token\n",
			assertToken: hasActiveToken("github.com", "monalisa-token"),
			wantErrOut:  regexp.MustCompile("✓ Switched active account for github.com to monalisa"),
		},
		{
			name:          "revokes a saved OAuth token",
			opts:          &LogoutOptions{},
			cfgHosts:      []hostUsers{{"github.com", []user{{"monalisa", "gho_saved"}}}},
			httpStatus:    204,
			wantHTTPHost:  "api.github.com",
			wantHTTPToken: "gho_saved",
			wantHosts:     "{}\n",
			assertToken:   hasNoToken("github.com"),
			wantStderr:    "✓ Revoked GitHub CLI OAuth token for monalisa (github.com)\n✓ Logged out of github.com account monalisa\n",
		},
		{
			name:          "revokes a keyring OAuth token on GHES",
			opts:          &LogoutOptions{},
			cfgHosts:      []hostUsers{{"enterprise.example.com", []user{{"monalisa", "gho_saved"}}}},
			secureStorage: true,
			httpStatus:    204,
			wantHTTPHost:  "enterprise.example.com",
			wantHTTPToken: "gho_saved",
			wantHosts:     "{}\n",
			assertToken:   hasNoToken("enterprise.example.com"),
			wantStderr:    "✓ Revoked GitHub CLI OAuth token for monalisa (enterprise.example.com)\n✓ Logged out of enterprise.example.com account monalisa\n",
			gitHostname:   "enterprise.example.com",
		},
		{
			name:          "credential helper failure warns after revocation and local logout",
			opts:          &LogoutOptions{},
			cfgHosts:      []hostUsers{{"github.com", []user{{"monalisa", "gho_saved"}}}},
			httpStatus:    204,
			wantHTTPHost:  "api.github.com",
			wantHTTPToken: "gho_saved",
			gitExitStatus: 1,
			wantHosts:     "{}\n",
			assertToken:   hasNoToken("github.com"),
			wantStderr:    "✓ Revoked GitHub CLI OAuth token for monalisa (github.com)\n! Failed to remove credentials from git credential helper: failed to run git: git credential reject exited with status 1\n✓ Logged out of github.com account monalisa\n",
		},
		{
			name: "revokes before switching the active account",
			opts: &LogoutOptions{Username: "monalisa"},
			cfgHosts: []hostUsers{
				{"github.com", []user{{"hubot", "ghp_other"}, {"monalisa", "gho_saved"}}},
			},
			httpStatus:    204,
			wantHTTPHost:  "api.github.com",
			wantHTTPToken: "gho_saved",
			wantHosts:     "github.com:\n    users:\n        hubot:\n            oauth_token: ghp_other\n    git_protocol: ssh\n    user: hubot\n    oauth_token: ghp_other\n",
			assertToken:   hasActiveToken("github.com", "ghp_other"),
			wantStderr:    "✓ Revoked GitHub CLI OAuth token for monalisa (github.com)\n✓ Logged out of github.com account monalisa\n✓ Switched active account for github.com to hubot\n",
		},
		{
			name:       "classic PAT warns without HTTP",
			opts:       &LogoutOptions{},
			cfgHosts:   []hostUsers{{"github.com", []user{{"monalisa", "ghp_saved"}}}},
			wantHosts:  "{}\n",
			wantStderr: "✓ Logged out of github.com account monalisa\n! Personal access token was not revoked.\n  Revoke it at https://github.com/settings/tokens\n",
		},
		{
			name:        "fine-grained PAT warning uses the selected host",
			opts:        &LogoutOptions{},
			cfgHosts:    []hostUsers{{"enterprise.example.com", []user{{"monalisa", "github_pat_saved"}}}},
			wantHosts:   "{}\n",
			wantStderr:  "✓ Logged out of enterprise.example.com account monalisa\n! Personal access token was not revoked.\n  Revoke it at https://enterprise.example.com/settings/tokens\n",
			gitHostname: "enterprise.example.com",
		},
		{
			name:       "GitHub App token warns without HTTP",
			opts:       &LogoutOptions{},
			cfgHosts:   []hostUsers{{"github.com", []user{{"monalisa", "ghu_saved"}}}},
			wantHosts:  "{}\n",
			wantStderr: "✓ Logged out of github.com account monalisa\n! GitHub App token was not revoked.\n  Revoke it through the app that issued it.\n",
		},
		{
			name:       "GitHub App installation token warns without HTTP",
			opts:       &LogoutOptions{},
			cfgHosts:   []hostUsers{{"github.com", []user{{"monalisa", "ghs_saved"}}}},
			wantHosts:  "{}\n",
			wantStderr: "✓ Logged out of github.com account monalisa\n! GitHub App token was not revoked.\n  Revoke it through the app that issued it.\n",
		},
		{
			name:       "unrecognized token warns without probing",
			opts:       &LogoutOptions{},
			cfgHosts:   []hostUsers{{"github.com", []user{{"monalisa", "opaque-saved-token"}}}},
			wantHosts:  "{}\n",
			wantStderr: "✓ Logged out of github.com account monalisa\n! Authentication token was not revoked.\n",
		},
		{
			name:       "no-revoke keeps its warning for an OAuth token",
			opts:       &LogoutOptions{NoRevoke: true},
			cfgHosts:   []hostUsers{{"github.com", []user{{"monalisa", "gho_saved"}}}},
			wantHosts:  "{}\n",
			wantStderr: "✓ Logged out of github.com account monalisa\n! Authentication token was not revoked.\n",
		},
		{
			name:       "no-revoke keeps its warning for a PAT",
			opts:       &LogoutOptions{NoRevoke: true},
			cfgHosts:   []hostUsers{{"github.com", []user{{"monalisa", "ghp_saved"}}}},
			wantHosts:  "{}\n",
			wantStderr: "✓ Logged out of github.com account monalisa\n! Authentication token was not revoked.\n",
		},
		{
			name:          "no-revoke does not require resolving the saved credential",
			opts:          &LogoutOptions{NoRevoke: true},
			initialConfig: "hosts:\n  github.com:\n    user: monalisa\n    users:\n      monalisa: {}\n",
			assertToken: func(t *testing.T, cfg gh.Config) {
				require.Empty(t, cfg.Authentication().UsersForHost("github.com"))
				require.Empty(t, cfg.Authentication().Hosts())
			},
			wantStderr: "✓ Logged out of github.com account monalisa\n! Authentication token was not revoked.\n",
		},
		{
			name:          "OAuth revocation proceeds without the advisory lock",
			opts:          &LogoutOptions{},
			cfgHosts:      []hostUsers{{"github.com", []user{{"monalisa", "gho_saved"}}}},
			setupConfig:   expiredRefreshableCredential(false),
			lockErr:       errors.New("locking unavailable"),
			httpStatus:    204,
			wantHTTPHost:  "api.github.com",
			wantHTTPToken: "gho_saved",
			wantHosts:     "{}\n",
			assertToken:   hasNoToken("github.com"),
			wantStderr:    "✓ Revoked GitHub CLI OAuth token for monalisa (github.com)\n✓ Logged out of github.com account monalisa\n",
		},
		{
			name:        "PAT logout does not require the advisory lock",
			opts:        &LogoutOptions{},
			cfgHosts:    []hostUsers{{"github.com", []user{{"monalisa", "ghp_saved"}}}},
			lockErr:     errors.New("locking unavailable"),
			wantHosts:   "{}\n",
			assertToken: hasNoToken("github.com"),
			wantStderr:  "✓ Logged out of github.com account monalisa\n! Personal access token was not revoked.\n  Revoke it at https://github.com/settings/tokens\n",
		},
		{
			name:        "client setup failure retains credentials",
			opts:        &LogoutOptions{},
			cfgHosts:    []hostUsers{{"github.com", []user{{"monalisa", "gho_saved"}}}},
			clientErr:   errors.New("client construction failed"),
			retain:      true,
			assertToken: hasActiveToken("github.com", "gho_saved"),
			wantErr:     "client construction failed" + logoutRetryHint,
		},
		{
			name:          "network failure retains credentials",
			opts:          &LogoutOptions{},
			cfgHosts:      []hostUsers{{"github.com", []user{{"monalisa", "gho_saved"}}}},
			httpErr:       context.DeadlineExceeded,
			wantHTTPHost:  "api.github.com",
			wantHTTPToken: "gho_saved",
			retain:        true,
			assertToken:   hasActiveToken("github.com", "gho_saved"),
			wantErr:       "failed to revoke GitHub CLI OAuth token: request timed out" + logoutRetryHint,
		},
		{
			name:     "server failure retains a refreshable credential",
			opts:     &LogoutOptions{},
			cfgHosts: []hostUsers{{"github.com", []user{{"monalisa", "gho_saved"}}}},
			setupConfig: func(t *testing.T, cfg gh.Config) {
				_, err := cfg.Authentication().LoginRefreshable("github.com", "monalisa",
					gh.Credential{Token: "gho_saved", RefreshToken: "ghr_saved"}, "ssh", false)
				require.NoError(t, err)
			},
			httpStatus:    500,
			wantHTTPHost:  "api.github.com",
			wantHTTPToken: "gho_saved",
			retain:        true,
			assertToken: func(t *testing.T, cfg gh.Config) {
				credential, err := cfg.Authentication().TokenForUser("github.com", "monalisa")
				require.NoError(t, err)
				require.Equal(t, "gho_saved", credential.Token)
				require.Equal(t, "ghr_saved", credential.RefreshToken)
			},
			wantErr: "failed to revoke GitHub CLI OAuth token: HTTP 500 (Internal Server Error)" + logoutRetryHint,
		},
		{
			name:     "does not refresh when revocation succeeds despite stored expiry",
			opts:     &LogoutOptions{},
			cfgHosts: []hostUsers{{"github.com", []user{{"monalisa", "gho_saved"}}}},
			setupConfig: func(t *testing.T, cfg gh.Config) {
				_, err := cfg.Authentication().LoginRefreshable("github.com", "monalisa",
					gh.Credential{
						Token: "gho_saved", RefreshToken: "ghr_saved",
						ExpiresAt: new(time.Unix(1, 0)),
					}, "ssh", true)
				require.NoError(t, err)
				cfg.Authentication().SetTokenRefresher(&ghmock.TokenRefresherMock{
					RefreshFunc: func(string, string) (gh.RefreshableCredential, error) {
						t.Error("logout must not refresh the saved credential")
						return gh.RefreshableCredential{}, errors.New("unexpected token refresh")
					},
				})
			},
			httpStatus:    204,
			wantHTTPHost:  "api.github.com",
			wantHTTPToken: "gho_saved",
			wantHosts:     "{}\n",
			assertToken: func(t *testing.T, cfg gh.Config) {
				_, err := cfg.Authentication().TokenForUser("github.com", "monalisa")
				require.Error(t, err)
				require.Empty(t, cfg.Authentication().ActiveToken("github.com").Token)
			},
			wantStderr: "✓ Revoked GitHub CLI OAuth token for monalisa (github.com)\n✓ Logged out of github.com account monalisa\n",
		},
		{
			name:     "refreshes the selected inactive pair after 404 without switching accounts",
			opts:     &LogoutOptions{Username: "monalisa"},
			cfgHosts: []hostUsers{{"github.com", []user{{"monalisa", "gho_saved"}, {"hubot", "ghp_other"}}}},
			setupConfig: func(t *testing.T, cfg gh.Config) {
				expiredRefreshableCredential(false)(t, cfg)
				require.NoError(t, cfg.Authentication().SwitchUser("github.com", "hubot"))
			},
			httpStatus:    404,
			refreshStatus: 200,
			refreshBody:   `{"access_token":"gho_rotated","refresh_token":"ghr_rotated","expires_in":28800,"token_type":"bearer"}`,
			retryStatus:   204,
			wantHTTPHost:  "api.github.com",
			wantHTTPToken: "gho_saved",
			wantHosts:     "github.com:\n    users:\n        hubot:\n            oauth_token: ghp_other\n    git_protocol: ssh\n    user: hubot\n    oauth_token: ghp_other\n",
			assertToken:   hasActiveToken("github.com", "ghp_other"),
			wantStderr:    "✓ Revoked GitHub CLI OAuth token for monalisa (github.com)\n✓ Logged out of github.com account monalisa\n",
		},
		{
			name:          "refreshes an expired keyring pair on the selected GHES host",
			opts:          &LogoutOptions{},
			cfgHosts:      []hostUsers{{"enterprise.example.com", []user{{"monalisa", "gho_saved"}}}},
			setupConfig:   expiredRefreshableCredentialForHost("enterprise.example.com", true),
			lockErr:       errors.New("locking unavailable"),
			httpStatus:    404,
			refreshStatus: 200,
			refreshBody:   `{"access_token":"gho_rotated","refresh_token":"ghr_rotated","expires_in":28800,"token_type":"bearer"}`,
			retryStatus:   204,
			wantHTTPHost:  "enterprise.example.com",
			wantHTTPToken: "gho_saved",
			wantHosts:     "{}\n",
			assertToken:   hasNoToken("enterprise.example.com"),
			wantStderr:    "✓ Revoked GitHub CLI OAuth token for monalisa (enterprise.example.com)\n✓ Logged out of enterprise.example.com account monalisa\n",
			gitHostname:   "enterprise.example.com",
		},
		{
			name:          "failed deletion after refresh retains the replacement pair for retry",
			opts:          &LogoutOptions{},
			cfgHosts:      []hostUsers{{"github.com", []user{{"monalisa", "gho_saved"}}}},
			setupConfig:   expiredRefreshableCredential(false),
			lockErr:       errors.New("locking unavailable"),
			httpStatus:    404,
			refreshStatus: 200,
			refreshBody:   `{"access_token":"gho_rotated","refresh_token":"ghr_rotated","expires_in":28800,"token_type":"bearer"}`,
			retryStatus:   500,
			wantHTTPHost:  "api.github.com",
			wantHTTPToken: "gho_saved",
			assertToken:   hasSavedPair("github.com", "gho_rotated", "ghr_rotated", gh.TokenSourceRefreshableOAuthToken),
			wantErr:       "failed to revoke GitHub CLI OAuth token: HTTP 500 (Internal Server Error)" + logoutRetryHint,
		},
		{
			name:          "a second 404 keeps the renewed keyring pair without refreshing again",
			opts:          &LogoutOptions{},
			cfgHosts:      []hostUsers{{"github.com", []user{{"monalisa", "gho_saved"}}}},
			setupConfig:   expiredRefreshableCredential(true),
			httpStatus:    404,
			refreshStatus: 200,
			refreshBody:   `{"access_token":"gho_rotated","refresh_token":"ghr_rotated","expires_in":28800,"token_type":"bearer"}`,
			retryStatus:   404,
			wantHTTPHost:  "api.github.com",
			wantHTTPToken: "gho_saved",
			assertToken:   hasSavedPair("github.com", "gho_rotated", "ghr_rotated", gh.TokenSourceKeyring),
			wantErr:       "failed to revoke GitHub CLI OAuth token: HTTP 404 (Not Found)" + logoutRetryHint,
		},
		{
			name:          "a refresh timeout retains the original pair",
			opts:          &LogoutOptions{},
			cfgHosts:      []hostUsers{{"github.com", []user{{"monalisa", "gho_saved"}}}},
			setupConfig:   expiredRefreshableCredential(false),
			httpStatus:    404,
			refreshErr:    context.DeadlineExceeded,
			wantHTTPHost:  "api.github.com",
			wantHTTPToken: "gho_saved",
			retain:        true,
			assertToken:   hasSavedPair("github.com", "gho_saved", "ghr_saved", gh.TokenSourceRefreshableOAuthToken),
			wantErr:       "could not refresh token for revocation: request timed out" + logoutRetryHint,
		},
		{
			name:          "a canceled refresh retains the original pair",
			opts:          &LogoutOptions{},
			cfgHosts:      []hostUsers{{"github.com", []user{{"monalisa", "gho_saved"}}}},
			setupConfig:   expiredRefreshableCredential(false),
			httpStatus:    404,
			refreshErr:    context.Canceled,
			wantHTTPHost:  "api.github.com",
			wantHTTPToken: "gho_saved",
			retain:        true,
			assertToken:   hasSavedPair("github.com", "gho_saved", "ghr_saved", gh.TokenSourceRefreshableOAuthToken),
			wantErr:       "could not refresh token for revocation: context canceled" + logoutRetryHint,
		},
		{
			name:          "a rejected refresh retains the original pair without exposing credentials",
			opts:          &LogoutOptions{},
			cfgHosts:      []hostUsers{{"github.com", []user{{"monalisa", "gho_saved"}}}},
			setupConfig:   expiredRefreshableCredential(false),
			httpStatus:    404,
			refreshStatus: 200,
			refreshBody:   `{"error":"bad_refresh_token","error_description":"rejected ghr_saved and gho_saved"}`,
			wantHTTPHost:  "api.github.com",
			wantHTTPToken: "gho_saved",
			retain:        true,
			assertToken:   hasSavedPair("github.com", "gho_saved", "ghr_saved", gh.TokenSourceRefreshableOAuthToken),
			wantErr:       "could not refresh token for revocation: refresh token is invalid or expired" + logoutRetryHint,
		},
		{
			name:          "a failed replacement save revokes the unsaved pair and reports reauthentication",
			saveFails:     true,
			opts:          &LogoutOptions{},
			cfgHosts:      []hostUsers{{"github.com", []user{{"monalisa", "gho_saved"}}}},
			setupConfig:   expiredRefreshableCredential(false),
			httpStatus:    404,
			refreshStatus: 200,
			refreshBody:   `{"access_token":"gho_rotated","refresh_token":"ghr_rotated","expires_in":28800,"token_type":"bearer"}`,
			retryStatus:   204,
			wantHTTPHost:  "api.github.com",
			wantHTTPToken: "gho_saved",
			wantErrMatch:  regexp.MustCompile(`(?s)^could not save refreshed credentials: .*config\.yml.*Sign in again with:\n  gh auth login --hostname github.com$`),
			wantStderr:    "✓ Revoked GitHub CLI OAuth token for monalisa (github.com)\n",
		},
		{
			name:          "an unsaved replacement cleanup failure reports both errors",
			opts:          &LogoutOptions{},
			cfgHosts:      []hostUsers{{"github.com", []user{{"monalisa", "gho_saved"}}}},
			setupConfig:   expiredRefreshableCredential(false),
			saveFails:     true,
			httpStatus:    404,
			refreshStatus: 200,
			refreshBody:   `{"access_token":"gho_rotated","refresh_token":"ghr_rotated","expires_in":28800,"token_type":"bearer"}`,
			retryStatus:   500,
			wantHTTPHost:  "api.github.com",
			wantHTTPToken: "gho_saved",
			wantErrMatch:  regexp.MustCompile(`(?s)^could not save refreshed credentials: .*config\.yml.*could not revoke unsaved replacement: HTTP 500.*Sign in again with:\n  gh auth login --hostname github.com$`),
		},
		{
			name:          "refresh does not follow redirects",
			opts:          &LogoutOptions{},
			cfgHosts:      []hostUsers{{"github.com", []user{{"monalisa", "gho_saved"}}}},
			setupConfig:   expiredRefreshableCredential(false),
			httpStatus:    404,
			refreshStatus: 302,
			refreshBody:   `{}`,
			wantHTTPHost:  "api.github.com",
			wantHTTPToken: "gho_saved",
			retain:        true,
			assertToken:   hasSavedPair("github.com", "gho_saved", "ghr_saved", gh.TokenSourceRefreshableOAuthToken),
			wantErr:       "could not refresh token for revocation" + logoutRetryHint,
		},
		{
			name:     "refresh stays on the logical host while deletion uses the API gateway",
			opts:     &LogoutOptions{},
			cfgHosts: []hostUsers{{"github.com", []user{{"monalisa", "gho_saved"}}}},
			setupConfig: func(t *testing.T, cfg gh.Config) {
				expiredRefreshableCredential(false)(t, cfg)
				cfg.Set("github.com", "api_host", "gateway.example.com")
			},
			httpStatus:    404,
			refreshStatus: 200,
			refreshBody:   `{"access_token":"gho_rotated","refresh_token":"ghr_rotated","expires_in":28800,"token_type":"bearer"}`,
			retryStatus:   204,
			wantHTTPHost:  "gateway.example.com",
			wantHTTPToken: "gho_saved",
			wantHosts:     "{}\n",
			assertToken:   hasNoToken("github.com"),
			wantStderr:    "✓ Revoked GitHub CLI OAuth token for monalisa (github.com)\n✓ Logged out of github.com account monalisa\n",
		},
		{
			name:     "reports revocation even when local configuration cannot be written",
			opts:     &LogoutOptions{},
			cfgHosts: []hostUsers{{"github.com", []user{{"monalisa", "gho_saved"}}}},
			setupConfig: func(t *testing.T, cfg gh.Config) {
				configFile := filepath.Join(os.Getenv("GH_CONFIG_DIR"), "config.yml")
				require.NoError(t, os.Remove(configFile))
				require.NoError(t, os.Mkdir(configFile, 0o700))
			},
			httpStatus:    204,
			wantHTTPHost:  "api.github.com",
			wantHTTPToken: "gho_saved",
			wantErrMatch:  regexp.MustCompile(`^[^\r\n]*config\.yml[^\r\n]*$`),
			wantStderr:    "✓ Revoked GitHub CLI OAuth token for monalisa (github.com)\n",
		},
		{
			name:     "environment token blocks even local-only logout",
			opts:     &LogoutOptions{NoRevoke: true},
			cfgHosts: []hostUsers{{"github.com", []user{{"monalisa", "gho_saved"}}}},
			setupConfig: func(t *testing.T, cfg gh.Config) {
				cfg.Authentication().SetActiveToken("gho_environment", "GH_TOKEN")
			},
			retain: true,
			assertToken: func(t *testing.T, cfg gh.Config) {
				credential, err := cfg.Authentication().TokenForUser("github.com", "monalisa")
				require.NoError(t, err)
				require.Equal(t, "gho_saved", credential.Token)
			},
			wantErr:    cmdutil.SilentError.Error(),
			wantStderr: "The value of the GH_TOKEN environment variable is being used for authentication.\nTo erase credentials stored in GitHub CLI, first clear the value from the environment.\n",
		},
		{
			name:     "configured API gateway receives the request",
			opts:     &LogoutOptions{},
			cfgHosts: []hostUsers{{"github.com", []user{{"monalisa", "gho_saved"}}}},
			setupConfig: func(t *testing.T, cfg gh.Config) {
				cfg.Set("github.com", "api_host", "gateway.example.com")
			},
			httpStatus:    204,
			wantHTTPHost:  "gateway.example.com",
			wantHTTPToken: "gho_saved",
			wantHosts:     "{}\n",
			wantStderr:    "✓ Revoked GitHub CLI OAuth token for monalisa (github.com)\n✓ Logged out of github.com account monalisa\n",
		},
		{
			name:     "multi-account warns when saved identity references logged-out account without deleting it",
			opts:     &LogoutOptions{NoRevoke: true, MultiAccount: true},
			cfgHosts: []hostUsers{{"github.com", []user{{"monalisa", "gho_saved"}}}},
			setupConfig: func(t *testing.T, _ gh.Config) {
				store := identity.NewStore(identity.StoreOptions{ConfigDir: os.Getenv("GH_CONFIG_DIR")})
				_, err := store.CreateIdentity(t.Context(), identity.Identity{Name: "work", Host: "github.com", Account: "monalisa"})
				require.NoError(t, err)
			},
			assertToken: func(t *testing.T, _ gh.Config) {
				store := identity.NewStore(identity.StoreOptions{ConfigDir: os.Getenv("GH_CONFIG_DIR")})
				got, err := store.GetIdentity("work")
				require.NoError(t, err)
				require.Equal(t, "monalisa", got.Account)
			},
			wantHosts: "{}\n",
			wantStderr: "✓ Logged out of github.com account monalisa\n" +
				"! Authentication token was not revoked.\n" +
				"! Saved identity work still references github.com account monalisa.\n" +
				"  Bound scopes using it will fail until you run `gh auth login --hostname github.com` or `gh auth identity delete work`.\n",
		},
		{
			name:     "multi-account ignores unreadable identity store during logout",
			opts:     &LogoutOptions{NoRevoke: true, MultiAccount: true},
			cfgHosts: []hostUsers{{"github.com", []user{{"monalisa", "gho_saved"}}}},
			setupConfig: func(t *testing.T, _ gh.Config) {
				identDir := filepath.Join(os.Getenv("GH_CONFIG_DIR"), "identities")
				require.NoError(t, os.MkdirAll(identDir, 0o700))
				require.NoError(t, os.WriteFile(filepath.Join(identDir, "broken.gitconfig"), []byte("[broken"), 0o600))
			},
			wantHosts:  "{}\n",
			wantStderr: "✓ Logged out of github.com account monalisa\n! Authentication token was not revoked.\n",
		},
		{
			name:     "multi-account disabled emits no identity warning on logout",
			opts:     &LogoutOptions{NoRevoke: true, MultiAccount: false},
			cfgHosts: []hostUsers{{"github.com", []user{{"monalisa", "gho_saved"}}}},
			setupConfig: func(t *testing.T, _ gh.Config) {
				store := identity.NewStore(identity.StoreOptions{ConfigDir: os.Getenv("GH_CONFIG_DIR")})
				_, err := store.CreateIdentity(t.Context(), identity.Identity{Name: "work", Host: "github.com", Account: "monalisa"})
				require.NoError(t, err)
			},
			wantHosts:  "{}\n",
			wantStderr: "✓ Logged out of github.com account monalisa\n! Authentication token was not revoked.\n",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, readConfigs := config.NewIsolatedTestConfig(t, tt.initialConfig)

			for _, hostUsers := range tt.cfgHosts {
				for _, user := range hostUsers.users {
					_, err := cfg.Authentication().Login(
						string(hostUsers.host),
						user.name,
						user.token, "ssh", tt.secureStorage,
					)
					require.NoError(t, err)
				}
			}
			if tt.setupConfig != nil {
				tt.setupConfig(t, cfg)
			}
			if tt.saveFails {
				configFile := filepath.Join(os.Getenv("GH_CONFIG_DIR"), "config.yml")
				require.NoError(t, os.Remove(configFile))
				require.NoError(t, os.Mkdir(configFile, 0o700))
			}
			var before bytes.Buffer
			readConfigs(io.Discard, &before)
			var commandCfg gh.Config = cfg
			if tt.lockErr != nil {
				commandCfg = &ghmock.ConfigMock{
					AuthenticationFunc: func() gh.AuthConfig {
						return logoutLockErrorAuthConfig{AuthConfig: cfg.Authentication(), lockErr: tt.lockErr}
					},
				}
			}
			tt.opts.Config = func() (gh.Config, error) {
				return commandCfg, nil
			}
			if tt.opts.MultiAccount && tt.opts.IdentityStore == nil {
				tt.opts.IdentityStore = func() *identity.Store {
					return identity.NewStore(identity.StoreOptions{ConfigDir: os.Getenv("GH_CONFIG_DIR")})
				}
			}

			ios, _, stdout, stderr := iostreams.Test()
			ios.SetStdinTTY(false)
			ios.SetStdoutTTY(false)
			tt.opts.IO = ios
			tt.opts.Context = context.Background()
			reg := &httpmock.Registry{}
			defer reg.Verify(t)
			requests := 0
			refreshRequests := 0
			if tt.refreshStatus != 0 || tt.refreshErr != nil {
				reg.Register(httpmock.REST("POST", "login/oauth/access_token"), func(req *http.Request) (*http.Response, error) {
					defer req.Body.Close()
					refreshRequests++
					require.Equal(t, 1, requests, "refresh must follow the first failed DELETE")
					host := tt.opts.Hostname
					if host == "" {
						host = tt.cfgHosts[0].host
					}
					require.Equal(t, host, req.URL.Host)
					require.Empty(t, req.Header.Get("Authorization"))
					body, err := io.ReadAll(req.Body)
					require.NoError(t, err)
					values, err := url.ParseQuery(string(body))
					require.NoError(t, err)
					require.Equal(t, "refresh_token", values.Get("grant_type"))
					require.Equal(t, "ghr_saved", values.Get("refresh_token"))
					require.NotEmpty(t, values.Get("client_id"))
					require.NotEmpty(t, values.Get("client_secret"))
					deadline, ok := req.Context().Deadline()
					require.True(t, ok)
					require.LessOrEqual(t, time.Until(deadline), 15*time.Second)
					if tt.refreshErr != nil {
						return nil, tt.refreshErr
					}
					return &http.Response{
						StatusCode: tt.refreshStatus,
						Header: http.Header{
							"Content-Type": {"application/json"},
							"Location":     {"https://other.example.com/login/oauth/access_token"},
						},
						Body: io.NopCloser(strings.NewReader(tt.refreshBody)), Request: req,
					}, nil
				})
			}
			if tt.wantHTTPHost != "" {
				deleteResponse := func(req *http.Request) (*http.Response, error) {
					defer req.Body.Close()
					requests++
					require.Equal(t, http.MethodDelete, req.Method)
					require.Equal(t, tt.wantHTTPHost, req.URL.Host)
					require.True(t, strings.HasSuffix(req.URL.Path, "/token"))
					body, err := io.ReadAll(req.Body)
					require.NoError(t, err)
					token := tt.wantHTTPToken
					status := tt.httpStatus
					if requests == 2 {
						token = "gho_rotated"
						status = tt.retryStatus
						if !tt.saveFails {
							host := tt.cfgHosts[0].host
							credential, err := cfg.Authentication().TokenForUser(host, "monalisa")
							require.NoError(t, err)
							require.Equal(t, "gho_rotated", credential.Token, "save must precede the second DELETE")
							require.Equal(t, "ghr_rotated", credential.RefreshToken)
						}
					}
					require.JSONEq(t, fmt.Sprintf(`{"access_token":%q}`, token), string(body))
					if tt.httpErr != nil {
						return nil, tt.httpErr
					}
					return &http.Response{
						StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}},
						Body: io.NopCloser(strings.NewReader(`{"message":"Not Found"}`)), Request: req,
					}, nil
				}
				reg.Register(httpmock.MatchAny, deleteResponse)
				if tt.retryStatus != 0 {
					reg.Register(httpmock.MatchAny, deleteResponse)
				}
			}
			tt.opts.OAuthAppHttpClient = func() (*http.Client, error) {
				if tt.clientErr != nil {
					return nil, tt.clientErr
				}
				require.NotEmpty(t, tt.wantHTTPHost, "unexpected revocation client construction")
				return &http.Client{Transport: reg}, nil
			}
			gitHostname := ""
			if tt.wantErr == "" && tt.wantErrMatch == nil {
				gitHostname = tt.gitHostname
				if gitHostname == "" {
					gitHostname = "github.com"
				}
			}
			tt.opts.GitClient = stubCredentialReject(t, gitHostname, tt.gitExitStatus, func() {
				var hosts bytes.Buffer
				readConfigs(io.Discard, &hosts)
				require.Equal(t, tt.wantHosts, hosts.String(), "local logout must precede Git credential rejection")
			})

			err := logoutRun(tt.opts)
			require.Empty(t, stdout.String())
			if tt.wantHTTPHost != "" {
				wantRequests := 1
				if tt.retryStatus != 0 {
					wantRequests++
				}
				require.Equal(t, wantRequests, requests)
			}
			wantRefreshes := 0
			if tt.refreshStatus != 0 || tt.refreshErr != nil {
				wantRefreshes = 1
			}
			require.Equal(t, wantRefreshes, refreshRequests)
			if tt.wantErr != "" || tt.wantErrMatch != nil {
				if tt.wantErrMatch != nil {
					require.Error(t, err)
					require.Regexp(t, tt.wantErrMatch, err.Error())
					if !tt.retain {
						require.NotContains(t, err.Error(), "Local credentials were kept")
					}
				} else {
					require.EqualError(t, err, tt.wantErr)
				}
				if tt.retain {
					var after bytes.Buffer
					readConfigs(io.Discard, &after)
					require.Equal(t, before.String(), after.String())
				}
				if tt.assertToken != nil {
					tt.assertToken(t, cfg)
				}
				if tt.wantStderr != "" {
					require.Equal(t, tt.wantStderr, stderr.String())
				} else {
					require.Empty(t, stderr.String())
				}
				return
			} else {
				require.NoError(t, err)
			}

			if tt.wantStderr != "" {
				require.Equal(t, tt.wantStderr, stderr.String())
			} else if tt.wantErrOut == nil {
				require.Equal(t, "", stderr.String())
			} else {
				require.True(t, tt.wantErrOut.MatchString(stderr.String()), stderr.String())
			}

			hostsBuf := bytes.Buffer{}
			readConfigs(io.Discard, &hostsBuf)

			require.Equal(t, tt.wantHosts, hostsBuf.String())

			if tt.assertToken != nil {
				tt.assertToken(t, cfg)
			}
		})
	}
}

func stubCredentialReject(t *testing.T, hostname string, exitStatus int, verifyLogout func()) *git.Client {
	t.Helper()
	cs, restoreRun := run.Stub()
	t.Cleanup(func() { restoreRun(t) })
	if hostname != "" {
		cs.Register(`git credential reject`, exitStatus, "", func([]string) { verifyLogout() })
	}
	prepareCmd := run.PrepareCmd
	run.PrepareCmd = func(cmd *exec.Cmd) run.Runnable {
		require.Equal(t, []string{"credential", "reject"}, cmd.Args[1:])
		require.NotNil(t, cmd.Stdin)
		input, err := io.ReadAll(cmd.Stdin)
		require.NoError(t, err)
		require.Equal(t, "protocol=https\nhost="+hostname+"\n", string(input))
		return prepareCmd(cmd)
	}
	return &git.Client{GitPath: "some/path/git"}
}

type logoutLockErrorAuthConfig struct {
	gh.AuthConfig
	lockErr error
}

func (c logoutLockErrorAuthConfig) LogoutWithCredential(hostname, username string, beforeLogout func(gh.Credential, error, func(gh.RefreshableCredential) error) error) error {
	return c.AuthConfig.LogoutWithCredential(hostname, username, func(credential gh.Credential, _ error, save func(gh.RefreshableCredential) error) error {
		return beforeLogout(credential, c.lockErr, save)
	})
}

func expiredRefreshableCredential(secure bool) func(*testing.T, gh.Config) {
	return expiredRefreshableCredentialForHost("github.com", secure)
}

func expiredRefreshableCredentialForHost(hostname string, secure bool) func(*testing.T, gh.Config) {
	return func(t *testing.T, cfg gh.Config) {
		t.Helper()
		_, err := cfg.Authentication().LoginRefreshable(hostname, "monalisa", gh.Credential{
			Token: "gho_saved", RefreshToken: "ghr_saved", ExpiresAt: new(time.Unix(1, 0)),
		}, "ssh", secure)
		require.NoError(t, err)
	}
}

func hasSavedPair(hostname, accessToken, refreshToken, source string) tokenAssertion {
	return func(t *testing.T, cfg gh.Config) {
		t.Helper()
		credential, err := cfg.Authentication().TokenForUser(hostname, "monalisa")
		require.NoError(t, err)
		require.Equal(t, accessToken, credential.Token)
		require.Equal(t, refreshToken, credential.RefreshToken)
		require.Equal(t, source, credential.Source)
		if source == gh.TokenSourceRefreshableOAuthToken {
			data, err := os.ReadFile(filepath.Join(os.Getenv("GH_CONFIG_DIR"), "hosts.yml"))
			require.NoError(t, err)
			require.Contains(t, string(data), "access_token: "+accessToken)
			require.Contains(t, string(data), "refresh_token: "+refreshToken)
		}
	}
}

func hasNoToken(hostname string) tokenAssertion {
	return func(t *testing.T, cfg gh.Config) {
		t.Helper()

		token := cfg.Authentication().ActiveToken(hostname).Token
		require.Empty(t, token)
	}
}

func hasActiveToken(hostname string, expectedToken string) tokenAssertion {
	return func(t *testing.T, cfg gh.Config) {
		t.Helper()

		token := cfg.Authentication().ActiveToken(hostname).Token
		require.Equal(t, expectedToken, token)
	}
}
