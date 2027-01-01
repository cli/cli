package factory

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cli/cli/v2/git"
	"github.com/cli/cli/v2/internal/authresolve"
	"github.com/cli/cli/v2/internal/config"
	"github.com/cli/cli/v2/internal/gh"
	ghmock "github.com/cli/cli/v2/internal/gh/mock"
	"github.com/cli/cli/v2/internal/identity"
	"github.com/cli/cli/v2/internal/telemetry"
	"github.com/cli/cli/v2/pkg/cmdutil"
	"github.com/cli/cli/v2/pkg/httpmock"
	"github.com/cli/cli/v2/pkg/iostreams"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func Test_BaseRepo(t *testing.T) {
	tests := []struct {
		name       string
		remotes    git.RemoteSet
		override   string
		wantsErr   bool
		wantsName  string
		wantsOwner string
		wantsHost  string
	}{
		{
			name: "matching remote",
			remotes: git.RemoteSet{
				git.NewRemote("origin", "https://nonsense.com/owner/repo.git"),
			},
			wantsName:  "repo",
			wantsOwner: "owner",
			wantsHost:  "nonsense.com",
		},
		{
			name: "no matching remote",
			remotes: git.RemoteSet{
				git.NewRemote("origin", "https://test.com/owner/repo.git"),
			},
			wantsErr: true,
		},
		{
			name: "override with matching remote",
			remotes: git.RemoteSet{
				git.NewRemote("origin", "https://test.com/owner/repo.git"),
			},
			override:   "test.com",
			wantsName:  "repo",
			wantsOwner: "owner",
			wantsHost:  "test.com",
		},
		{
			name: "override with no matching remote",
			remotes: git.RemoteSet{
				git.NewRemote("origin", "https://nonsense.com/owner/repo.git"),
			},
			override: "test.com",
			wantsErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rr := &remoteResolver{
				readRemotes: func() (git.RemoteSet, error) {
					return tt.remotes, nil
				},
				getConfig: func() (gh.Config, error) {
					cfg := &ghmock.ConfigMock{}
					cfg.AuthenticationFunc = func() gh.AuthConfig {
						authCfg := &config.AuthConfig{}
						hosts := []string{"nonsense.com"}
						if tt.override != "" {
							hosts = append([]string{tt.override}, hosts...)
						}
						authCfg.SetHosts(hosts)
						authCfg.SetActiveToken("", "")
						authCfg.SetDefaultHost("nonsense.com", "hosts")
						if tt.override != "" {
							authCfg.SetDefaultHost(tt.override, "GH_HOST")
						}
						return authCfg
					}
					return cfg, nil
				},
			}
			remotes := rr.Resolver()
			f := &cmdutil.Factory{
				BaseRepo: BaseRepoFunc(remotes),
			}
			repo, err := f.BaseRepo()
			if tt.wantsErr {
				assert.Error(t, err)
				return
			}
			assert.NoError(t, err)
			assert.Equal(t, tt.wantsName, repo.RepoName())
			assert.Equal(t, tt.wantsOwner, repo.RepoOwner())
			assert.Equal(t, tt.wantsHost, repo.RepoHost())
		})
	}
}

func Test_SmartBaseRepo(t *testing.T) {
	pu, _ := url.Parse("https://test.com/newowner/newrepo.git")

	tests := []struct {
		name       string
		remotes    git.RemoteSet
		override   string
		wantsErr   bool
		wantsName  string
		wantsOwner string
		wantsHost  string
		tty        bool
		httpStubs  func(*httpmock.Registry)
	}{
		{
			name: "override with matching remote",
			remotes: git.RemoteSet{
				git.NewRemote("origin", "https://test.com/owner/repo.git"),
			},
			override:   "test.com",
			wantsName:  "repo",
			wantsOwner: "owner",
			wantsHost:  "test.com",
		},
		{
			name: "override with matching remote and base resolution",
			remotes: git.RemoteSet{
				&git.Remote{Name: "origin",
					Resolved: "base",
					FetchURL: pu,
					PushURL:  pu},
			},
			override:   "test.com",
			wantsName:  "newrepo",
			wantsOwner: "newowner",
			wantsHost:  "test.com",
		},
		{
			name: "override with matching remote and nonbase resolution",
			remotes: git.RemoteSet{
				&git.Remote{Name: "origin",
					Resolved: "johnny/test",
					FetchURL: pu,
					PushURL:  pu},
			},
			override:   "test.com",
			wantsName:  "test",
			wantsOwner: "johnny",
			wantsHost:  "test.com",
		},
		{
			name: "override with no matching remote",
			remotes: git.RemoteSet{
				git.NewRemote("origin", "https://example.com/owner/repo.git"),
			},
			override: "test.com",
			wantsErr: true,
		},

		{
			name: "only one remote",
			remotes: git.RemoteSet{
				git.NewRemote("origin", "https://github.com/owner/repo.git"),
			},
			wantsName:  "repo",
			wantsOwner: "owner",
			wantsHost:  "github.com",
			tty:        true,
			httpStubs: func(reg *httpmock.Registry) {
				reg.Register(
					httpmock.GraphQL("RepositoryNetwork"),
					httpmock.StringResponse(`
						{
						  "data": {
						    "viewer": {
						      "login": "someone"
						    },
						    "repo_000": {
						      "id": "MDEwOlJlcG9zaXRvcnkxMDM3MjM2Mjc=",
						      "name": "repo",
						      "owner": {
						        "login": "owner"
						      },
						      "viewerPermission": "READ",
						      "defaultBranchRef": {
						        "name": "master"
						      },
						      "isPrivate": false,
						      "parent": null
						    }
						  }
						}
					`))
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := &cmdutil.Factory{}
			rr := &remoteResolver{
				readRemotes: func() (git.RemoteSet, error) {
					return tt.remotes, nil
				},
				getConfig: func() (gh.Config, error) {
					cfg := &ghmock.ConfigMock{}
					cfg.AuthenticationFunc = func() gh.AuthConfig {
						authCfg := &config.AuthConfig{}
						hosts := []string{"nonsense.com"}
						if tt.override != "" {
							hosts = append([]string{tt.override}, hosts...)
						}
						authCfg.SetHosts(hosts)
						authCfg.SetActiveToken("", "")
						authCfg.SetDefaultHost("nonsense.com", "hosts")
						if tt.override != "" {
							authCfg.SetDefaultHost(tt.override, "GH_HOST")
						}
						return authCfg
					}
					return cfg, nil
				},
			}
			reg := &httpmock.Registry{}
			defer reg.Verify(t)
			ios, _, _, _ := iostreams.Test()
			ios.SetStdinTTY(tt.tty)
			ios.SetStdoutTTY(tt.tty)
			if tt.httpStubs != nil {
				tt.httpStubs(reg)
			}
			f.IOStreams = ios
			f.HttpClient = func() (*http.Client, error) { return &http.Client{Transport: reg}, nil }
			f.Remotes = rr.Resolver()
			f.BaseRepo = SmartBaseRepoFunc(f)
			repo, err := f.BaseRepo()
			if tt.wantsErr {
				assert.Error(t, err)
				return
			}
			assert.NoError(t, err)
			assert.Equal(t, tt.wantsName, repo.RepoName())
			assert.Equal(t, tt.wantsOwner, repo.RepoOwner())
			assert.Equal(t, tt.wantsHost, repo.RepoHost())
		})
	}
}

// Defined in pkg/cmdutil/repo_override.go but test it along with other BaseRepo functions
func Test_OverrideBaseRepo(t *testing.T) {
	tests := []struct {
		name        string
		remotes     git.RemoteSet
		config      gh.Config
		envOverride string
		argOverride string
		wantsErr    bool
		wantsName   string
		wantsOwner  string
		wantsHost   string
	}{
		{
			name:        "override from argument",
			argOverride: "override/test",
			wantsHost:   "github.com",
			wantsOwner:  "override",
			wantsName:   "test",
		},
		{
			name:        "override from environment",
			envOverride: "somehost.com/override/test",
			wantsHost:   "somehost.com",
			wantsOwner:  "override",
			wantsName:   "test",
		},
		{
			name: "no override",
			remotes: git.RemoteSet{
				git.NewRemote("origin", "https://nonsense.com/owner/repo.git"),
			},
			config:     defaultConfig(),
			wantsHost:  "nonsense.com",
			wantsOwner: "owner",
			wantsName:  "repo",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.envOverride != "" {
				t.Setenv("GH_REPO", tt.envOverride)
			}
			rr := &remoteResolver{
				readRemotes: func() (git.RemoteSet, error) {
					return tt.remotes, nil
				},
				getConfig: func() (gh.Config, error) {
					return tt.config, nil
				},
			}
			remotes := rr.Resolver()
			f := &cmdutil.Factory{
				BaseRepo: cmdutil.OverrideBaseRepoFunc(BaseRepoFunc(remotes), tt.argOverride),
			}
			repo, err := f.BaseRepo()
			if tt.wantsErr {
				assert.Error(t, err)
				return
			}
			assert.NoError(t, err)
			assert.Equal(t, tt.wantsName, repo.RepoName())
			assert.Equal(t, tt.wantsOwner, repo.RepoOwner())
			assert.Equal(t, tt.wantsHost, repo.RepoHost())
		})
	}
}

func TestSSOURL(t *testing.T) {
	tests := []struct {
		name       string
		host       string
		sso        string
		wantStderr string
		wantSSO    string
	}{
		{
			name:       "SSO challenge in response header",
			host:       "github.com",
			sso:        "required; url=https://github.com/login/sso?return_to=xyz&param=123abc; another",
			wantStderr: "",
			wantSSO:    "https://github.com/login/sso?return_to=xyz&param=123abc",
		},
	}

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if sso := r.URL.Query().Get("sso"); sso != "" {
			w.Header().Set("X-GitHub-SSO", sso)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer ts.Close()

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := config.NewMockConfig()
			ios, _, _, stderr := iostreams.Test()
			client, err := HttpClientFunc(func() (gh.Config, error) { return cfg, nil }, ios, "v1.2.3", "", &telemetry.NoOpService{})()
			require.NoError(t, err)
			req, err := http.NewRequest("GET", ts.URL, nil)
			if tt.sso != "" {
				q := req.URL.Query()
				q.Set("sso", tt.sso)
				req.URL.RawQuery = q.Encode()
			}
			req.Host = tt.host
			require.NoError(t, err)

			res, err := client.Do(req)
			require.NoError(t, err)

			assert.Equal(t, 204, res.StatusCode)
			assert.Equal(t, tt.wantStderr, stderr.String())
			assert.Equal(t, tt.wantSSO, SSOURL())
		})
	}
}

func TestPlainHttpClient(t *testing.T) {
	var receivedHeaders *http.Header
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedHeaders = &r.Header
		w.WriteHeader(http.StatusNoContent)
	}))
	defer ts.Close()

	ios, _, _, _ := iostreams.Test()
	client, err := plainHttpClientFunc(ios, "v1.2.3", "", &telemetry.NoOpService{})()
	require.NoError(t, err)

	req, err := http.NewRequest("GET", ts.URL, nil)
	require.NoError(t, err)
	res, err := client.Do(req)
	require.NoError(t, err)

	assert.Equal(t, 204, res.StatusCode)
	assert.Equal(t, []string{"GitHub CLI v1.2.3"}, receivedHeaders.Values("User-Agent"))
	assert.Equal(t, []string{"2022-11-28"}, receivedHeaders.Values("X-GitHub-Api-Version"))
	assert.Nil(t, receivedHeaders.Values("Authorization"))
	assert.Nil(t, receivedHeaders.Values("Content-Type"))
	assert.Nil(t, receivedHeaders.Values("Accept"))
	assert.Nil(t, receivedHeaders.Values("Time-Zone"))
}

func TestTokenRefresherHttpClient(t *testing.T) {
	// The token refresher client renews tokens from within an ordinary request. Under GH_DEBUG=api it must log only a
	// head line, never a full request/response trace, so a refresh does not interleave a verbose trace in the middle
	// of the request the user is inspecting.
	t.Setenv("GH_DEBUG", "api")

	var receivedHeaders *http.Header
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedHeaders = &r.Header
		w.WriteHeader(http.StatusNoContent)
	}))
	defer ts.Close()

	ios, _, _, stderr := iostreams.Test()

	client, err := tokenRefresherHttpClientFunc(ios, "v1.2.3", "", &telemetry.NoOpService{})()
	require.NoError(t, err)

	req, err := http.NewRequest("POST", ts.URL, nil)
	require.NoError(t, err)
	res, err := client.Do(req)
	require.NoError(t, err)

	assert.Equal(t, 204, res.StatusCode)
	assert.Equal(t, []string{"GitHub CLI v1.2.3"}, receivedHeaders.Values("User-Agent"))
	assert.Equal(t, []string{"2022-11-28"}, receivedHeaders.Values("X-GitHub-Api-Version"))
	assert.Nil(t, receivedHeaders.Values("Authorization"))
	assert.Nil(t, receivedHeaders.Values("Content-Type"))
	assert.Nil(t, receivedHeaders.Values("Accept"))
	assert.Nil(t, receivedHeaders.Values("Time-Zone"))

	// Head lines are present, but the verbose request/response header lines are not.
	logOutput := stderr.String()
	assert.Contains(t, logOutput, "* Request to "+ts.URL)
	assert.NotContains(t, logOutput, "> POST")
	assert.NotContains(t, logOutput, "< HTTP")
}

func TestOAuthAppHttpClientDoesNotLogCredentials(t *testing.T) {
	config.NewIsolatedTestConfig(t, "")
	t.Setenv("GH_DEBUG", "api")
	t.Setenv("GH_TOKEN", "gho_unrelated_user")

	reader, writer, err := os.Pipe()
	require.NoError(t, err)
	originalStderr := os.Stderr
	os.Stderr = writer
	t.Cleanup(func() {
		os.Stderr = originalStderr
		reader.Close()
		writer.Close()
	})
	receivedHeaders := make(chan http.Header, 2)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedHeaders <- r.Header.Clone()
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Test-Secret", "response-secret")
		w.WriteHeader(http.StatusInternalServerError)
		if _, err := io.WriteString(w, `{"message":"gho_sensitive_token app-secret response-secret"}`); err != nil {
			t.Errorf("write response: %v", err)
		}
	}))
	defer ts.Close()

	client, err := oauthAppHttpClientFunc("v1.2.3", "test-agent", &telemetry.NoOpService{})()
	require.NoError(t, err)
	for _, withAppAuth := range []bool{false, true} {
		req, err := http.NewRequest(http.MethodDelete, ts.URL,
			strings.NewReader(`{"access_token":"gho_sensitive_token"}`))
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/json")
		if withAppAuth {
			req.SetBasicAuth("app-client", "app-secret")
		}
		res, err := client.Do(req)
		require.NoError(t, err)
		_, err = io.Copy(io.Discard, res.Body)
		require.NoError(t, err)
		require.NoError(t, res.Body.Close())
		require.Equal(t, http.StatusInternalServerError, res.StatusCode)
		headers := <-receivedHeaders
		if withAppAuth {
			require.Equal(t, req.Header.Get("Authorization"), headers.Get("Authorization"))
		} else {
			require.Empty(t, headers.Get("Authorization"))
		}
		require.Equal(t, "GitHub CLI v1.2.3 Agent/test-agent", headers.Get("User-Agent"))
		require.Equal(t, "2022-11-28", headers.Get("X-GitHub-Api-Version"))
	}
	require.NoError(t, writer.Close())
	os.Stderr = originalStderr
	logged, err := io.ReadAll(reader)
	require.NoError(t, err)
	require.Empty(t, string(logged))
}

func TestNewGitClient(t *testing.T) {
	tests := []struct {
		name          string
		config        gh.Config
		executable    string
		wantAuthHosts []string
		wantGhPath    string
	}{
		{
			name:          "creates git client",
			config:        defaultConfig(),
			executable:    filepath.Join("path", "to", "gh"),
			wantAuthHosts: []string{"nonsense.com"},
			wantGhPath:    filepath.Join("path", "to", "gh"),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := &cmdutil.Factory{}
			f.Config = func() (gh.Config, error) {
				if tt.config == nil {
					return config.NewMockConfig(), nil
				} else {
					return tt.config, nil
				}
			}
			f.ExecutablePath = tt.executable
			ios, _, _, _ := iostreams.Test()
			f.IOStreams = ios
			c := newGitClient(f)
			assert.Equal(t, tt.wantGhPath, c.GhPath)
			assert.Equal(t, ios.In, c.Stdin)
			assert.Equal(t, ios.Out, c.Stdout)
			assert.Equal(t, ios.ErrOut, c.Stderr)
		})
	}

	t.Run("AuthEnv propagates selected account", func(t *testing.T) {
		ios, _, _, _ := iostreams.Test()
		cfgFunc := func() (gh.Config, error) { return config.NewMockConfig(), nil }
		resolver := authresolve.New(cfgFunc)
		resolver.SetSelection(authresolve.Selection{Account: "bob", Source: authresolve.SourceFlag})
		f := &cmdutil.Factory{
			IOStreams:       ios,
			Config:          cfgFunc,
			AccountResolver: resolver,
			ExecutablePath:  "gh",
		}
		c := newGitClient(f)
		require.NotNil(t, c.AuthEnv)

		auth, err := c.AuthEnv()
		require.NoError(t, err)
		assert.Equal(t, git.Authentication{Env: []string{"GH_ACCOUNT=bob"}, Account: "bob"}, auth)

		resolver.SetSelection(authresolve.Selection{})
		auth, err = c.AuthEnv()
		require.NoError(t, err)
		assert.Equal(t, git.Authentication{}, auth)
	})
}

func defaultConfig() *ghmock.ConfigMock {
	cfg := config.NewMockConfigFromString("")
	cfg.Set("nonsense.com", "oauth_token", "BLAH")
	return cfg
}

// recordingAuthConfig is a gh.AuthConfig that records SetTokenRefresher and SetErrOut calls. It embeds the interface
// so it satisfies gh.AuthConfig without implementing every method; only those two are exercised by these tests.
type recordingAuthConfig struct {
	gh.AuthConfig
	setCalls      int
	lastRefresher gh.TokenRefresher
	errOut        io.Writer
}

func (r *recordingAuthConfig) SetErrOut(w io.Writer) {
	r.errOut = w
}

func (r *recordingAuthConfig) SetTokenRefresher(refresher gh.TokenRefresher) {
	r.setCalls++
	r.lastRefresher = refresher
}

func TestConfigWithTokenRefresher(t *testing.T) {
	t.Run("injects a refresher once across multiple config resolutions", func(t *testing.T) {
		authCfg := &recordingAuthConfig{}
		cfg := &ghmock.ConfigMock{AuthenticationFunc: func() gh.AuthConfig { return authCfg }}
		plainCalls := 0
		plainClientFunc := func() (*http.Client, error) {
			plainCalls++
			return &http.Client{}, nil
		}

		wrapped := configWithTokenRefresher(func() (gh.Config, error) { return cfg, nil }, plainClientFunc, io.Discard)

		got, err := wrapped()
		require.NoError(t, err)
		require.Same(t, cfg, got)
		require.Equal(t, 1, authCfg.setCalls)
		require.NotNil(t, authCfg.lastRefresher)
		require.Equal(t, io.Discard, authCfg.errOut)

		// A second resolution reuses the already-injected refresher rather than building another.
		_, err = wrapped()
		require.NoError(t, err)
		require.Equal(t, 1, authCfg.setCalls)
		require.Equal(t, 1, plainCalls)
	})

	t.Run("skips injection when the plain client cannot be built", func(t *testing.T) {
		authCfg := &recordingAuthConfig{}
		cfg := &ghmock.ConfigMock{AuthenticationFunc: func() gh.AuthConfig { return authCfg }}
		plainClientFunc := func() (*http.Client, error) { return nil, errors.New("no client") }

		wrapped := configWithTokenRefresher(func() (gh.Config, error) { return cfg, nil }, plainClientFunc, io.Discard)

		got, err := wrapped()
		require.NoError(t, err)
		require.Same(t, cfg, got)
		require.Equal(t, 0, authCfg.setCalls)
	})

	t.Run("propagates a configuration error without injecting", func(t *testing.T) {
		plainCalls := 0
		plainClientFunc := func() (*http.Client, error) {
			plainCalls++
			return &http.Client{}, nil
		}

		wrapped := configWithTokenRefresher(func() (gh.Config, error) { return nil, errors.New("config boom") }, plainClientFunc, io.Discard)

		_, err := wrapped()
		require.EqualError(t, err, "config boom")
		require.Equal(t, 0, plainCalls)
	})
}

func TestHttpClientFuncWithResolverUsesSelectedAccount(t *testing.T) {
	cfg, _ := config.NewIsolatedTestConfig(t, "")
	_, err := cfg.Authentication().Login("github.com", "alice", "TOK_ALICE", "", false)
	require.NoError(t, err)
	_, err = cfg.Authentication().Login("github.com", "bob", "TOK_BOB", "", false)
	require.NoError(t, err)
	require.NoError(t, cfg.Authentication().SwitchUser("github.com", "alice"))

	var gotAuth string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusNoContent)
	}))
	defer ts.Close()

	ios, _, _, _ := iostreams.Test()
	cfgFunc := func() (gh.Config, error) { return cfg, nil }
	resolver := authresolve.New(cfgFunc)
	resolver.SetSelection(authresolve.Selection{Account: "bob", Source: authresolve.SourceFlag})

	client, err := HttpClientFuncWithResolver(resolver, ios, "v1.2.3", "", &telemetry.NoOpService{})()
	require.NoError(t, err)

	req, err := http.NewRequest("GET", ts.URL, nil)
	require.NoError(t, err)
	req.Host = "api.github.com"

	res, err := client.Do(req)
	require.NoError(t, err)
	assert.Equal(t, http.StatusNoContent, res.StatusCode)
	assert.Equal(t, "token TOK_BOB", gotAuth)

	activeUser, err := cfg.Authentication().ActiveUser("github.com")
	require.NoError(t, err)
	assert.Equal(t, "alice", activeUser)
}

func TestFactoryNewWiresScopeProvider(t *testing.T) {
	t.Run("attaches ScopeProvider and skips git subprocesses when auth.gitconfig is absent", func(t *testing.T) {
		cfg, _ := config.NewIsolatedTestConfig(t, "")
		ios, _, _, _ := iostreams.Test()
		f := New("v1.0.0", "", func() (gh.Config, error) { return cfg, nil }, ios, "gh", &telemetry.NoOpService{})
		require.NotNil(t, f.AccountResolver.ScopeProvider())
		f.GitClient.GitPath = filepath.Join(t.TempDir(), "no-such-git")

		_, ok, err := f.AccountResolver.ScopeProvider().ResolveScope(t.Context(), "github.com")
		require.NoError(t, err)
		assert.False(t, ok)
	})

	t.Run("attaches ScopeProvider and resolves bound directory", func(t *testing.T) {
		git.IsolateConfig(t)
		cfg, _ := config.NewIsolatedTestConfig(t, "")
		_, err := cfg.Authentication().Login("github.com", "alice", "TOK_ALICE", "https", false)
		require.NoError(t, err)
		_, err = cfg.Authentication().Login("github.com", "bob", "TOK_BOB", "https", false)
		require.NoError(t, err)
		require.NoError(t, cfg.Authentication().SwitchUser("github.com", "alice"))

		workDir := filepath.Join(t.TempDir(), "bound-work")
		require.NoError(t, os.MkdirAll(workDir, 0o755))
		globalGitCfg := filepath.Join(t.TempDir(), "global.gitconfig")
		store := identity.NewStore(identity.StoreOptions{
			ConfigDir:       os.Getenv("GH_CONFIG_DIR"),
			GhPath:          "gh",
			GitClient:       &git.Client{},
			GlobalGitConfig: globalGitCfg,
		})
		_, err = store.CreateIdentityAndBind(t.Context(),
			identity.Identity{Name: "work", Host: "github.com", Account: "bob"},
			identity.Binding{Identity: "work", Host: "github.com", Kind: identity.ScopeDirectory, Path: workDir},
		)
		require.NoError(t, err)

		origWd, err := os.Getwd()
		require.NoError(t, err)
		require.NoError(t, os.Chdir(workDir))
		t.Cleanup(func() { _ = os.Chdir(origWd) })

		var gotAuth string
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotAuth = r.Header.Get("Authorization")
			w.WriteHeader(http.StatusNoContent)
		}))
		defer ts.Close()

		ios, _, _, _ := iostreams.Test()
		f := New("v1.0.0", "", func() (gh.Config, error) { return cfg, nil }, ios, "gh", &telemetry.NoOpService{})
		require.NotNil(t, f.AccountResolver.ScopeProvider())

		client, err := f.HttpClient()
		require.NoError(t, err)
		req, err := http.NewRequest("GET", ts.URL, nil)
		require.NoError(t, err)
		req.Host = "api.github.com"

		res, err := client.Do(req)
		require.NoError(t, err)
		assert.Equal(t, http.StatusNoContent, res.StatusCode)
		assert.Equal(t, "token TOK_BOB", gotAuth)
	})

	t.Run("does not apply GH_REPO as default owner for commands without EnableRepoOverride", func(t *testing.T) {
		git.IsolateConfig(t)
		cfg, _ := config.NewIsolatedTestConfig(t, "")
		_, err := cfg.Authentication().Login("github.com", "alice", "TOK_ALICE", "https", false)
		require.NoError(t, err)
		_, err = cfg.Authentication().Login("github.com", "bob", "TOK_BOB", "https", false)
		require.NoError(t, err)
		require.NoError(t, cfg.Authentication().SwitchUser("github.com", "alice"))

		unboundDir := filepath.Join(t.TempDir(), "unbound")
		require.NoError(t, os.MkdirAll(unboundDir, 0o755))
		globalGitCfg := filepath.Join(t.TempDir(), "global.gitconfig")
		store := identity.NewStore(identity.StoreOptions{
			ConfigDir:       os.Getenv("GH_CONFIG_DIR"),
			GhPath:          "gh",
			GitClient:       &git.Client{},
			GlobalGitConfig: globalGitCfg,
		})
		_, err = store.CreateIdentityAndBind(t.Context(),
			identity.Identity{Name: "acme-bob", Host: "github.com", Account: "bob"},
			identity.Binding{Identity: "acme-bob", Host: "github.com", Kind: identity.ScopeOwner, Path: "acme"},
		)
		require.NoError(t, err)

		origWd, err := os.Getwd()
		require.NoError(t, err)
		require.NoError(t, os.Chdir(unboundDir))
		t.Cleanup(func() { _ = os.Chdir(origWd) })

		t.Setenv("GH_REPO", "acme/app")

		var gotAuth string
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotAuth = r.Header.Get("Authorization")
			w.WriteHeader(http.StatusNoContent)
		}))
		defer ts.Close()

		ios, _, _, _ := iostreams.Test()
		f := New("v1.0.0", "", func() (gh.Config, error) { return cfg, nil }, ios, "gh", &telemetry.NoOpService{})

		client, err := f.HttpClient()
		require.NoError(t, err)
		req, err := http.NewRequest(http.MethodGet, ts.URL+"/user", nil)
		require.NoError(t, err)
		req.Host = "api.github.com"

		res, err := client.Do(req)
		require.NoError(t, err)
		assert.Equal(t, http.StatusNoContent, res.StatusCode)
		assert.Equal(t, "token TOK_ALICE", gotAuth)
	})
}
