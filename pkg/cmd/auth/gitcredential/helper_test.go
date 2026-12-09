package login

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/MakeNowJust/heredoc"
	"github.com/cli/cli/v2/git"
	"github.com/cli/cli/v2/internal/authresolve"
	ghconfig "github.com/cli/cli/v2/internal/config"
	"github.com/cli/cli/v2/internal/gh"
	ghmock "github.com/cli/cli/v2/internal/gh/mock"
	"github.com/cli/cli/v2/internal/identity"
	"github.com/cli/cli/v2/internal/keyring"
	"github.com/cli/cli/v2/pkg/cmdutil"
	"github.com/cli/cli/v2/pkg/iostreams"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type tinyConfig map[string]string

type stubScopeProvider struct {
	matches map[string]authresolve.ScopeMatch
	err     error
}

type noKeyringConfig struct {
	gh.Config
	t *testing.T
}

func (c *noKeyringConfig) Authentication() gh.AuthConfig {
	return &noKeyringAuthConfig{AuthConfig: c.Config.Authentication(), t: c.t}
}

type noKeyringAuthConfig struct {
	gh.AuthConfig
	t *testing.T
}

func (a *noKeyringAuthConfig) TokenFromKeyring(host string) (string, error) {
	a.t.Fatalf("unexpected TokenFromKeyring(%q) call when GH_TOKEN is set", host)
	return "", keyring.ErrNotFound
}

func (a *noKeyringAuthConfig) TokenFromKeyringForUser(host, user string) (string, error) {
	a.t.Fatalf("unexpected TokenFromKeyringForUser(%q, %q) call when GH_TOKEN is set", host, user)
	return "", keyring.ErrNotFound
}

func (a *noKeyringAuthConfig) HasStoredHostConfig(host string) bool {
	a.t.Fatalf("unexpected HasStoredHostConfig(%q) call when GH_TOKEN is set", host)
	return false
}

func (s *stubScopeProvider) ResolveScope(_ context.Context, host string) (authresolve.ScopeMatch, bool, error) {
	if s.err != nil {
		return authresolve.ScopeMatch{}, false, s.err
	}
	m, ok := s.matches[strings.ToLower(host)]
	return m, ok, nil
}

func (s *stubScopeProvider) ResolvePathScope(ctx context.Context, host string) (authresolve.ScopeMatch, bool, error) {
	return s.ResolveScope(ctx, host)
}

func (s *stubScopeProvider) HasOwnerBindings(string) bool { return false }

func (s *stubScopeProvider) ResolveScopeForOwner(ctx context.Context, host, _ string) (authresolve.ScopeMatch, bool, error) {
	return s.ResolveScope(ctx, host)
}

type tinyFullConfig struct {
	gh.Config
	auth *tinyAuthConfig
}

func (c *tinyFullConfig) Authentication() gh.AuthConfig { return c.auth }

type tinyAuthConfig struct {
	gh.AuthConfig
	tc tinyConfig
}

func (c *tinyAuthConfig) EnvToken(host string) (gh.Credential, bool) {
	src := c.tc["_source"]
	tok := c.tc[fmt.Sprintf("%s:%s", host, "oauth_token")]
	if tok != "" && strings.HasSuffix(src, "_TOKEN") {
		return gh.Credential{Token: tok, Source: src}, true
	}
	return gh.Credential{}, false
}

func (c *tinyAuthConfig) ActiveToken(host string) gh.Credential {
	cred, _, _ := c.ActiveTokenWithRefresh(host)
	return cred
}

func (c *tinyAuthConfig) ActiveTokenWithRefresh(host string) (gh.Credential, gh.RefreshStatus, error) {
	status := gh.RefreshStatusInapplicable
	switch c.tc["_refresh_status"] {
	case "expired":
		status = gh.RefreshStatusExpired
	}
	return gh.Credential{
		Token:        c.tc[fmt.Sprintf("%s:%s", host, "oauth_token")],
		Source:       c.tc["_source"],
		RefreshToken: c.tc["_refresh_token"],
	}, status, nil
}

func (c *tinyAuthConfig) ActiveUser(host string) (string, error) {
	return c.tc[fmt.Sprintf("%s:%s", host, "user")], nil
}

func (c *tinyAuthConfig) UsersForHost(string) []string { return nil }
func (c *tinyAuthConfig) TokenForUser(string, string) (gh.Credential, error) {
	return gh.Credential{}, nil
}
func (c *tinyAuthConfig) TokenForUserWithRefresh(string, string) (gh.Credential, gh.RefreshStatus, error) {
	return gh.Credential{}, gh.RefreshStatusInapplicable, nil
}
func (c *tinyAuthConfig) HostForAPIHost(string) (string, bool) { return "", false }
func (c *tinyAuthConfig) Hosts() []string {
	seen := map[string]struct{}{}
	var hosts []string
	for k := range c.tc {
		if h, _, ok := strings.Cut(k, ":"); ok && h != "" {
			if _, dup := seen[h]; !dup {
				seen[h] = struct{}{}
				hosts = append(hosts, h)
			}
		}
	}
	return hosts
}
func (c *tinyAuthConfig) HasStoredHostConfig(host string) bool {
	return c.tc[fmt.Sprintf("%s:oauth_token", host)] != "" || c.tc[fmt.Sprintf("%s:user", host)] != ""
}

func tinyOpts(op string, cfg tinyConfig) CredentialOptions {
	base := ghconfig.NewMockConfig()
	fc := &tinyFullConfig{Config: base, auth: &tinyAuthConfig{AuthConfig: base.Authentication(), tc: cfg}}
	cfgFunc := func() (gh.Config, error) { return fc, nil }
	return CredentialOptions{
		Operation: op,
		Config:    cfgFunc,
		Resolver:  authresolve.New(cfgFunc),
	}
}

func TestNewCmdCredential(t *testing.T) {
	tests := []struct {
		name          string
		args          []string
		envAccount    string
		wantOp        string
		wantSelection authresolve.Selection
		wantErr       bool
	}{
		{
			name:          "get without GH_ACCOUNT clears selection",
			args:          []string{"get"},
			envAccount:    "",
			wantOp:        "get",
			wantSelection: authresolve.Selection{},
		},
		{
			name:          "get reads GH_ACCOUNT",
			args:          []string{"get"},
			envAccount:    "bob",
			wantOp:        "get",
			wantSelection: authresolve.Selection{Account: "bob", Source: authresolve.SourceEnvAccount},
		},
		{
			name:    "missing operation argument errors",
			args:    []string{},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("GH_ACCOUNT", tt.envAccount)

			ios, _, _, _ := iostreams.Test()
			cfgFunc := func() (gh.Config, error) { return ghconfig.NewMockConfig(), nil }
			resolver := authresolve.New(cfgFunc)
			f := &cmdutil.Factory{
				IOStreams:       ios,
				Config:          cfgFunc,
				AccountResolver: resolver,
			}

			var gotOpts *CredentialOptions
			cmd := NewCmdCredential(f, func(opts *CredentialOptions) error {
				gotOpts = opts
				return nil
			})
			cmd.SetArgs(tt.args)
			cmd.SetOut(&bytes.Buffer{})
			cmd.SetErr(&bytes.Buffer{})

			_, err := cmd.ExecuteC()
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.NotNil(t, gotOpts)
			assert.Equal(t, tt.wantOp, gotOpts.Operation)
			assert.Equal(t, tt.wantSelection, resolver.Selection())
		})
	}
}

func Test_helperRun(t *testing.T) {
	tests := []struct {
		name          string
		opts          CredentialOptions
		setupResolver func(t *testing.T) (*authresolve.Resolver, func() (gh.Config, error))
		input         string
		wantStdout    string
		wantStderr    string
		wantErr       bool
	}{
		{
			name: "host only, credentials found",
			opts: tinyOpts("get", tinyConfig{
				"_source":                 "/Users/monalisa/.config/gh/hosts.yml",
				"example.com:user":        "monalisa",
				"example.com:oauth_token": "OTOKEN",
			}),
			input: heredoc.Doc(`
				protocol=https
				host=example.com
			`),
			wantErr: false,
			wantStdout: heredoc.Doc(`
				protocol=https
				host=example.com
				username=monalisa
				password=OTOKEN
			`),
			wantStderr: "",
		},
		{
			name: "host plus user",
			opts: tinyOpts("get", tinyConfig{
				"_source":                 "/Users/monalisa/.config/gh/hosts.yml",
				"example.com:user":        "monalisa",
				"example.com:oauth_token": "OTOKEN",
			}),
			input: heredoc.Doc(`
				protocol=https
				host=example.com
				username=monalisa
			`),
			wantErr: false,
			wantStdout: heredoc.Doc(`
				protocol=https
				host=example.com
				username=monalisa
				password=OTOKEN
			`),
			wantStderr: "",
		},
		{
			name: "gist host",
			opts: tinyOpts("get", tinyConfig{
				"_source":                "/Users/monalisa/.config/gh/hosts.yml",
				"github.com:user":        "monalisa",
				"github.com:oauth_token": "OTOKEN",
			}),
			input: heredoc.Doc(`
				protocol=https
				host=gist.github.com
				username=monalisa
			`),
			wantErr: false,
			wantStdout: heredoc.Doc(`
				protocol=https
				host=gist.github.com
				username=monalisa
				password=OTOKEN
			`),
			wantStderr: "",
		},
		{
			name: "url input",
			opts: tinyOpts("get", tinyConfig{
				"_source":                 "/Users/monalisa/.config/gh/hosts.yml",
				"example.com:user":        "monalisa",
				"example.com:oauth_token": "OTOKEN",
			}),
			input: heredoc.Doc(`
				url=https://monalisa@example.com
			`),
			wantErr: false,
			wantStdout: heredoc.Doc(`
				protocol=https
				host=example.com
				username=monalisa
				password=OTOKEN
			`),
			wantStderr: "",
		},
		{
			name: "host only, no credentials found",
			opts: tinyOpts("get", tinyConfig{
				"_source":          "/Users/monalisa/.config/gh/hosts.yml",
				"example.com:user": "monalisa",
			}),
			input: heredoc.Doc(`
				protocol=https
				host=example.com
			`),
			wantErr:    true,
			wantStdout: "",
			wantStderr: "",
		},
		{
			name: "user mismatch",
			opts: tinyOpts("get", tinyConfig{
				"_source":                 "/Users/monalisa/.config/gh/hosts.yml",
				"example.com:user":        "monalisa",
				"example.com:oauth_token": "OTOKEN",
			}),
			input: heredoc.Doc(`
				protocol=https
				host=example.com
				username=hubot
			`),
			wantErr:    true,
			wantStdout: "",
			wantStderr: "",
		},
		{
			name: "no username configured",
			opts: tinyOpts("get", tinyConfig{
				"_source":                 "/Users/monalisa/.config/gh/hosts.yml",
				"example.com:oauth_token": "OTOKEN",
			}),
			input: heredoc.Doc(`
				protocol=https
				host=example.com
			`),
			wantErr: false,
			wantStdout: heredoc.Doc(`
				protocol=https
				host=example.com
				username=x-access-token
				password=OTOKEN
			`),
			wantStderr: "",
		},
		{
			name: "token from env",
			opts: tinyOpts("get", tinyConfig{
				"_source":                 "GITHUB_ENTERPRISE_TOKEN",
				"example.com:oauth_token": "OTOKEN",
			}),
			input: heredoc.Doc(`
				protocol=https
				host=example.com
				username=hubot
			`),
			wantErr: false,
			wantStdout: heredoc.Doc(`
				protocol=https
				host=example.com
				username=x-access-token
				password=OTOKEN
			`),
			wantStderr: "",
		},
		{
			name: "refreshable token, authtype capability present",
			opts: tinyOpts("get", tinyConfig{
				"_source":                 "/Users/monalisa/.config/gh/hosts.yml",
				"_refresh_token":          "RTOKEN",
				"example.com:user":        "monalisa",
				"example.com:oauth_token": "OTOKEN",
			}),
			input: heredoc.Doc(`
				capability[]=authtype
				protocol=https
				host=example.com
			`),
			wantErr: false,
			wantStdout: heredoc.Doc(`
				capability[]=authtype
				protocol=https
				host=example.com
				username=monalisa
				authtype=Basic
				credential=bW9uYWxpc2E6T1RPS0VO
				ephemeral=1
			`),
			wantStderr: "",
		},
		{
			name: "refreshable token, authtype capability absent",
			opts: tinyOpts("get", tinyConfig{
				"_source":                 "/Users/monalisa/.config/gh/hosts.yml",
				"_refresh_token":          "RTOKEN",
				"example.com:user":        "monalisa",
				"example.com:oauth_token": "OTOKEN",
			}),
			input: heredoc.Doc(`
				protocol=https
				host=example.com
			`),
			wantErr: false,
			wantStdout: heredoc.Doc(`
				protocol=https
				host=example.com
				username=monalisa
				password=OTOKEN
			`),
			wantStderr: "WARNING: gh: this git version cannot mark the expiring token as non-cacheable; upgrade to git 2.46 or newer, or avoid a credential caching helper, to prevent a stale token being reused\n",
		},
		{
			name: "non-refreshable token, authtype capability present",
			opts: tinyOpts("get", tinyConfig{
				"_source":                 "/Users/monalisa/.config/gh/hosts.yml",
				"example.com:user":        "monalisa",
				"example.com:oauth_token": "OTOKEN",
			}),
			input: heredoc.Doc(`
				capability[]=authtype
				protocol=https
				host=example.com
			`),
			wantErr: false,
			wantStdout: heredoc.Doc(`
				protocol=https
				host=example.com
				username=monalisa
				password=OTOKEN
			`),
			wantStderr: "",
		},
		{
			name: "expired refresh token",
			opts: tinyOpts("get", tinyConfig{
				"_source":          "/Users/monalisa/.config/gh/hosts.yml",
				"_refresh_status":  "expired",
				"example.com:user": "monalisa",
			}),
			input: heredoc.Doc(`
				protocol=https
				host=example.com
			`),
			wantErr:    true,
			wantStdout: "",
			wantStderr: "the token for example.com has expired; please run 'gh auth login' to re-authenticate\n",
		},
		{
			name: "noop store operation",
			opts: CredentialOptions{
				Operation: "store",
			},
		},
		{
			name: "noop erase operation",
			opts: CredentialOptions{
				Operation: "erase",
			},
		},
		{
			name: "unknown operation",
			opts: CredentialOptions{
				Operation: "unknown",
			},
			wantErr: true,
		},
		{
			name: "resolver selects GH_ACCOUNT override even when git passes another username",
			opts: CredentialOptions{
				Operation: "get",
			},
			setupResolver: func(t *testing.T) (*authresolve.Resolver, func() (gh.Config, error)) {
				cfg, _ := ghconfig.NewIsolatedTestConfig(t, "")
				_, err := cfg.Authentication().Login("github.com", "alice", "ALICE_TOKEN", "", false)
				require.NoError(t, err)
				_, err = cfg.Authentication().Login("github.com", "bob", "BOB_TOKEN", "", false)
				require.NoError(t, err)
				require.NoError(t, cfg.Authentication().SwitchUser("github.com", "alice"))

				cfgFunc := func() (gh.Config, error) { return cfg, nil }
				r := authresolve.New(cfgFunc)
				r.SetSelection(authresolve.Selection{Account: "bob", Source: authresolve.SourceEnvAccount})
				return r, cfgFunc
			},
			input: heredoc.Doc(`
				protocol=https
				host=github.com
				username=alice
			`),
			wantStdout: heredoc.Doc(`
				protocol=https
				host=github.com
				username=bob
				password=BOB_TOKEN
			`),
		},
		{
			name: "resolver honors GH_TOKEN ahead of GH_ACCOUNT",
			opts: CredentialOptions{
				Operation: "get",
			},
			setupResolver: func(t *testing.T) (*authresolve.Resolver, func() (gh.Config, error)) {
				cfg, _ := ghconfig.NewIsolatedTestConfig(t, "")
				_, err := cfg.Authentication().Login("github.com", "bob", "BOB_TOKEN", "", false)
				require.NoError(t, err)
				t.Setenv("GH_TOKEN", "ENV_TOKEN")

				cfgFunc := func() (gh.Config, error) { return cfg, nil }
				r := authresolve.New(cfgFunc)
				r.SetSelection(authresolve.Selection{Account: "bob", Source: authresolve.SourceEnvAccount})
				return r, cfgFunc
			},
			input: heredoc.Doc(`
				protocol=https
				host=github.com
			`),
			wantStdout: heredoc.Doc(`
				protocol=https
				host=github.com
				username=x-access-token
				password=ENV_TOKEN
			`),
		},
		{
			name: "resolver handles gist.github.com with GH_ACCOUNT override",
			opts: CredentialOptions{
				Operation: "get",
			},
			setupResolver: func(t *testing.T) (*authresolve.Resolver, func() (gh.Config, error)) {
				cfg, _ := ghconfig.NewIsolatedTestConfig(t, "")
				_, err := cfg.Authentication().Login("github.com", "bob", "BOB_TOKEN", "", false)
				require.NoError(t, err)

				cfgFunc := func() (gh.Config, error) { return cfg, nil }
				r := authresolve.New(cfgFunc)
				r.SetSelection(authresolve.Selection{Account: "bob", Source: authresolve.SourceEnvAccount})
				return r, cfgFunc
			},
			input: heredoc.Doc(`
				protocol=https
				host=gist.github.com
			`),
			wantStdout: heredoc.Doc(`
				protocol=https
				host=gist.github.com
				username=bob
				password=BOB_TOKEN
			`),
		},
		{
			name: "resolver handles GHES gist host with GH_ACCOUNT override",
			opts: CredentialOptions{
				Operation: "get",
			},
			setupResolver: func(t *testing.T) (*authresolve.Resolver, func() (gh.Config, error)) {
				cfg, _ := ghconfig.NewIsolatedTestConfig(t, "")
				_, err := cfg.Authentication().Login("ghe.internal", "alice-ghe", "ALICE_GHE", "", false)
				require.NoError(t, err)
				_, err = cfg.Authentication().Login("ghe.internal", "bob-ghe", "BOB_GHE", "", false)
				require.NoError(t, err)
				require.NoError(t, cfg.Authentication().SwitchUser("ghe.internal", "alice-ghe"))

				cfgFunc := func() (gh.Config, error) { return cfg, nil }
				r := authresolve.New(cfgFunc)
				r.SetSelection(authresolve.Selection{Account: "bob-ghe", Source: authresolve.SourceEnvAccount})
				return r, cfgFunc
			},
			input: heredoc.Doc(`
				protocol=https
				host=gist.ghe.internal
			`),
			wantStdout: heredoc.Doc(`
				protocol=https
				host=gist.ghe.internal
				username=bob-ghe
				password=BOB_GHE
			`),
		},
		{
			name: "resolver fails closed for unknown GH_ACCOUNT on known host",
			opts: CredentialOptions{
				Operation: "get",
			},
			setupResolver: func(t *testing.T) (*authresolve.Resolver, func() (gh.Config, error)) {
				cfg, _ := ghconfig.NewIsolatedTestConfig(t, "")
				_, err := cfg.Authentication().Login("github.com", "alice", "ALICE_TOKEN", "", false)
				require.NoError(t, err)

				cfgFunc := func() (gh.Config, error) { return cfg, nil }
				r := authresolve.New(cfgFunc)
				r.SetSelection(authresolve.Selection{Account: "ghost", Source: authresolve.SourceEnvAccount})
				return r, cfgFunc
			},
			input: heredoc.Doc(`
				protocol=https
				host=github.com
			`),
			wantErr:    true,
			wantStdout: "quit=true\n",
			wantStderr: "account \"ghost\" is not logged in on github.com; run `gh auth login --hostname github.com`\n",
		},
		{
			name: "resolver leaves unknown external host unauthenticated without error spam",
			opts: CredentialOptions{
				Operation: "get",
			},
			setupResolver: func(t *testing.T) (*authresolve.Resolver, func() (gh.Config, error)) {
				cfg, _ := ghconfig.NewIsolatedTestConfig(t, "")
				_, err := cfg.Authentication().Login("github.com", "alice", "ALICE_TOKEN", "", false)
				require.NoError(t, err)

				cfgFunc := func() (gh.Config, error) { return cfg, nil }
				r := authresolve.New(cfgFunc)
				r.SetSelection(authresolve.Selection{Account: "alice", Source: authresolve.SourceEnvAccount})
				return r, cfgFunc
			},
			input: heredoc.Doc(`
				protocol=https
				host=other-git.example
			`),
			wantErr:    true,
			wantStderr: "",
		},
		{
			name: "multi-account resolves saved user requested via standard git credential username",
			opts: CredentialOptions{
				Operation: "get",
			},
			setupResolver: func(t *testing.T) (*authresolve.Resolver, func() (gh.Config, error)) {
				cfg, _ := ghconfig.NewIsolatedTestConfig(t, "")
				_, err := cfg.Authentication().Login("github.com", "alice", "ALICE_TOKEN", "", false)
				require.NoError(t, err)
				_, err = cfg.Authentication().Login("github.com", "bob", "BOB_TOKEN", "", false)
				require.NoError(t, err)
				require.NoError(t, cfg.Authentication().SwitchUser("github.com", "alice"))

				cfgFunc := func() (gh.Config, error) { return cfg, nil }
				return authresolve.New(cfgFunc), cfgFunc
			},
			input: heredoc.Doc(`
				protocol=https
				host=github.com
				username=bob
			`),
			wantStdout: heredoc.Doc(`
				protocol=https
				host=github.com
				username=bob
				password=BOB_TOKEN
			`),
		},
		{
			name: "multi-account rejects unsaved username via standard git credential mismatch",
			opts: CredentialOptions{
				Operation: "get",
			},
			setupResolver: func(t *testing.T) (*authresolve.Resolver, func() (gh.Config, error)) {
				cfg, _ := ghconfig.NewIsolatedTestConfig(t, "")
				_, err := cfg.Authentication().Login("github.com", "alice", "ALICE_TOKEN", "", false)
				require.NoError(t, err)

				cfgFunc := func() (gh.Config, error) { return cfg, nil }
				return authresolve.New(cfgFunc), cfgFunc
			},
			input: heredoc.Doc(`
				protocol=https
				host=github.com
				username=hubot
			`),
			wantErr:    true,
			wantStderr: "",
		},
		{
			name: "git-credential never leaks github.com token to an api_host gateway",
			opts: CredentialOptions{
				Operation: "get",
			},
			setupResolver: func(t *testing.T) (*authresolve.Resolver, func() (gh.Config, error)) {
				cfg, _ := ghconfig.NewIsolatedTestConfig(t, "")
				_, err := cfg.Authentication().Login("github.com", "alice", "ALICE_TOKEN", "", false)
				require.NoError(t, err)
				cfg.Set("github.com", "api_host", "gateway.internal")

				cfgFunc := func() (gh.Config, error) { return cfg, nil }
				return authresolve.New(cfgFunc), cfgFunc
			},
			input: heredoc.Doc(`
				protocol=https
				host=gateway.internal
			`),
			wantErr:    true,
			wantStderr: "",
		},
		{
			name: "git-credential suppresses api_host lookup errors when GH_ACCOUNT is missing on mapped host",
			opts: CredentialOptions{
				Operation: "get",
			},
			setupResolver: func(t *testing.T) (*authresolve.Resolver, func() (gh.Config, error)) {
				cfg, _ := ghconfig.NewIsolatedTestConfig(t, "")
				_, err := cfg.Authentication().Login("github.com", "alice", "ALICE_TOKEN", "", false)
				require.NoError(t, err)
				cfg.Set("github.com", "api_host", "gateway.internal")

				cfgFunc := func() (gh.Config, error) { return cfg, nil }
				r := authresolve.New(cfgFunc)
				r.SetSelection(authresolve.Selection{Account: "ghost", Source: authresolve.SourceEnvAccount})
				return r, cfgFunc
			},
			input: heredoc.Doc(`
				protocol=https
				host=gateway.internal
			`),
			wantErr:    true,
			wantStderr: "",
		},
		{
			name: "legacy token-only hosts.yml without user falls back to x-access-token when Git passes a username",
			opts: CredentialOptions{
				Operation: "get",
			},
			setupResolver: func(t *testing.T) (*authresolve.Resolver, func() (gh.Config, error)) {
				cfg, _ := ghconfig.NewIsolatedTestConfig(t, "hosts:\n  ghe.corp:\n    oauth_token: LEGACY_NO_USER_TOK\n")
				cfgFunc := func() (gh.Config, error) { return cfg, nil }
				return authresolve.New(cfgFunc), cfgFunc
			},
			input: heredoc.Doc(`
				protocol=https
				host=ghe.corp
				username=someuser
			`),
			wantStdout: heredoc.Doc(`
				protocol=https
				host=ghe.corp
				username=x-access-token
				password=LEGACY_NO_USER_TOK
			`),
		},
		{
			name: "legacy token-only hosts.yml with user x-access-token falls back when Git passes a username",
			opts: CredentialOptions{
				Operation: "get",
			},
			setupResolver: func(t *testing.T) (*authresolve.Resolver, func() (gh.Config, error)) {
				cfg, _ := ghconfig.NewIsolatedTestConfig(t, "hosts:\n  ghe.corp:\n    user: x-access-token\n    oauth_token: LEGACY_XAT_TOK\n")
				cfgFunc := func() (gh.Config, error) { return cfg, nil }
				return authresolve.New(cfgFunc), cfgFunc
			},
			input: heredoc.Doc(`
				protocol=https
				host=ghe.corp
				username=someuser
			`),
			wantStdout: heredoc.Doc(`
				protocol=https
				host=ghe.corp
				username=x-access-token
				password=LEGACY_XAT_TOK
			`),
		},
		{
			name: "multi-account honors GH_TOKEN ahead of git credential username",
			opts: CredentialOptions{
				Operation: "get",
			},
			setupResolver: func(t *testing.T) (*authresolve.Resolver, func() (gh.Config, error)) {
				cfg, _ := ghconfig.NewIsolatedTestConfig(t, "")
				_, err := cfg.Authentication().Login("github.com", "alice", "ALICE_TOKEN", "", false)
				require.NoError(t, err)
				_, err = cfg.Authentication().Login("github.com", "bob", "BOB_TOKEN", "", false)
				require.NoError(t, err)
				t.Setenv("GH_TOKEN", "ENV_TOKEN")

				cfgFunc := func() (gh.Config, error) { return cfg, nil }
				return authresolve.New(cfgFunc), cfgFunc
			},
			input: heredoc.Doc(`
				protocol=https
				host=github.com
				username=bob
			`),
			wantStdout: heredoc.Doc(`
				protocol=https
				host=github.com
				username=x-access-token
				password=ENV_TOKEN
			`),
		},
		{
			name: "resolver emits ephemeral=1 for refreshable token with GH_ACCOUNT",
			opts: CredentialOptions{
				Operation: "get",
			},
			setupResolver: func(t *testing.T) (*authresolve.Resolver, func() (gh.Config, error)) {
				cfg, _ := ghconfig.NewIsolatedTestConfig(t, "")
				_, err := cfg.Authentication().Login("github.com", "alice", "ALICE_TOKEN", "", false)
				require.NoError(t, err)
				tokenExp := time.Now().Add(time.Hour)
				refreshExp := time.Now().Add(24 * time.Hour)
				_, err = cfg.Authentication().LoginRefreshable("github.com", "bob", gh.Credential{
					Token:                 "BOB_REFRESHABLE",
					ExpiresAt:             &tokenExp,
					RefreshToken:          "BOB_REFRESH",
					RefreshTokenExpiresAt: &refreshExp,
				}, "", false)
				require.NoError(t, err)
				require.NoError(t, cfg.Authentication().SwitchUser("github.com", "alice"))

				cfgFunc := func() (gh.Config, error) { return cfg, nil }
				r := authresolve.New(cfgFunc)
				r.SetSelection(authresolve.Selection{Account: "bob", Source: authresolve.SourceEnvAccount})
				return r, cfgFunc
			},
			input: heredoc.Doc(`
				capability[]=authtype
				protocol=https
				host=github.com
			`),
			wantStdout: heredoc.Docf(`
				capability[]=authtype
				protocol=https
				host=github.com
				username=bob
				authtype=Basic
				credential=%s
				ephemeral=1
			`, base64.StdEncoding.EncodeToString([]byte("bob:BOB_REFRESHABLE"))),
		},
		{
			name: "resolver prints expiry message for expired selected account",
			opts: CredentialOptions{
				Operation: "get",
			},
			setupResolver: func(t *testing.T) (*authresolve.Resolver, func() (gh.Config, error)) {
				cfg, _ := ghconfig.NewIsolatedTestConfig(t, "")
				cfg.Authentication().(*ghconfig.AuthConfig).SetTokenRefresher(&ghmock.TokenRefresherMock{
					RefreshFunc: func(_, _ string) (gh.RefreshableCredential, error) {
						return gh.RefreshableCredential{}, gh.ErrRefreshTokenInvalid
					},
				})
				tokenExp := time.Now().Add(-time.Hour)
				refreshExp := time.Now().Add(time.Hour)
				_, err := cfg.Authentication().LoginRefreshable("github.com", "bob", gh.Credential{
					Token:                 "BOB_OLD",
					ExpiresAt:             &tokenExp,
					RefreshToken:          "BOB_EXPIRED_REFRESH",
					RefreshTokenExpiresAt: &refreshExp,
				}, "", false)
				require.NoError(t, err)

				cfgFunc := func() (gh.Config, error) { return cfg, nil }
				r := authresolve.New(cfgFunc)
				r.SetSelection(authresolve.Selection{Account: "bob", Source: authresolve.SourceEnvAccount})
				return r, cfgFunc
			},
			input: heredoc.Doc(`
				protocol=https
				host=github.com
			`),
			wantErr:    true,
			wantStdout: "quit=true\n",
			wantStderr: "the token for github.com has expired; please run 'gh auth login' to re-authenticate\n",
		},
		{
			name: "git-credential rejects port-only HTTPS authority without leaking GH_ENTERPRISE_TOKEN",
			opts: CredentialOptions{
				Operation: "get",
			},
			setupResolver: func(t *testing.T) (*authresolve.Resolver, func() (gh.Config, error)) {
				cfg, _ := ghconfig.NewIsolatedTestConfig(t, "")
				t.Setenv("GH_ENTERPRISE_TOKEN", "GHE_SECRET_TOK")

				cfgFunc := func() (gh.Config, error) { return cfg, nil }
				return authresolve.New(cfgFunc), cfgFunc
			},
			input: heredoc.Doc(`
				protocol=https
				host=:443
			`),
			wantErr:    true,
			wantStdout: "",
			wantStderr: "",
		},
		{
			name: "git-credential rejects non-default port-only HTTPS authority without leaking GH_ENTERPRISE_TOKEN",
			opts: CredentialOptions{
				Operation: "get",
			},
			setupResolver: func(t *testing.T) (*authresolve.Resolver, func() (gh.Config, error)) {
				cfg, _ := ghconfig.NewIsolatedTestConfig(t, "")
				t.Setenv("GH_ENTERPRISE_TOKEN", "GHE_SECRET_TOK")

				cfgFunc := func() (gh.Config, error) { return cfg, nil }
				return authresolve.New(cfgFunc), cfgFunc
			},
			input: heredoc.Doc(`
				protocol=https
				host=:8443
			`),
			wantErr:    true,
			wantStdout: "",
			wantStderr: "",
		},
		{
			name: "git-credential honors GH_ENTERPRISE_TOKEN directly on an api_host gateway",
			opts: CredentialOptions{
				Operation: "get",
			},
			setupResolver: func(t *testing.T) (*authresolve.Resolver, func() (gh.Config, error)) {
				cfg, _ := ghconfig.NewIsolatedTestConfig(t, "")
				_, err := cfg.Authentication().Login("github.com", "alice", "ALICE_TOKEN", "", false)
				require.NoError(t, err)
				cfg.Set("github.com", "api_host", "gateway.internal")
				t.Setenv("GH_ENTERPRISE_TOKEN", "GHE_GATEWAY_TOK")

				cfgFunc := func() (gh.Config, error) { return cfg, nil }
				return authresolve.New(cfgFunc), cfgFunc
			},
			input: heredoc.Doc(`
				protocol=https
				host=gateway.internal
			`),
			wantStdout: heredoc.Doc(`
				protocol=https
				host=gateway.internal
				username=x-access-token
				password=GHE_GATEWAY_TOK
			`),
		},
		{
			name: "expired refreshable token on gist.github.com refreshes once and fails closed",
			opts: CredentialOptions{
				Operation: "get",
			},
			setupResolver: func(t *testing.T) (*authresolve.Resolver, func() (gh.Config, error)) {
				cfg, _ := ghconfig.NewIsolatedTestConfig(t, "")
				calls := 0
				t.Cleanup(func() {
					assert.Equal(t, 1, calls, "expected exactly one refresh attempt on gist.github.com")
				})
				cfg.Authentication().(*ghconfig.AuthConfig).SetTokenRefresher(&ghmock.TokenRefresherMock{
					RefreshFunc: func(_, _ string) (gh.RefreshableCredential, error) {
						calls++
						return gh.RefreshableCredential{}, gh.ErrRefreshTokenInvalid
					},
				})
				tokenExp := time.Now().Add(-time.Hour)
				refreshExp := time.Now().Add(time.Hour)
				_, err := cfg.Authentication().LoginRefreshable("github.com", "alice", gh.Credential{
					Token:                 "ALICE_OLD",
					ExpiresAt:             &tokenExp,
					RefreshToken:          "ALICE_RT",
					RefreshTokenExpiresAt: &refreshExp,
				}, "", false)
				require.NoError(t, err)

				cfgFunc := func() (gh.Config, error) { return cfg, nil }
				return authresolve.New(cfgFunc), cfgFunc
			},
			input: heredoc.Doc(`
				protocol=https
				host=gist.github.com
			`),
			wantErr:    true,
			wantStderr: "the token for github.com has expired; please run 'gh auth login' to re-authenticate\n",
		},
		{
			name: "expired refreshable token on gist.corp.example falls back to corp.example once and fails closed",
			opts: CredentialOptions{
				Operation: "get",
			},
			setupResolver: func(t *testing.T) (*authresolve.Resolver, func() (gh.Config, error)) {
				cfg, _ := ghconfig.NewIsolatedTestConfig(t, "")
				calls := 0
				t.Cleanup(func() {
					assert.Equal(t, 1, calls, "expected exactly one refresh attempt on corp.example")
				})
				cfg.Authentication().(*ghconfig.AuthConfig).SetTokenRefresher(&ghmock.TokenRefresherMock{
					RefreshFunc: func(_, _ string) (gh.RefreshableCredential, error) {
						calls++
						return gh.RefreshableCredential{}, gh.ErrRefreshTokenInvalid
					},
				})
				tokenExp := time.Now().Add(-time.Hour)
				refreshExp := time.Now().Add(time.Hour)
				_, err := cfg.Authentication().LoginRefreshable("corp.example", "alice", gh.Credential{
					Token:                 "ALICE_OLD",
					ExpiresAt:             &tokenExp,
					RefreshToken:          "ALICE_RT",
					RefreshTokenExpiresAt: &refreshExp,
				}, "", false)
				require.NoError(t, err)

				cfgFunc := func() (gh.Config, error) { return cfg, nil }
				return authresolve.New(cfgFunc), cfgFunc
			},
			input: heredoc.Doc(`
				protocol=https
				host=gist.corp.example
			`),
			wantErr:    true,
			wantStderr: "the token for corp.example has expired; please run 'gh auth login' to re-authenticate\n",
		},
		{
			name: "multi-account supports legacy single-account hosts.yml when git passes matching username",
			opts: CredentialOptions{
				Operation: "get",
			},
			setupResolver: func(t *testing.T) (*authresolve.Resolver, func() (gh.Config, error)) {
				cfg, _ := ghconfig.NewIsolatedTestConfig(t, "")
				cfg.Set("github.com", "user", "alice")
				cfg.Set("github.com", "oauth_token", "LEGACY_ALICE_TOK")

				cfgFunc := func() (gh.Config, error) { return cfg, nil }
				return authresolve.New(cfgFunc), cfgFunc
			},
			input: heredoc.Doc(`
				protocol=https
				host=github.com
				username=alice
			`),
			wantStdout: heredoc.Doc(`
				protocol=https
				host=github.com
				username=alice
				password=LEGACY_ALICE_TOK
			`),
		},
		{
			name: "multi-account rejects non-matching username on legacy single-account hosts.yml",
			opts: CredentialOptions{
				Operation: "get",
			},
			setupResolver: func(t *testing.T) (*authresolve.Resolver, func() (gh.Config, error)) {
				cfg, _ := ghconfig.NewIsolatedTestConfig(t, "")
				cfg.Set("github.com", "user", "alice")
				cfg.Set("github.com", "oauth_token", "LEGACY_ALICE_TOK")

				cfgFunc := func() (gh.Config, error) { return cfg, nil }
				return authresolve.New(cfgFunc), cfgFunc
			},
			input: heredoc.Doc(`
				protocol=https
				host=github.com
				username=hubot
			`),
			wantErr:    true,
			wantStderr: "",
		},
		{
			name: "unreadable direct gist host credential does not fall back to parent host",
			opts: CredentialOptions{
				Operation: "get",
			},
			setupResolver: func(t *testing.T) (*authresolve.Resolver, func() (gh.Config, error)) {
				cfg, _ := ghconfig.NewIsolatedTestConfig(t, "")
				_, err := cfg.Authentication().Login("corp.example", "alice", "CORP_ALICE_TOK", "", false)
				require.NoError(t, err)
				// Configure gist.corp.example with a malformed refreshable keyring record.
				cfg.Set("gist.corp.example", "user", "gist-alice")
				require.NoError(t, keyring.Set("gh:_refreshable:gist.corp.example", "gist-alice", "not-valid-json"))

				cfgFunc := func() (gh.Config, error) { return cfg, nil }
				return authresolve.New(cfgFunc), cfgFunc
			},
			input: heredoc.Doc(`
				protocol=https
				host=gist.corp.example
			`),
			wantErr:    true,
			wantStdout: "",
			wantStderr: "",
		},
		{
			name: "GH_HOST=gist.github.com does not block fallback to github.com",
			opts: CredentialOptions{
				Operation: "get",
			},
			setupResolver: func(t *testing.T) (*authresolve.Resolver, func() (gh.Config, error)) {
				cfg, _ := ghconfig.NewIsolatedTestConfig(t, "")
				_, err := cfg.Authentication().Login("github.com", "alice", "ALICE_TOKEN", "", false)
				require.NoError(t, err)
				t.Setenv("GH_HOST", "gist.github.com")

				cfgFunc := func() (gh.Config, error) { return cfg, nil }
				return authresolve.New(cfgFunc), cfgFunc
			},
			input: heredoc.Doc(`
				protocol=https
				host=gist.github.com
			`),
			wantStdout: heredoc.Doc(`
				protocol=https
				host=gist.github.com
				username=alice
				password=ALICE_TOKEN
			`),
		},
		{
			name: "GH_HOST=gist.corp.example does not block fallback to corp.example",
			opts: CredentialOptions{
				Operation: "get",
			},
			setupResolver: func(t *testing.T) (*authresolve.Resolver, func() (gh.Config, error)) {
				cfg, _ := ghconfig.NewIsolatedTestConfig(t, "")
				_, err := cfg.Authentication().Login("corp.example", "alice", "CORP_ALICE_TOK", "", false)
				require.NoError(t, err)
				t.Setenv("GH_HOST", "gist.corp.example")

				cfgFunc := func() (gh.Config, error) { return cfg, nil }
				return authresolve.New(cfgFunc), cfgFunc
			},
			input: heredoc.Doc(`
				protocol=https
				host=gist.corp.example
			`),
			wantStdout: heredoc.Doc(`
				protocol=https
				host=gist.corp.example
				username=alice
				password=CORP_ALICE_TOK
			`),
		},
		{
			name: "bound logged-out account with git username emits quit=true and actionable error",
			opts: CredentialOptions{
				Operation: "get",
			},
			setupResolver: func(t *testing.T) (*authresolve.Resolver, func() (gh.Config, error)) {
				cfg, _ := ghconfig.NewIsolatedTestConfig(t, "")
				_, err := cfg.Authentication().Login("github.com", "alice", "ALICE_TOKEN", "", false)
				require.NoError(t, err)

				cfgFunc := func() (gh.Config, error) { return cfg, nil }
				r := authresolve.New(cfgFunc)
				r.SetScopeProvider(&stubScopeProvider{
					matches: map[string]authresolve.ScopeMatch{
						"github.com": {
							Identity:  "work",
							Host:      "github.com",
							Account:   "bob",
							Source:    authresolve.SourceBindingRepository,
							ScopePath: "/work/repo/.git",
						},
					},
				})
				return r, cfgFunc
			},
			input: heredoc.Doc(`
				protocol=https
				host=github.com
				username=bob
			`),
			wantErr:    true,
			wantStdout: "quit=true\n",
			wantStderr: "identity \"work\" binds this repository to github.com account \"bob\", which is not logged in; run `gh auth login --hostname github.com` or `gh auth use --unset --hostname github.com`\n",
		},
		{
			name: "bound logged-out account without git username emits quit=true via BoundAccountMissingError",
			opts: CredentialOptions{
				Operation: "get",
			},
			setupResolver: func(t *testing.T) (*authresolve.Resolver, func() (gh.Config, error)) {
				cfg, _ := ghconfig.NewIsolatedTestConfig(t, "")
				_, err := cfg.Authentication().Login("github.com", "alice", "ALICE_TOKEN", "", false)
				require.NoError(t, err)

				cfgFunc := func() (gh.Config, error) { return cfg, nil }
				r := authresolve.New(cfgFunc)
				r.SetScopeProvider(&stubScopeProvider{
					matches: map[string]authresolve.ScopeMatch{
						"github.com": {
							Identity:  "work",
							Host:      "github.com",
							Account:   "bob",
							Source:    authresolve.SourceBindingDirectory,
							ScopePath: "/work",
						},
					},
				})
				return r, cfgFunc
			},
			input: heredoc.Doc(`
				protocol=https
				host=github.com
			`),
			wantErr:    true,
			wantStdout: "quit=true\n",
			wantStderr: "identity \"work\" binds this directory to github.com account \"bob\", which is not logged in; run `gh auth login --hostname github.com` or `gh auth use --unset --directory /work --hostname github.com`\n",
		},
		{
			name: "bound logged-out account on gist.corp.example with git username emits quit=true",
			opts: CredentialOptions{
				Operation: "get",
			},
			setupResolver: func(t *testing.T) (*authresolve.Resolver, func() (gh.Config, error)) {
				cfg, _ := ghconfig.NewIsolatedTestConfig(t, "")
				_, err := cfg.Authentication().Login("corp.example", "alice", "CORP_ALICE_TOK", "", false)
				require.NoError(t, err)

				cfgFunc := func() (gh.Config, error) { return cfg, nil }
				r := authresolve.New(cfgFunc)
				r.SetScopeProvider(&stubScopeProvider{
					matches: map[string]authresolve.ScopeMatch{
						"corp.example": {
							Identity:  "corp",
							Host:      "corp.example",
							Account:   "bob",
							Source:    authresolve.SourceBindingRepository,
							ScopePath: "/corp/repo/.git",
						},
					},
				})
				return r, cfgFunc
			},
			input: heredoc.Doc(`
				protocol=https
				host=gist.corp.example
				username=bob
			`),
			wantErr:    true,
			wantStdout: "quit=true\n",
			wantStderr: "identity \"corp\" binds this repository to corp.example account \"bob\", which is not logged in; run `gh auth login --hostname corp.example` or `gh auth use --unset --hostname corp.example`\n",
		},
		{
			name: "conflicting URL username inside bound repo fails closed with quit=true",
			opts: CredentialOptions{
				Operation: "get",
			},
			setupResolver: func(t *testing.T) (*authresolve.Resolver, func() (gh.Config, error)) {
				cfg, _ := ghconfig.NewIsolatedTestConfig(t, "")
				_, err := cfg.Authentication().Login("github.com", "alice", "ALICE_TOKEN", "", false)
				require.NoError(t, err)
				_, err = cfg.Authentication().Login("github.com", "bob", "BOB_TOKEN", "", false)
				require.NoError(t, err)

				cfgFunc := func() (gh.Config, error) { return cfg, nil }
				r := authresolve.New(cfgFunc)
				r.SetScopeProvider(&stubScopeProvider{
					matches: map[string]authresolve.ScopeMatch{
						"github.com": {
							Identity:  "work",
							Host:      "github.com",
							Account:   "bob",
							Source:    authresolve.SourceBindingRepository,
							ScopePath: "/work/repo/.git",
						},
					},
				})
				return r, cfgFunc
			},
			input: heredoc.Doc(`
				protocol=https
				host=github.com
				username=ghp_SECRET_IN_URL
			`),
			wantErr:    true,
			wantStdout: "quit=true\n",
			wantStderr: "remote URL username conflicts with bound identity \"work\" (github.com account bob); update the remote URL or run `gh auth use --unset --hostname github.com`\n",
		},
		{
			name: "logged-out sole account on GHES host fails closed with quit=true",
			opts: CredentialOptions{
				Operation: "get",
			},
			setupResolver: func(t *testing.T) (*authresolve.Resolver, func() (gh.Config, error)) {
				cfg, _ := ghconfig.NewIsolatedTestConfig(t, "")
				cfgFunc := func() (gh.Config, error) { return cfg, nil }
				r := authresolve.New(cfgFunc)
				r.SetScopeProvider(&stubScopeProvider{
					matches: map[string]authresolve.ScopeMatch{
						"ghe.corp": {
							Identity:  "corp",
							Host:      "ghe.corp",
							Account:   "bob",
							Source:    authresolve.SourceBindingRepository,
							ScopePath: "/corp/repo/.git",
						},
					},
				})
				return r, cfgFunc
			},
			input: heredoc.Doc(`
				protocol=https
				host=ghe.corp
				username=bob
			`),
			wantErr:    true,
			wantStdout: "quit=true\n",
			wantStderr: "identity \"corp\" binds this repository to ghe.corp account \"bob\", which is not logged in; run `gh auth login --hostname ghe.corp` or `gh auth use --unset --hostname ghe.corp`\n",
		},
		{
			name: "corrupt bound identity error emits quit=true on no-username branch",
			opts: CredentialOptions{
				Operation: "get",
			},
			setupResolver: func(t *testing.T) (*authresolve.Resolver, func() (gh.Config, error)) {
				cfg, _ := ghconfig.NewIsolatedTestConfig(t, "")
				_, err := cfg.Authentication().Login("github.com", "alice", "ALICE_TOKEN", "", false)
				require.NoError(t, err)

				cfgFunc := func() (gh.Config, error) { return cfg, nil }
				r := authresolve.New(cfgFunc)
				r.SetScopeProvider(&stubScopeProvider{
					err: errors.New(`loading bound identity "broken": identity not found`),
				})
				return r, cfgFunc
			},
			input: heredoc.Doc(`
				protocol=https
				host=github.com
			`),
			wantErr:    true,
			wantStdout: "quit=true\n",
			wantStderr: "loading bound identity \"broken\": identity not found\n",
		},
		{
			name: "keyring error for bound account emits quit=true on no-username branch",
			opts: CredentialOptions{
				Operation: "get",
			},
			setupResolver: func(t *testing.T) (*authresolve.Resolver, func() (gh.Config, error)) {
				cfg, _ := ghconfig.NewIsolatedTestConfig(t, "")
				_, err := cfg.Authentication().Login("github.com", "bob", "BOB_TOKEN", "", true)
				require.NoError(t, err)
				require.NoError(t, keyring.Delete("gh:github.com", "bob"))

				cfgFunc := func() (gh.Config, error) { return cfg, nil }
				r := authresolve.New(cfgFunc)
				r.SetScopeProvider(&stubScopeProvider{
					matches: map[string]authresolve.ScopeMatch{
						"github.com": {
							Identity:  "work",
							Host:      "github.com",
							Account:   "bob",
							Source:    authresolve.SourceBindingRepository,
							ScopePath: "/work/repo/.git",
						},
					},
				})
				return r, cfgFunc
			},
			input: heredoc.Doc(`
				protocol=https
				host=github.com
			`),
			wantErr:    true,
			wantStdout: "quit=true\n",
			wantStderr: "no token found for 'bob'\n",
		},
		{
			name: "explicit :443 default HTTPS port matches bound account and echoes original host",
			opts: CredentialOptions{
				Operation: "get",
			},
			setupResolver: func(t *testing.T) (*authresolve.Resolver, func() (gh.Config, error)) {
				cfg, _ := ghconfig.NewIsolatedTestConfig(t, "")
				_, err := cfg.Authentication().Login("github.com", "alice", "ALICE_TOKEN", "", false)
				require.NoError(t, err)
				_, err = cfg.Authentication().Login("github.com", "bob", "BOB_TOKEN", "", false)
				require.NoError(t, err)
				require.NoError(t, cfg.Authentication().SwitchUser("github.com", "alice"))

				cfgFunc := func() (gh.Config, error) { return cfg, nil }
				r := authresolve.New(cfgFunc)
				r.SetScopeProvider(&stubScopeProvider{
					matches: map[string]authresolve.ScopeMatch{
						"github.com": {
							Identity:  "work",
							Host:      "github.com",
							Account:   "bob",
							Source:    authresolve.SourceBindingRepository,
							ScopePath: "/work/repo/.git",
						},
					},
				})
				return r, cfgFunc
			},
			input: heredoc.Doc(`
				protocol=https
				host=github.com:443
			`),
			wantStdout: heredoc.Doc(`
				protocol=https
				host=github.com:443
				username=bob
				password=BOB_TOKEN
			`),
		},
		{
			name: "zero-padded :0443 default HTTPS port normalizes to github.com and ignores GH_ENTERPRISE_TOKEN",
			opts: CredentialOptions{
				Operation: "get",
			},
			setupResolver: func(t *testing.T) (*authresolve.Resolver, func() (gh.Config, error)) {
				t.Setenv("GH_ENTERPRISE_TOKEN", "GHE_SECRET_TOKEN")
				cfg, _ := ghconfig.NewIsolatedTestConfig(t, "")
				_, err := cfg.Authentication().Login("github.com", "alice", "ALICE_TOKEN", "", false)
				require.NoError(t, err)
				_, err = cfg.Authentication().Login("github.com", "bob", "BOB_TOKEN", "", false)
				require.NoError(t, err)
				require.NoError(t, cfg.Authentication().SwitchUser("github.com", "alice"))

				cfgFunc := func() (gh.Config, error) { return cfg, nil }
				r := authresolve.New(cfgFunc)
				r.SetScopeProvider(&stubScopeProvider{
					matches: map[string]authresolve.ScopeMatch{
						"github.com": {
							Identity:  "work",
							Host:      "github.com",
							Account:   "bob",
							Source:    authresolve.SourceBindingRepository,
							ScopePath: "/work/repo/.git",
						},
					},
				})
				return r, cfgFunc
			},
			input: heredoc.Doc(`
				protocol=https
				host=github.com:0443
			`),
			wantStdout: heredoc.Doc(`
				protocol=https
				host=github.com:0443
				username=bob
				password=BOB_TOKEN
			`),
		},
		{
			name: "directly configured gist.corp.example is not overridden by parent corp.example binding",
			opts: CredentialOptions{
				Operation: "get",
			},
			setupResolver: func(t *testing.T) (*authresolve.Resolver, func() (gh.Config, error)) {
				cfg, _ := ghconfig.NewIsolatedTestConfig(t, "")
				_, err := cfg.Authentication().Login("corp.example", "bob", "BOB_CORP", "", false)
				require.NoError(t, err)
				_, err = cfg.Authentication().Login("gist.corp.example", "gist-user", "GIST_TOK", "", false)
				require.NoError(t, err)

				cfgFunc := func() (gh.Config, error) { return cfg, nil }
				r := authresolve.New(cfgFunc)
				r.SetScopeProvider(&stubScopeProvider{
					matches: map[string]authresolve.ScopeMatch{
						"corp.example": {
							Identity:  "corp",
							Host:      "corp.example",
							Account:   "bob",
							Source:    authresolve.SourceBindingRepository,
							ScopePath: "/corp/repo/.git",
						},
					},
				})
				return r, cfgFunc
			},
			input: heredoc.Doc(`
				protocol=https
				host=gist.corp.example
			`),
			wantStdout: heredoc.Doc(`
				protocol=https
				host=gist.corp.example
				username=gist-user
				password=GIST_TOK
			`),
		},
		{
			name: "x-access-token username in bound scope returns bound account credentials",
			opts: CredentialOptions{
				Operation: "get",
			},
			setupResolver: func(t *testing.T) (*authresolve.Resolver, func() (gh.Config, error)) {
				cfg, _ := ghconfig.NewIsolatedTestConfig(t, "")
				_, err := cfg.Authentication().Login("github.com", "alice", "ALICE_TOKEN", "", false)
				require.NoError(t, err)
				_, err = cfg.Authentication().Login("github.com", "bob", "BOB_TOKEN", "", false)
				require.NoError(t, err)
				require.NoError(t, cfg.Authentication().SwitchUser("github.com", "alice"))

				cfgFunc := func() (gh.Config, error) { return cfg, nil }
				r := authresolve.New(cfgFunc)
				r.SetScopeProvider(&stubScopeProvider{
					matches: map[string]authresolve.ScopeMatch{
						"github.com": {
							Identity:  "work",
							Host:      "github.com",
							Account:   "bob",
							Source:    authresolve.SourceBindingRepository,
							ScopePath: "/work/repo/.git",
						},
					},
				})
				return r, cfgFunc
			},
			input: heredoc.Doc(`
				protocol=https
				host=github.com
				username=x-access-token
			`),
			wantStdout: heredoc.Doc(`
				protocol=https
				host=github.com
				username=bob
				password=BOB_TOKEN
			`),
		},
		{
			name: "GH_ACCOUNT on bound GHES host with zero saved accounts emits quit=true",
			opts: CredentialOptions{
				Operation: "get",
			},
			setupResolver: func(t *testing.T) (*authresolve.Resolver, func() (gh.Config, error)) {
				cfg, _ := ghconfig.NewIsolatedTestConfig(t, "")

				cfgFunc := func() (gh.Config, error) { return cfg, nil }
				r := authresolve.New(cfgFunc)
				r.SetSelection(authresolve.Selection{Account: "bob", Source: authresolve.SourceEnvAccount})
				r.SetScopeProvider(&stubScopeProvider{
					matches: map[string]authresolve.ScopeMatch{
						"ghe.corp": {
							Identity:  "corp",
							Host:      "ghe.corp",
							Account:   "bob",
							Source:    authresolve.SourceBindingRepository,
							ScopePath: "/corp/repo/.git",
						},
					},
				})
				return r, cfgFunc
			},
			input: heredoc.Doc(`
				protocol=https
				host=ghe.corp
			`),
			wantErr:    true,
			wantStdout: "quit=true\n",
			wantStderr: "account \"bob\" is not logged in on ghe.corp; run `gh auth login --hostname ghe.corp`\n",
		},
		{
			name: "GH_ACCOUNT does not fall back from directly bound logged-out gist.<host> to parent host",
			opts: CredentialOptions{
				Operation: "get",
			},
			setupResolver: func(t *testing.T) (*authresolve.Resolver, func() (gh.Config, error)) {
				cfg, _ := ghconfig.NewIsolatedTestConfig(t, "")
				_, err := cfg.Authentication().Login("corp.example", "bob", "PARENT_BOB_TOK", "", false)
				require.NoError(t, err)

				cfgFunc := func() (gh.Config, error) { return cfg, nil }
				r := authresolve.New(cfgFunc)
				r.SetSelection(authresolve.Selection{Account: "bob", Source: authresolve.SourceEnvAccount})
				r.SetScopeProvider(&stubScopeProvider{
					matches: map[string]authresolve.ScopeMatch{
						"gist.corp.example": {
							Identity:  "gist-corp",
							Host:      "gist.corp.example",
							Account:   "gist-bob",
							Source:    authresolve.SourceBindingRepository,
							ScopePath: "/gist/repo/.git",
						},
					},
				})
				return r, cfgFunc
			},
			input: heredoc.Doc(`
				protocol=https
				host=gist.corp.example
			`),
			wantErr:    true,
			wantStdout: "quit=true\n",
			wantStderr: "account \"bob\" is not logged in on gist.corp.example; run `gh auth login --hostname gist.corp.example`\n",
		},
		{
			name: "GH_TOKEN-only git-credential lookup never touches keyring",
			opts: CredentialOptions{
				Operation: "get",
			},
			setupResolver: func(t *testing.T) (*authresolve.Resolver, func() (gh.Config, error)) {
				cfg, _ := ghconfig.NewIsolatedTestConfig(t, "")
				t.Setenv("GH_TOKEN", "ENV_ONLY_TOKEN")
				wrapped := &noKeyringConfig{Config: cfg, t: t}
				cfgFunc := func() (gh.Config, error) { return wrapped, nil }
				r := authresolve.New(cfgFunc)
				r.SetScopeProvider(&stubScopeProvider{matches: map[string]authresolve.ScopeMatch{}})
				return r, cfgFunc
			},
			input: heredoc.Doc(`
				protocol=https
				host=gist.github.com
			`),
			wantStdout: heredoc.Doc(`
				protocol=https
				host=gist.github.com
				username=x-access-token
				password=ENV_ONLY_TOKEN
			`),
		},
		{
			name: "unrelated user@host URL in unbound repo does not emit quit=true",
			opts: CredentialOptions{
				Operation: "get",
			},
			setupResolver: func(t *testing.T) (*authresolve.Resolver, func() (gh.Config, error)) {
				cfg, _ := ghconfig.NewIsolatedTestConfig(t, "")
				_, err := cfg.Authentication().Login("github.com", "alice", "ALICE_TOKEN", "", false)
				require.NoError(t, err)

				cfgFunc := func() (gh.Config, error) { return cfg, nil }
				r := authresolve.New(cfgFunc)
				r.SetScopeProvider(&stubScopeProvider{matches: map[string]authresolve.ScopeMatch{}})
				return r, cfgFunc
			},
			input: heredoc.Doc(`
				protocol=https
				host=github.com
				username=someone-else
			`),
			wantErr:    true,
			wantStdout: "",
			wantStderr: "",
		},
		{
			name: "owner binding resolves via wants[path] and leaves other owners on active account",
			opts: CredentialOptions{
				Operation: "get",
			},
			setupResolver: func(t *testing.T) (*authresolve.Resolver, func() (gh.Config, error)) {
				cfg, _ := ghconfig.NewIsolatedTestConfig(t, "")
				_, err := cfg.Authentication().Login("github.com", "alice", "ALICE_TOKEN", "", false)
				require.NoError(t, err)
				_, err = cfg.Authentication().Login("github.com", "bob", "BOB_TOKEN", "", false)
				require.NoError(t, err)
				require.NoError(t, cfg.Authentication().SwitchUser("github.com", "alice"))

				tmp := t.TempDir()
				globalCfg := filepath.Join(tmp, "global.gitconfig")
				t.Setenv("GIT_CONFIG_GLOBAL", globalCfg)
				t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
				gc := &git.Client{}
				store := identity.NewStore(identity.StoreOptions{
					ConfigDir:       filepath.Join(tmp, "gh-config"),
					GitClient:       gc,
					GlobalGitConfig: globalCfg,
				})
				_, err = store.CreateIdentity(t.Context(), identity.Identity{Name: "acme-bob", Host: "github.com", Account: "bob"})
				require.NoError(t, err)
				require.NoError(t, store.SetBinding(t.Context(), identity.Binding{
					Identity: "acme-bob",
					Host:     "github.com",
					Kind:     identity.ScopeOwner,
					Path:     "acme",
				}))

				cfgFunc := func() (gh.Config, error) { return cfg, nil }
				r := authresolve.New(cfgFunc)
				r.SetScopeProvider(identity.NewScopeProvider(store, gc, func() (string, error) { return tmp, nil }))
				return r, cfgFunc
			},
			input: heredoc.Doc(`
				protocol=https
				host=github.com
				path=AcMe/app.git
			`),
			wantStdout: heredoc.Doc(`
				protocol=https
				host=github.com
				username=bob
				password=BOB_TOKEN
			`),
		},
		{
			name: "logged-out owner binding via wants[path] fails closed with quit=true and --owner unset hint",
			opts: CredentialOptions{
				Operation: "get",
			},
			setupResolver: func(t *testing.T) (*authresolve.Resolver, func() (gh.Config, error)) {
				cfg, _ := ghconfig.NewIsolatedTestConfig(t, "")
				_, err := cfg.Authentication().Login("github.com", "alice", "ALICE_TOKEN", "", false)
				require.NoError(t, err)

				tmp := t.TempDir()
				globalCfg := filepath.Join(tmp, "global.gitconfig")
				t.Setenv("GIT_CONFIG_GLOBAL", globalCfg)
				t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
				gc := &git.Client{}
				store := identity.NewStore(identity.StoreOptions{
					ConfigDir:       filepath.Join(tmp, "gh-config"),
					GitClient:       gc,
					GlobalGitConfig: globalCfg,
				})
				_, err = store.CreateIdentity(t.Context(), identity.Identity{Name: "acme-bob", Host: "github.com", Account: "bob"})
				require.NoError(t, err)
				require.NoError(t, store.SetBinding(t.Context(), identity.Binding{
					Identity: "acme-bob",
					Host:     "github.com",
					Kind:     identity.ScopeOwner,
					Path:     "acme",
				}))

				cfgFunc := func() (gh.Config, error) { return cfg, nil }
				r := authresolve.New(cfgFunc)
				r.SetScopeProvider(identity.NewScopeProvider(store, gc, func() (string, error) { return tmp, nil }))
				return r, cfgFunc
			},
			input: heredoc.Doc(`
				protocol=https
				host=github.com
				path=acme/app.git
			`),
			wantErr:    true,
			wantStdout: "quit=true\n",
			wantStderr: "identity \"acme-bob\" binds this owner to github.com account \"bob\", which is not logged in; run `gh auth login --hostname github.com` or `gh auth use --unset --owner acme --hostname github.com`\n",
		},
		{
			name: "pathless request inside owner-bound repo fails closed with quit=true and useHttpPath diagnostic",
			opts: CredentialOptions{
				Operation: "get",
			},
			setupResolver: func(t *testing.T) (*authresolve.Resolver, func() (gh.Config, error)) {
				cfg, _ := ghconfig.NewIsolatedTestConfig(t, "")
				_, err := cfg.Authentication().Login("github.com", "alice", "ALICE_TOKEN", "", false)
				require.NoError(t, err)
				_, err = cfg.Authentication().Login("github.com", "bob", "BOB_TOKEN", "", false)
				require.NoError(t, err)
				require.NoError(t, cfg.Authentication().SwitchUser("github.com", "alice"))

				cfgFunc := func() (gh.Config, error) { return cfg, nil }
				r := authresolve.New(cfgFunc)
				r.SetScopeProvider(&stubScopeProvider{
					matches: map[string]authresolve.ScopeMatch{
						"github.com": {
							Identity:  "acme-bob",
							Host:      "github.com",
							Account:   "bob",
							Source:    authresolve.SourceBindingOwner,
							ScopePath: "acme",
						},
					},
				})
				return r, cfgFunc
			},
			input: heredoc.Doc(`
				protocol=https
				host=github.com
			`),
			wantErr:    true,
			wantStdout: "quit=true\n",
			wantStderr: "owner binding for github.com requires Git credential path (`credential.useHttpPath = true`), but Git omitted `path`; check whether `credential.useHttpPath` is disabled in your Git config, or bind this repository directly with `gh auth use <identity>`\n",
		},
		{
			name: "bound logged-in account resolves via ScopeProvider without git username",
			opts: CredentialOptions{
				Operation: "get",
			},
			setupResolver: func(t *testing.T) (*authresolve.Resolver, func() (gh.Config, error)) {
				cfg, _ := ghconfig.NewIsolatedTestConfig(t, "")
				_, err := cfg.Authentication().Login("github.com", "alice", "ALICE_TOKEN", "", false)
				require.NoError(t, err)
				_, err = cfg.Authentication().Login("github.com", "bob", "BOB_TOKEN", "", false)
				require.NoError(t, err)
				require.NoError(t, cfg.Authentication().SwitchUser("github.com", "alice"))

				cfgFunc := func() (gh.Config, error) { return cfg, nil }
				r := authresolve.New(cfgFunc)
				r.SetScopeProvider(&stubScopeProvider{
					matches: map[string]authresolve.ScopeMatch{
						"github.com": {
							Identity:  "work",
							Host:      "github.com",
							Account:   "bob",
							Source:    authresolve.SourceBindingRepository,
							ScopePath: "/work/repo/.git",
						},
					},
				})
				return r, cfgFunc
			},
			input: heredoc.Doc(`
				protocol=https
				host=github.com
			`),
			wantStdout: heredoc.Doc(`
				protocol=https
				host=github.com
				username=bob
				password=BOB_TOKEN
			`),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ios, stdin, stdout, stderr := iostreams.Test()
			fmt.Fprint(stdin, tt.input)
			opts := &tt.opts
			opts.IO = ios
			if tt.setupResolver != nil {
				opts.Resolver, opts.Config = tt.setupResolver(t)
			}
			if opts.Resolver != nil && opts.Resolver.ScopeProvider() == nil {
				opts.Resolver.SetScopeProvider(&stubScopeProvider{})
			}
			if err := helperRun(opts); (err != nil) != tt.wantErr {
				t.Fatalf("helperRun() error = %v, wantErr %v", err, tt.wantErr)
			}
			if tt.wantStdout != stdout.String() {
				t.Errorf("stdout: got %q, wants %q", stdout.String(), tt.wantStdout)
			}
			if tt.wantStderr != stderr.String() {
				t.Errorf("stderr: got %q, wants %q", stderr.String(), tt.wantStderr)
			}
		})
	}
}

func TestGitCredentialFillQuitStopsFallback(t *testing.T) {
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not found in PATH")
	}

	git.IsolateConfig(t)
	if orig, ok := os.LookupEnv("GIT_CONFIG_SYSTEM"); ok {
		require.NoError(t, os.Unsetenv("GIT_CONFIG_SYSTEM"))
		t.Cleanup(func() { _ = os.Setenv("GIT_CONFIG_SYSTEM", orig) })
	}

	tmpDir := t.TempDir()
	cfgDir := filepath.Join(tmpDir, "gh-config")
	require.NoError(t, os.MkdirAll(cfgDir, 0o700))
	hostsYAML := heredoc.Doc(`
		github.com:
		    user: alice
		    oauth_token: ALICE_TOKEN
		    users:
		        alice:
		            oauth_token: ALICE_TOKEN
	`)
	require.NoError(t, os.WriteFile(filepath.Join(cfgDir, "hosts.yml"), []byte(hostsYAML), 0o600))

	testBin := filepath.ToSlash(os.Args[0])
	helper1 := fmt.Sprintf(`!"%s" -test.run=^TestHelperProcess$ --`, testBin)
	helper2 := `!f() { echo username=fallback; echo password=FALLBACK_TOKEN; }; f`
	if runtime.GOOS == "windows" {
		// Git for Windows invokes !helpers through sh, which accepts the same shell function.
		helper1 = fmt.Sprintf(`!"%s" -test.run=^TestHelperProcess$ --`, testBin)
	}

	runFill := func(host, ghAccount string) (string, string, error) {
		cmd := exec.Command(gitPath,
			"-c", "credential.helper=",
			"-c", "credential.helper="+helper1,
			"-c", "credential.helper="+helper2,
			"credential", "fill",
		)
		// Run outside the repository checkout so Git cannot read the local .git/config.
		cmd.Dir = tmpDir
		cmd.Stdin = strings.NewReader(fmt.Sprintf("protocol=https\nhost=%s\n\n", host))
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		env := []string{
			"GIT_TERMINAL_PROMPT=0",
			"GH_WANT_HELPER_PROCESS=1",
			"GH_CONFIG_DIR=" + cfgDir,
			"GH_ACCOUNT=" + ghAccount,
			"GH_HOST=",
			"GH_TOKEN=",
			"GITHUB_TOKEN=",
			"GH_ENTERPRISE_TOKEN=",
			"GITHUB_ENTERPRISE_TOKEN=",
		}
		for _, kv := range os.Environ() {
			k, _, _ := strings.Cut(kv, "=")
			switch strings.ToUpper(k) {
			case "GH_TOKEN", "GITHUB_TOKEN", "GH_ENTERPRISE_TOKEN", "GITHUB_ENTERPRISE_TOKEN",
				"GH_HOST", "GH_ACCOUNT", "GH_CONFIG_DIR",
				"GIT_TERMINAL_PROMPT", "GH_WANT_HELPER_PROCESS":
				continue
			}
			env = append(env, kv)
		}
		cmd.Env = env
		err := cmd.Run()
		return stdout.String(), stderr.String(), err
	}

	t.Run("quit=true stops fallback helper when explicit GH_ACCOUNT is missing on github.com", func(t *testing.T) {
		stdout, stderr, err := runFill("github.com", "ghost")
		require.Error(t, err)
		assert.NotContains(t, stdout, "FALLBACK_TOKEN")
		assert.NotContains(t, stdout, "fallback")
		assert.Contains(t, stderr, `account "ghost" is not logged in on github.com`)
	})

	t.Run("unknown external host does not emit quit=true so fallback helper succeeds", func(t *testing.T) {
		stdout, _, err := runFill("other-git.example", "alice")
		require.NoError(t, err)
		assert.Contains(t, stdout, "username=fallback\n")
		assert.Contains(t, stdout, "password=FALLBACK_TOKEN\n")
	})

	t.Run("quit=true stops fallback helper when bound directory targets logged-out account", func(t *testing.T) {
		boundDir := filepath.Join(tmpDir, "bound-dir")
		require.NoError(t, os.MkdirAll(boundDir, 0o755))
		globalCfg := filepath.Join(tmpDir, "bound-global.gitconfig")
		store := identity.NewStore(identity.StoreOptions{
			ConfigDir:       cfgDir,
			GhPath:          "gh",
			GitClient:       &git.Client{GitPath: gitPath},
			GlobalGitConfig: globalCfg,
		})
		_, err := store.CreateIdentityAndBind(t.Context(),
			identity.Identity{Name: "loggedout-work", Host: "github.com", Account: "bob"},
			identity.Binding{Identity: "loggedout-work", Host: "github.com", Kind: identity.ScopeDirectory, Path: boundDir},
		)
		require.NoError(t, err)

		cmd := exec.Command(gitPath,
			"-c", "credential.helper=",
			"-c", "credential.helper="+helper1,
			"-c", "credential.helper="+helper2,
			"credential", "fill",
		)
		cmd.Dir = boundDir
		cmd.Stdin = strings.NewReader("protocol=https\nhost=github.com\nusername=bob\n\n")
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		env := []string{
			"GIT_TERMINAL_PROMPT=0",
			"GH_WANT_HELPER_PROCESS=1",
			"GH_CONFIG_DIR=" + cfgDir,
			"GH_ACCOUNT=",
			"GH_HOST=",
			"GH_TOKEN=",
			"GITHUB_TOKEN=",
			"GH_ENTERPRISE_TOKEN=",
			"GITHUB_ENTERPRISE_TOKEN=",
		}
		for _, kv := range os.Environ() {
			k, _, _ := strings.Cut(kv, "=")
			switch strings.ToUpper(k) {
			case "GH_TOKEN", "GITHUB_TOKEN", "GH_ENTERPRISE_TOKEN", "GITHUB_ENTERPRISE_TOKEN",
				"GH_HOST", "GH_ACCOUNT", "GH_CONFIG_DIR",
				"GIT_TERMINAL_PROMPT", "GH_WANT_HELPER_PROCESS":
				continue
			}
			env = append(env, kv)
		}
		cmd.Env = env
		err = cmd.Run()
		require.Error(t, err)
		assert.NotContains(t, stdout.String(), "FALLBACK_TOKEN")
		assert.Contains(t, stderr.String(), `identity "loggedout-work" binds this directory to github.com account "bob", which is not logged in`)
	})

	t.Run("multi-remote fork with owner bindings routes each remote accurately via real git credential fill", func(t *testing.T) {
		gitPath, err := exec.LookPath("git")
		if err != nil {
			t.Skip("git not found in PATH")
		}
		git.IsolateConfig(t)

		tmp := t.TempDir()
		cfgDir := filepath.Join(tmp, "gh-config")
		globalGitCfg := filepath.Join(tmp, "global.gitconfig")
		t.Setenv("GIT_CONFIG_GLOBAL", globalGitCfg)
		require.NoError(t, os.MkdirAll(cfgDir, 0o700))

		hostsYAML := heredoc.Doc(`
			github.com:
			    git_protocol: https
			    user: alice
			    users:
			        alice:
			            oauth_token: ALICE_TOK
			        bob:
			            oauth_token: BOB_TOK
			        carol:
			            oauth_token: CAROL_TOK
		`)
		require.NoError(t, os.WriteFile(filepath.Join(cfgDir, "hosts.yml"), []byte(hostsYAML), 0o600))

		testBin, err := os.Executable()
		require.NoError(t, err)
		wrapper := filepath.Join(tmp, "fake-gh")
		if runtime.GOOS == "windows" {
			wrapper += ".bat"
			script := fmt.Sprintf("@echo off\r\n\"%s\" -test.run=^TestHelperProcess$ -- %%3\r\n", testBin)
			require.NoError(t, os.WriteFile(wrapper, []byte(script), 0o700))
		} else {
			script := fmt.Sprintf("#!/bin/sh\nexec '%s' -test.run='^TestHelperProcess$' -- \"$3\"\n", testBin)
			require.NoError(t, os.WriteFile(wrapper, []byte(script), 0o700))
		}

		// Configure global fallback helper AND pre-include global usernames (both wildcard
		// and host-scoped) to verify credentials/owners/<host>.gitconfig clears them with username =.
		globalInit := fmt.Sprintf("[credential]\n\tusername = globaluser\n[credential \"https://github.com\"]\n\thelper =\n\thelper = \"!'%s' auth git-credential\"\n\tusername = alice\n", filepath.ToSlash(wrapper))
		require.NoError(t, os.WriteFile(globalGitCfg, []byte(globalInit), 0o600))

		gc := &git.Client{GitPath: gitPath, GhPath: wrapper}
		store := identity.NewStore(identity.StoreOptions{
			ConfigDir: cfgDir,
			GhPath:    wrapper,
			GitClient: gc,
		})
		_, err = store.CreateIdentity(t.Context(), identity.Identity{Name: "acme-bob", Host: "github.com", Account: "bob"})
		require.NoError(t, err)
		_, err = store.CreateIdentity(t.Context(), identity.Identity{Name: "beta-carol", Host: "github.com", Account: "carol"})
		require.NoError(t, err)
		require.NoError(t, store.SetBinding(t.Context(), identity.Binding{Identity: "acme-bob", Host: "github.com", Kind: identity.ScopeOwner, Path: "acme"}))
		require.NoError(t, store.SetBinding(t.Context(), identity.Binding{Identity: "beta-carol", Host: "github.com", Kind: identity.ScopeOwner, Path: "beta"}))

		fillInRepo := func(repoDir, stdin string) (string, string, error) {
			cmd := exec.Command(gitPath, "credential", "fill")
			cmd.Dir = repoDir
			cmd.Stdin = strings.NewReader(stdin)
			var outBuf, errBuf bytes.Buffer
			cmd.Stdout = &outBuf
			cmd.Stderr = &errBuf
			env := []string{
				"GIT_TERMINAL_PROMPT=0",
				"GIT_CONFIG_NOSYSTEM=1",
				"GIT_CONFIG_GLOBAL=" + globalGitCfg,
				"GH_WANT_HELPER_PROCESS=1",
				"GH_CONFIG_DIR=" + cfgDir,
				"GH_ACCOUNT=",
				"GH_HOST=",
				"GH_TOKEN=",
				"GITHUB_TOKEN=",
				"GH_ENTERPRISE_TOKEN=",
				"GITHUB_ENTERPRISE_TOKEN=",
			}
			for _, kv := range os.Environ() {
				k, _, _ := strings.Cut(kv, "=")
				switch strings.ToUpper(k) {
				case "GH_TOKEN", "GITHUB_TOKEN", "GH_ENTERPRISE_TOKEN", "GITHUB_ENTERPRISE_TOKEN",
					"GH_HOST", "GH_ACCOUNT", "GH_CONFIG_DIR",
					"GIT_TERMINAL_PROMPT", "GH_WANT_HELPER_PROCESS",
					"GIT_CONFIG_GLOBAL", "GIT_CONFIG_NOSYSTEM":
					continue
				}
				env = append(env, kv)
			}
			cmd.Env = env
			err := cmd.Run()
			return outBuf.String(), errBuf.String(), err
		}

		// Scenario A: fork with bound origin (acme -> bob) and unbound upstream (other -> alice).
		forkUnbound := filepath.Join(tmp, "fork-unbound")
		require.NoError(t, os.MkdirAll(forkUnbound, 0o755))
		require.NoError(t, exec.Command(gitPath, "-C", forkUnbound, "init", "-q").Run())
		require.NoError(t, exec.Command(gitPath, "-C", forkUnbound, "remote", "add", "origin", "https://github.com/acme/app.git").Run())
		require.NoError(t, exec.Command(gitPath, "-C", forkUnbound, "remote", "add", "upstream", "https://github.com/other/app.git").Run())

		out, errOut, err := fillInRepo(forkUnbound, "url=https://github.com/acme/app.git\n\n")
		require.NoError(t, err, errOut)
		assert.Contains(t, out, "username=bob\n")
		assert.Contains(t, out, "password=BOB_TOK\n")

		out, errOut, err = fillInRepo(forkUnbound, "url=https://github.com/other/app.git\n\n")
		require.NoError(t, err, errOut)
		assert.Contains(t, out, "username=alice\n")
		assert.Contains(t, out, "password=ALICE_TOK\n")

		// Scenario B: multi-remote repo with two different bound owners (acme -> bob, beta -> carol).
		forkTwoBound := filepath.Join(tmp, "fork-two-bound")
		require.NoError(t, os.MkdirAll(forkTwoBound, 0o755))
		require.NoError(t, exec.Command(gitPath, "-C", forkTwoBound, "init", "-q").Run())
		require.NoError(t, exec.Command(gitPath, "-C", forkTwoBound, "remote", "add", "origin", "https://github.com/acme/app.git").Run())
		require.NoError(t, exec.Command(gitPath, "-C", forkTwoBound, "remote", "add", "upstream", "https://github.com/beta/app.git").Run())

		out, errOut, err = fillInRepo(forkTwoBound, "url=https://github.com/acme/app.git\n\n")
		require.NoError(t, err, errOut)
		assert.Contains(t, out, "username=bob\n")
		assert.Contains(t, out, "password=BOB_TOK\n")

		out, errOut, err = fillInRepo(forkTwoBound, "url=https://github.com/beta/app.git\n\n")
		require.NoError(t, err, errOut)
		assert.Contains(t, out, "username=carol\n")
		assert.Contains(t, out, "password=CAROL_TOK\n")

		// Scenario C: real embedded conflicting URL username still fails closed with quit=true.
		out, errOut, err = fillInRepo(forkTwoBound, "url=https://wronguser@github.com/acme/app.git\n\n")
		require.Error(t, err)
		assert.NotContains(t, out, "BOB_TOK")
		assert.Contains(t, errOut, "remote URL username conflicts with bound identity")

		// Scenario D: local useHttpPath = false strips path=; helper must fail closed.
		require.NoError(t, exec.Command(gitPath, "-C", forkUnbound, "config", "--local", "credential.https://github.com.useHttpPath", "false").Run())
		out, errOut, err = fillInRepo(forkUnbound, "url=https://github.com/other/app.git\n\n")
		require.Error(t, err)
		assert.NotContains(t, out, "BOB_TOK")
		assert.NotContains(t, out, "ALICE_TOK")
		assert.Contains(t, errOut, "credential.useHttpPath")

		// Scenario E: split fetch url (unbound) and pushurl (bound owner).
		// Git's hasconfig:remote.*.url: matches fetch URLs only, so pushurl alone
		// does not activate the owner binding and falls back to active alice;
		// binding the repository directly routes the push to bob.
		splitRepo := filepath.Join(tmp, "split-pushurl-repo")
		require.NoError(t, os.MkdirAll(splitRepo, 0o755))
		require.NoError(t, exec.Command(gitPath, "-C", splitRepo, "init", "-q").Run())
		require.NoError(t, exec.Command(gitPath, "-C", splitRepo, "remote", "add", "origin", "https://github.com/other/app.git").Run())
		require.NoError(t, exec.Command(gitPath, "-C", splitRepo, "remote", "set-url", "--push", "origin", "https://github.com/acme/app.git").Run())

		usePathCmd := exec.Command(gitPath, "-C", splitRepo, "config", "--get", "credential.https://github.com.useHttpPath")
		usePathCmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+globalGitCfg)
		assert.Error(t, usePathCmd.Run(), "hasconfig:remote.*.url: must not activate on pushurl alone")

		out, errOut, err = fillInRepo(splitRepo, "url=https://github.com/acme/app.git\n\n")
		require.NoError(t, err, errOut)
		assert.Contains(t, out, "username=alice\n")
		assert.Contains(t, out, "password=ALICE_TOK\n")

		splitScope, err := identity.ResolveRepoScope(t.Context(), gc, splitRepo)
		require.NoError(t, err)
		require.NoError(t, store.SetBinding(t.Context(), identity.Binding{
			Identity: "acme-bob",
			Host:     "github.com",
			Kind:     identity.ScopeRepository,
			Path:     splitScope.CommonDir,
		}))
		out, errOut, err = fillInRepo(splitRepo, "url=https://github.com/acme/app.git\n\n")
		require.NoError(t, err, errOut)
		assert.Contains(t, out, "username=bob\n")
		assert.Contains(t, out, "password=BOB_TOK\n")
	})

	t.Run("mixed-remote owner checkout resets host helper through gh while repo-local override still wins", func(t *testing.T) {
		gitPath, err := exec.LookPath("git")
		if err != nil {
			t.Skip("git not found in PATH")
		}
		git.IsolateConfig(t)

		tmp := t.TempDir()
		cfgDir := filepath.Join(tmp, "gh-config")
		globalGitCfg := filepath.Join(tmp, "global.gitconfig")
		t.Setenv("GIT_CONFIG_GLOBAL", globalGitCfg)
		require.NoError(t, os.MkdirAll(cfgDir, 0o700))

		hostsYAML := heredoc.Doc(`
			github.com:
			    git_protocol: https
			    user: alice
			    users:
			        alice:
			            oauth_token: ALICE_TOK
			        bob:
			            oauth_token: BOB_TOK
		`)
		require.NoError(t, os.WriteFile(filepath.Join(cfgDir, "hosts.yml"), []byte(hostsYAML), 0o600))

		testBin, err := os.Executable()
		require.NoError(t, err)
		wrapper := filepath.Join(tmp, "fake-gh")
		if runtime.GOOS == "windows" {
			wrapper += ".bat"
			script := fmt.Sprintf("@echo off\r\n\"%s\" -test.run=^TestHelperProcess$ -- %%3\r\n", testBin)
			require.NoError(t, os.WriteFile(wrapper, []byte(script), 0o700))
		} else {
			script := fmt.Sprintf("#!/bin/sh\nexec '%s' -test.run='^TestHelperProcess$' -- \"$3\"\n", testBin)
			require.NoError(t, os.WriteFile(wrapper, []byte(script), 0o700))
		}

		// Global Git config sets a custom non-gh helper AND a host-wide username
		// for github.com (no global gh helper). Use `git config --file` so Git
		// properly quotes the `;` in the shell helper instead of parsing it as
		// an INI comment.
		customGlobal := `!f() { echo username=custom-global; echo password=CUSTOM_GLOBAL_TOK; }; f`
		require.NoError(t, exec.Command(gitPath, "config", "--file", globalGitCfg, "credential.helper", customGlobal).Run())
		require.NoError(t, exec.Command(gitPath, "config", "--file", globalGitCfg, "credential.https://github.com.username", "global-host-user").Run())

		mixedRepo := filepath.Join(tmp, "mixed-remote")
		require.NoError(t, os.MkdirAll(mixedRepo, 0o755))
		require.NoError(t, exec.Command(gitPath, "-C", mixedRepo, "init", "-q").Run())
		require.NoError(t, exec.Command(gitPath, "-C", mixedRepo, "remote", "add", "origin", "https://github.com/AcMe/app.git").Run())
		require.NoError(t, exec.Command(gitPath, "-C", mixedRepo, "remote", "add", "upstream", "https://github.com/other/app.git").Run())

		fillInRepo := func(stdin string) (string, string, error) {
			cmd := exec.Command(gitPath, "credential", "fill")
			cmd.Dir = mixedRepo
			cmd.Stdin = strings.NewReader(stdin)
			var outBuf, errBuf bytes.Buffer
			cmd.Stdout = &outBuf
			cmd.Stderr = &errBuf
			env := []string{
				"GIT_TERMINAL_PROMPT=0",
				"GIT_CONFIG_NOSYSTEM=1",
				"GIT_CONFIG_GLOBAL=" + globalGitCfg,
				"GH_WANT_HELPER_PROCESS=1",
				"GH_CONFIG_DIR=" + cfgDir,
				"GH_ACCOUNT=",
				"GH_HOST=",
				"GH_TOKEN=",
				"GITHUB_TOKEN=",
				"GH_ENTERPRISE_TOKEN=",
				"GITHUB_ENTERPRISE_TOKEN=",
			}
			for _, kv := range os.Environ() {
				k, _, _ := strings.Cut(kv, "=")
				switch strings.ToUpper(k) {
				case "GH_TOKEN", "GITHUB_TOKEN", "GH_ENTERPRISE_TOKEN", "GITHUB_ENTERPRISE_TOKEN",
					"GH_HOST", "GH_ACCOUNT", "GH_CONFIG_DIR",
					"GIT_TERMINAL_PROMPT", "GH_WANT_HELPER_PROCESS",
					"GIT_CONFIG_GLOBAL", "GIT_CONFIG_NOSYSTEM":
					continue
				}
				env = append(env, kv)
			}
			cmd.Env = env
			err := cmd.Run()
			return outBuf.String(), errBuf.String(), err
		}

		// Baseline before owner binding: custom global helper is genuinely active for github.com.
		out, errOut, err := fillInRepo("url=https://github.com/other/app.git\n\n")
		require.NoError(t, err, errOut)
		assert.Contains(t, out, "username=custom-global\n")
		assert.Contains(t, out, "password=CUSTOM_GLOBAL_TOK\n")

		gc := &git.Client{GitPath: gitPath, GhPath: wrapper}
		store := identity.NewStore(identity.StoreOptions{
			ConfigDir: cfgDir,
			GhPath:    wrapper,
			GitClient: gc,
		})
		_, err = store.CreateIdentity(t.Context(), identity.Identity{Name: "acme-bob", Host: "github.com", Account: "bob"})
		require.NoError(t, err)
		require.NoError(t, store.SetBinding(t.Context(), identity.Binding{
			Identity: "acme-bob",
			Host:     "github.com",
			Kind:     identity.ScopeOwner,
			Path:     "acme",
		}))

		// Bound owner (case-insensitive AcMe) resolves to bob via gh, clearing global custom helper & username.
		out, errOut, err = fillInRepo("url=https://github.com/AcMe/app.git\n\n")
		require.NoError(t, err, errOut)
		assert.Contains(t, out, "username=bob\n")
		assert.Contains(t, out, "password=BOB_TOK\n")

		// Unbound remote on the same host routes through gh to active alice (not custom-global).
		out, errOut, err = fillInRepo("url=https://github.com/other/app.git\n\n")
		require.NoError(t, err, errOut)
		assert.Contains(t, out, "username=alice\n")
		assert.Contains(t, out, "password=ALICE_TOK\n")

		// Repo-local override in .git/config for other/app still wins over managed host-scoped reset.
		localOtherHelper := `!f() { echo username=local-other; echo password=LOCAL_OTHER_TOK; }; f`
		require.NoError(t, exec.Command(gitPath, "-C", mixedRepo, "config", "--local", "credential.https://github.com/other/app.git.helper", "").Run())
		require.NoError(t, exec.Command(gitPath, "-C", mixedRepo, "config", "--local", "--add", "credential.https://github.com/other/app.git.helper", localOtherHelper).Run())

		out, errOut, err = fillInRepo("url=https://github.com/other/app.git\n\n")
		require.NoError(t, err, errOut)
		assert.Contains(t, out, "username=local-other\n")
		assert.Contains(t, out, "password=LOCAL_OTHER_TOK\n")

		// Bound owner remote still resolves to bob.
		out, errOut, err = fillInRepo("url=https://github.com/AcMe/app.git\n\n")
		require.NoError(t, err, errOut)
		assert.Contains(t, out, "username=bob\n")
		assert.Contains(t, out, "password=BOB_TOK\n")
	})

	t.Run("pathless gist.github.com and gist.<ghes> fallback skip parent owner bindings including broken owner identities", func(t *testing.T) {
		cfg, _ := ghconfig.NewIsolatedTestConfig(t, "")
		_, err := cfg.Authentication().Login("github.com", "alice", "ALICE_TOK", "https", false)
		require.NoError(t, err)
		_, err = cfg.Authentication().Login("github.com", "bob", "BOB_TOK", "https", false)
		require.NoError(t, err)
		require.NoError(t, cfg.Authentication().SwitchUser("github.com", "alice"))

		_, err = cfg.Authentication().Login("ghe.internal", "alice-ghe", "ALICE_GHE_TOK", "https", false)
		require.NoError(t, err)
		_, err = cfg.Authentication().Login("ghe.internal", "bob-ghe", "BOB_GHE_TOK", "https", false)
		require.NoError(t, err)
		require.NoError(t, cfg.Authentication().SwitchUser("ghe.internal", "alice-ghe"))

		tmpDir := t.TempDir()
		gc := &git.Client{GitPath: gitPath, GhPath: "gh"}
		store := identity.NewStore(identity.StoreOptions{
			ConfigDir:       filepath.Join(tmpDir, "gh-config"),
			GhPath:          "gh",
			GitClient:       gc,
			GlobalGitConfig: filepath.Join(tmpDir, "global.gitconfig"),
		})
		repoDir := filepath.Join(tmpDir, "acme-repo")
		require.NoError(t, os.MkdirAll(repoDir, 0o755))
		require.NoError(t, exec.Command(gitPath, "-C", repoDir, "init", "-q").Run())
		require.NoError(t, exec.Command(gitPath, "-C", repoDir, "remote", "add", "origin", "https://github.com/acme/app.git").Run())
		require.NoError(t, exec.Command(gitPath, "-C", repoDir, "remote", "add", "corp", "https://ghe.internal/acme/app.git").Run())

		_, err = store.CreateIdentity(t.Context(), identity.Identity{Name: "acme-bob", Host: "github.com", Account: "bob"})
		require.NoError(t, err)
		require.NoError(t, store.SetBinding(t.Context(), identity.Binding{
			Identity: "acme-bob", Host: "github.com", Kind: identity.ScopeOwner, Path: "acme",
		}))

		// Broken owner identity on ghe.internal (delete its identity file on disk
		// after binding so loading that owner identity would fail if evaluated).
		_, err = store.CreateIdentity(t.Context(), identity.Identity{Name: "broken-ghe", Host: "ghe.internal", Account: "bob-ghe"})
		require.NoError(t, err)
		require.NoError(t, store.SetBinding(t.Context(), identity.Binding{
			Identity: "broken-ghe", Host: "ghe.internal", Kind: identity.ScopeOwner, Path: "acme",
		}))
		require.NoError(t, os.Remove(store.IdentityPath("broken-ghe")))

		cfgFunc := func() (gh.Config, error) { return cfg, nil }
		resolver := authresolve.New(cfgFunc)
		resolver.SetScopeProvider(identity.NewScopeProvider(store, gc, func() (string, error) { return repoDir, nil }))

		// 1. Pathless gist.github.com normalizes to github.com; must use active
		// user alice and NOT infer github.com owner binding acme-bob from cwd.
		ios1, stdin1, stdout1, stderr1 := iostreams.Test()
		fmt.Fprint(stdin1, "protocol=https\nhost=gist.github.com\n\n")
		require.NoError(t, helperRun(&CredentialOptions{
			IO: ios1, Config: cfgFunc, Resolver: resolver, Operation: "get",
		}))
		assert.Contains(t, stdout1.String(), "username=alice\npassword=ALICE_TOK\n")
		assert.Empty(t, stderr1.String())

		// 2. Pathless gist.ghe.internal falls back to ghe.internal; must skip
		// the broken owner identity on ghe.internal and resolve active alice-ghe.
		ios2, stdin2, stdout2, stderr2 := iostreams.Test()
		fmt.Fprint(stdin2, "protocol=https\nhost=gist.ghe.internal\n\n")
		require.NoError(t, helperRun(&CredentialOptions{
			IO: ios2, Config: cfgFunc, Resolver: resolver, Operation: "get",
		}))
		assert.Contains(t, stdout2.String(), "username=alice-ghe\npassword=ALICE_GHE_TOK\n")
		assert.Empty(t, stderr2.String())
	})
}

func TestHelperProcess(t *testing.T) {
	if os.Getenv("GH_WANT_HELPER_PROCESS") != "1" {
		return
	}
	keyring.MockInit()
	var op string
	for i, arg := range os.Args {
		if arg == "--" && i+1 < len(os.Args) {
			op = os.Args[i+1]
			break
		}
	}
	cfgFunc := func() (gh.Config, error) {
		return ghconfig.NewConfig()
	}
	resolver := authresolve.New(cfgFunc)
	gc := &git.Client{}
	store := identity.NewStore(identity.StoreOptions{ConfigDir: os.Getenv("GH_CONFIG_DIR"), GitClient: gc})
	resolver.SetScopeProvider(identity.NewScopeProvider(store, gc, os.Getwd))
	if acc := strings.TrimSpace(os.Getenv("GH_ACCOUNT")); acc != "" {
		resolver.SetSelection(authresolve.Selection{Account: acc, Source: authresolve.SourceEnvAccount})
	}
	opts := &CredentialOptions{
		IO: &iostreams.IOStreams{
			In:     os.Stdin,
			Out:    os.Stdout,
			ErrOut: os.Stderr,
		},
		Config:    cfgFunc,
		Resolver:  resolver,
		Operation: op,
	}
	if err := helperRun(opts); err != nil {
		os.Exit(1)
	}
	os.Exit(0)
}
