package clone

import (
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/cli/cli/v2/git"
	"github.com/cli/cli/v2/internal/authresolve"
	"github.com/cli/cli/v2/internal/config"
	"github.com/cli/cli/v2/internal/gh"
	"github.com/cli/cli/v2/internal/identity"
	"github.com/cli/cli/v2/internal/run"
	"github.com/cli/cli/v2/pkg/cmdutil"
	"github.com/cli/cli/v2/pkg/httpmock"
	"github.com/cli/cli/v2/pkg/iostreams"
	"github.com/cli/cli/v2/test"
	ghssh "github.com/cli/go-gh/v2/pkg/ssh"
	"github.com/google/shlex"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNewCmdClone(t *testing.T) {
	testCases := []struct {
		name     string
		args     string
		wantOpts CloneOptions
		wantErr  string
	}{
		{
			name:    "no arguments",
			args:    "",
			wantErr: "cannot clone: repository argument required",
		},
		{
			name: "repo argument",
			args: "OWNER/REPO",
			wantOpts: CloneOptions{
				Repository: "OWNER/REPO",
				GitArgs:    []string{},
			},
		},
		{
			name: "directory argument",
			args: "OWNER/REPO mydir",
			wantOpts: CloneOptions{
				Repository: "OWNER/REPO",
				GitArgs:    []string{"mydir"},
			},
		},
		{
			name: "git clone arguments",
			args: "OWNER/REPO -- --depth 1 --recurse-submodules",
			wantOpts: CloneOptions{
				Repository: "OWNER/REPO",
				GitArgs:    []string{"--depth", "1", "--recurse-submodules"},
			},
		},
		{
			name: "no-upstream flag",
			args: "OWNER/REPO --no-upstream",
			wantOpts: CloneOptions{
				Repository: "OWNER/REPO",
				GitArgs:    []string{},
				NoUpstream: true,
			},
		},
		{
			name:    "no-upstream with upstream-remote-name",
			args:    "OWNER/REPO --no-upstream --upstream-remote-name test",
			wantErr: "if any flags in the group [upstream-remote-name no-upstream] are set none of the others can be; [no-upstream upstream-remote-name] were all set",
		},
		{
			name:    "unknown argument",
			args:    "OWNER/REPO --depth 1",
			wantErr: "unknown flag: --depth\nSeparate git clone flags with '--'.",
		},
	}
	for _, tt := range testCases {
		t.Run(tt.name, func(t *testing.T) {
			ios, stdin, stdout, stderr := iostreams.Test()
			fac := &cmdutil.Factory{IOStreams: ios}

			var opts *CloneOptions
			cmd := NewCmdClone(fac, func(co *CloneOptions) error {
				opts = co
				return nil
			})

			argv, err := shlex.Split(tt.args)
			require.NoError(t, err)
			cmd.SetArgs(argv)

			cmd.SetIn(stdin)
			cmd.SetOut(stderr)
			cmd.SetErr(stderr)

			_, err = cmd.ExecuteC()
			if tt.wantErr != "" {
				assert.EqualError(t, err, tt.wantErr)
				return
			} else {
				assert.NoError(t, err)
			}

			assert.Equal(t, "", stdout.String())
			assert.Equal(t, "", stderr.String())

			assert.Equal(t, tt.wantOpts.Repository, opts.Repository)
			assert.Equal(t, tt.wantOpts.GitArgs, opts.GitArgs)
			assert.Equal(t, tt.wantOpts.NoUpstream, opts.NoUpstream)
		})
	}
}

func runCloneCommand(httpClient *http.Client, cli string) (*test.CmdOut, error) {
	return runCloneCommandWithConfig(httpClient, config.NewMockConfig(), cli)
}

func runCloneCommandWithConfig(httpClient *http.Client, cfg gh.Config, cli string) (*test.CmdOut, error) {
	ios, stdin, stdout, stderr := iostreams.Test()
	cfgFunc := func() (gh.Config, error) {
		return cfg, nil
	}
	gc := &git.Client{
		GhPath:  "some/path/gh",
		GitPath: "some/path/git",
	}
	fac := &cmdutil.Factory{
		IOStreams: ios,
		HttpClient: func() (*http.Client, error) {
			return httpClient, nil
		},
		Config:          cfgFunc,
		AccountResolver: authresolve.New(cfgFunc),
		IdentityStore:   identity.NewStore(identity.StoreOptions{GhPath: gc.GhPath, GitClient: gc}),
		GitClient:       gc,
	}

	cmd := NewCmdClone(fac, nil)

	argv, err := shlex.Split(cli)
	cmd.SetArgs(argv)

	cmd.SetIn(stdin)
	cmd.SetOut(stderr)
	cmd.SetErr(stderr)

	if err != nil {
		panic(err)
	}

	_, err = cmd.ExecuteC()

	if err != nil {
		return nil, err
	}

	return &test.CmdOut{OutBuf: stdout, ErrBuf: stderr}, nil
}

func Test_RepoClone(t *testing.T) {
	tests := []struct {
		name        string
		args        string
		sshURL      string
		gitProtocol string
		want        string
	}{
		{
			name: "shorthand",
			args: "OWNER/REPO",
			want: "git clone https://github.com/OWNER/REPO.git",
		},
		{
			name: "shorthand with directory",
			args: "OWNER/REPO target_directory",
			want: "git clone https://github.com/OWNER/REPO.git target_directory",
		},
		{
			name: "clone arguments",
			args: "OWNER/REPO -- -o upstream --depth 1",
			want: "git clone -o upstream --depth 1 https://github.com/OWNER/REPO.git",
		},
		{
			name: "clone arguments with directory",
			args: "OWNER/REPO target_directory -- -o upstream --depth 1",
			want: "git clone -o upstream --depth 1 https://github.com/OWNER/REPO.git target_directory",
		},
		{
			name: "HTTPS URL",
			args: "https://github.com/OWNER/REPO",
			want: "git clone https://github.com/OWNER/REPO.git",
		},
		{
			name: "HTTPS URL with extra path parts",
			args: "https://github.com/OWNER/REPO/extra/part?key=value#fragment",
			want: "git clone https://github.com/OWNER/REPO.git",
		},
		{
			name:   "SSH URL",
			args:   "git@github.com:OWNER/REPO.git",
			sshURL: "git@github.com:OWNER/REPO.git",
			want:   "git clone git@github.com:OWNER/REPO.git",
		},
		{
			name:        "GitHub.com SSH certificate authority URL",
			args:        "OWNER/REPO",
			sshURL:      "org-1234@github.com:OWNER/REPO.git",
			gitProtocol: "ssh",
			want:        "git clone org-1234@github.com:OWNER/REPO.git",
		},
		{
			name:   "GHE.com SSH certificate authority URL",
			args:   "test-prodweu01@test-prodweu01.ghe.com:OWNER/REPO.git",
			sshURL: "test-prodweu01_1234@test-prodweu01.ghe.com:OWNER/REPO.git",
			want:   "git clone test-prodweu01_1234@test-prodweu01.ghe.com:OWNER/REPO.git",
		},
		{
			name: "Non-canonical capitalization",
			args: "Owner/Repo",
			want: "git clone https://github.com/OWNER/REPO.git",
		},
		{
			name: "clone wiki",
			args: "Owner/Repo.wiki",
			want: "git clone https://github.com/OWNER/REPO.wiki.git",
		},
		{
			name:        "clone wiki with SSH certificate authority URL",
			args:        "Owner/Repo.wiki",
			sshURL:      "org-1234@github.com:OWNER/REPO.git",
			gitProtocol: "ssh",
			want:        "git clone org-1234@github.com:OWNER/REPO.wiki.git",
		},
		{
			name: "wiki URL",
			args: "https://github.com/owner/repo.wiki",
			want: "git clone https://github.com/OWNER/REPO.wiki.git",
		},
		{
			name: "wiki URL with extra path parts",
			args: "https://github.com/owner/repo.wiki/extra/path?key=value#fragment",
			want: "git clone https://github.com/OWNER/REPO.wiki.git",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reg := &httpmock.Registry{}
			defer reg.Verify(t)
			reg.Register(
				httpmock.GraphQL(`query RepositoryInfo\b`),
				httpmock.StringResponse(`
				{ "data": { "repository": {
					"name": "REPO",
					"owner": {
						"login": "OWNER"
					},
					"sshUrl": "`+tt.sshURL+`",
					"hasWikiEnabled": true
				} } }
				`))

			httpClient := &http.Client{Transport: reg}

			cs, restore := run.Stub()
			defer restore(t)
			cs.Register(tt.want, 0, "")

			cfg := config.NewMockConfig()
			if tt.gitProtocol != "" {
				cfg.Set("", "git_protocol", tt.gitProtocol)
			}
			output, err := runCloneCommandWithConfig(httpClient, cfg, tt.args)
			if err != nil {
				t.Fatalf("error running command `repo clone`: %v", err)
			}

			assert.Equal(t, "", output.String())
			assert.Equal(t, "", output.Stderr())
		})
	}
}

func Test_RepoClone_missingSSHURL(t *testing.T) {
	reg := &httpmock.Registry{}
	defer reg.Verify(t)
	reg.Register(
		httpmock.GraphQL(`query RepositoryInfo\b`),
		httpmock.StringResponse(`
			{ "data": { "repository": {
				"name": "REPO",
				"owner": {"login": "OWNER"}
			} } }
		`))

	cfg := config.NewMockConfig()
	cfg.Set("", "git_protocol", "ssh")

	_, err := runCloneCommandWithConfig(&http.Client{Transport: reg}, cfg, "OWNER/REPO")
	require.EqualError(t, err, "invalid API response: repository OWNER/REPO is missing sshUrl")
}

func Test_RepoClone_hasParent(t *testing.T) {
	reg := &httpmock.Registry{}
	defer reg.Verify(t)
	reg.Register(
		httpmock.GraphQL(`query RepositoryInfo\b`),
		httpmock.StringResponse(`
				{ "data": { "repository": {
					"name": "REPO",
					"owner": {
						"login": "OWNER"
					},
					"parent": {
						"name": "ORIG",
						"owner": {
							"login": "hubot"
						},
						"defaultBranchRef": {
							"name": "trunk"
						}
					}
				} } }
				`))

	httpClient := &http.Client{Transport: reg}

	cs, cmdTeardown := run.Stub()
	defer cmdTeardown(t)

	cs.Register(`git clone https://github.com/OWNER/REPO.git`, 0, "")
	cs.Register(`git -C REPO remote add -t trunk upstream https://github.com/hubot/ORIG.git`, 0, "")
	cs.Register(`git -C REPO fetch upstream`, 0, "")
	cs.Register(`git -C REPO remote set-branches upstream *`, 0, "")
	cs.Register(`git -C REPO config --add remote.upstream.gh-resolved base`, 0, "")

	_, err := runCloneCommand(httpClient, "OWNER/REPO")
	if err != nil {
		t.Fatalf("error running command `repo clone`: %v", err)
	}
}

func Test_RepoClone_hasParentWithSSHCertificateAuthorityURLs(t *testing.T) {
	reg := &httpmock.Registry{}
	defer reg.Verify(t)
	reg.Register(
		httpmock.GraphQL(`query RepositoryInfo\b`),
		httpmock.StringResponse(`
			{ "data": { "repository": {
				"name": "REPO",
				"owner": {"login": "OWNER"},
				"sshUrl": "org-1234@github.com:OWNER/REPO.git",
				"parent": {
					"name": "ORIG",
					"owner": {"login": "hubot"},
					"sshUrl": "org-5678@github.com:hubot/ORIG.git",
					"defaultBranchRef": {"name": "trunk"}
				}
			} } }
		`))

	cfg := config.NewMockConfig()
	cfg.Set("", "git_protocol", "ssh")
	httpClient := &http.Client{Transport: reg}

	cs, cmdTeardown := run.Stub()
	defer cmdTeardown(t)
	cs.Register(`git clone org-1234@github.com:OWNER/REPO.git`, 0, "")
	cs.Register(`git -C REPO remote add -t trunk upstream org-5678@github.com:hubot/ORIG.git`, 0, "")
	cs.Register(`git -C REPO fetch upstream`, 0, "")
	cs.Register(`git -C REPO remote set-branches upstream *`, 0, "")
	cs.Register(`git -C REPO config --add remote.upstream.gh-resolved base`, 0, "")

	_, err := runCloneCommandWithConfig(httpClient, cfg, "OWNER/REPO")
	require.NoError(t, err)
}

func Test_RepoClone_hasParent_upstreamRemoteName(t *testing.T) {
	reg := &httpmock.Registry{}
	defer reg.Verify(t)
	reg.Register(
		httpmock.GraphQL(`query RepositoryInfo\b`),
		httpmock.StringResponse(`
				{ "data": { "repository": {
					"name": "REPO",
					"owner": {
						"login": "OWNER"
					},
					"parent": {
						"name": "ORIG",
						"owner": {
							"login": "hubot"
						},
						"defaultBranchRef": {
							"name": "trunk"
						}
					}
				} } }
				`))

	httpClient := &http.Client{Transport: reg}

	cs, cmdTeardown := run.Stub()
	defer cmdTeardown(t)

	cs.Register(`git clone https://github.com/OWNER/REPO.git`, 0, "")
	cs.Register(`git -C REPO remote add -t trunk test https://github.com/hubot/ORIG.git`, 0, "")
	cs.Register(`git -C REPO fetch test`, 0, "")
	cs.Register(`git -C REPO remote set-branches test *`, 0, "")
	cs.Register(`git -C REPO config --add remote.test.gh-resolved base`, 0, "")

	_, err := runCloneCommand(httpClient, "OWNER/REPO --upstream-remote-name test")
	if err != nil {
		t.Fatalf("error running command `repo clone`: %v", err)
	}
}

func Test_RepoClone_withoutUsername(t *testing.T) {
	reg := &httpmock.Registry{}
	defer reg.Verify(t)
	reg.Register(
		httpmock.GraphQL(`query UserCurrent\b`),
		httpmock.StringResponse(`
		{ "data": { "viewer": {
			"login": "OWNER"
		}}}`))
	reg.Register(
		httpmock.GraphQL(`query RepositoryInfo\b`),
		httpmock.StringResponse(`
				{ "data": { "repository": {
					"name": "REPO",
					"owner": {
						"login": "OWNER"
					}
				} } }
				`))

	httpClient := &http.Client{Transport: reg}

	cs, restore := run.Stub()
	defer restore(t)
	cs.Register(`git clone https://github\.com/OWNER/REPO\.git`, 0, "")

	output, err := runCloneCommand(httpClient, "REPO")
	if err != nil {
		t.Fatalf("error running command `repo clone`: %v", err)
	}

	assert.Equal(t, "", output.String())
	assert.Equal(t, "", output.Stderr())
}

func Test_RepoClone_hasParent_noUpstream(t *testing.T) {
	reg := &httpmock.Registry{}
	defer reg.Verify(t)
	reg.Register(
		httpmock.GraphQL(`query RepositoryInfo\b`),
		httpmock.StringResponse(`
				{ "data": { "repository": {
					"name": "REPO",
					"owner": {
						"login": "OWNER"
					},
					"parent": {
						"name": "ORIG",
						"owner": {
							"login": "hubot"
						},
						"defaultBranchRef": {
							"name": "trunk"
						}
					}
				} } }
				`))

	httpClient := &http.Client{Transport: reg}

	cs, cmdTeardown := run.Stub()
	defer cmdTeardown(t)

	cs.Register(`git clone https://github.com/OWNER/REPO.git`, 0, "")
	cs.Register(`git -C REPO config --add remote.origin.gh-resolved base`, 0, "")

	_, err := runCloneCommand(httpClient, "OWNER/REPO --no-upstream")
	if err != nil {
		t.Fatalf("error running command `repo clone`: %v", err)
	}
}

func Test_RepoClone_noParent_noUpstream(t *testing.T) {
	reg := &httpmock.Registry{}
	defer reg.Verify(t)
	reg.Register(
		httpmock.GraphQL(`query RepositoryInfo\b`),
		httpmock.StringResponse(`
				{ "data": { "repository": {
					"name": "REPO",
					"owner": {
						"login": "OWNER"
					}
				} } }
				`))

	httpClient := &http.Client{Transport: reg}

	cs, cmdTeardown := run.Stub()
	defer cmdTeardown(t)

	cs.Register(`git clone https://github.com/OWNER/REPO.git`, 0, "")

	_, err := runCloneCommand(httpClient, "OWNER/REPO --no-upstream")
	if err != nil {
		t.Fatalf("error running command `repo clone`: %v", err)
	}
}

func TestSimplifyURL(t *testing.T) {
	tests := []struct {
		name        string
		raw         string
		expectedRaw string
	}{
		{
			name:        "empty",
			raw:         "",
			expectedRaw: "",
		},
		{
			name:        "no change, no path",
			raw:         "https://github.com",
			expectedRaw: "https://github.com",
		},
		{
			name:        "no change, single part path",
			raw:         "https://github.com/owner",
			expectedRaw: "https://github.com/owner",
		},
		{
			name:        "no change, two-part path",
			raw:         "https://github.com/owner/repo",
			expectedRaw: "https://github.com/owner/repo",
		},
		{
			name:        "no change, three-part path",
			raw:         "https://github.com/owner/repo/pulls",
			expectedRaw: "https://github.com/owner/repo",
		},
		{
			name:        "no change, two-part path, with query, with fragment",
			raw:         "https://github.com/owner/repo?key=value#fragment",
			expectedRaw: "https://github.com/owner/repo",
		},
		{
			name:        "no change, single part path, with query, with fragment",
			raw:         "https://github.com/owner?key=value#fragment",
			expectedRaw: "https://github.com/owner",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			u, err := url.Parse(tt.raw)
			require.NoError(t, err)
			result := simplifyURL(u)
			assert.Equal(t, tt.expectedRaw, result.String())
		})
	}
}

func TestSSHCloneCommandModifiers(t *testing.T) {
	cfg, _ := config.NewIsolatedTestConfig(t, "")
	_, err := cfg.Authentication().Login("github.com", "alice", "ALICE_TOK", "ssh", false)
	require.NoError(t, err)
	_, err = cfg.Authentication().Login("github.com", "bob", "BOB_TOK", "ssh", false)
	require.NoError(t, err)
	require.NoError(t, cfg.Authentication().SwitchUser("github.com", "alice"))

	tmp := t.TempDir()
	globalCfg := filepath.Join(tmp, "global.gitconfig")
	t.Setenv("GIT_CONFIG_GLOBAL", globalCfg)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	store := identity.NewStore(identity.StoreOptions{
		ConfigDir:       filepath.Join(tmp, "gh-config"),
		GhPath:          "/usr/local/bin/gh",
		GitClient:       &git.Client{},
		GlobalGitConfig: globalCfg,
	})
	_, err = store.CreateIdentity(t.Context(), identity.Identity{
		Name:    "work-ssh",
		Host:    "github.com",
		Account: "bob",
		SSHHost: "github-work",
	})
	require.NoError(t, err)
	_, err = store.CreateIdentity(t.Context(), identity.Identity{
		Name:    "https-only",
		Host:    "github.com",
		Account: "alice",
	})
	require.NoError(t, err)
	require.NoError(t, store.SetBinding(t.Context(), identity.Binding{
		Identity: "work-ssh",
		Host:     "github.com",
		Kind:     identity.ScopeOwner,
		Path:     "acme",
	}))
	require.NoError(t, store.SetBinding(t.Context(), identity.Binding{
		Identity: "https-only",
		Host:     "github.com",
		Kind:     identity.ScopeOwner,
		Path:     "plain",
	}))

	newOpts := func(sel authresolve.Selection, env map[string]string) *CloneOptions {
		r := authresolve.New(func() (gh.Config, error) { return cfg, nil })
		r.SetScopeProvider(identity.NewScopeProvider(store, nil, func() (string, error) { return tmp, nil }))
		r.SetSelection(sel)
		return &CloneOptions{
			AccountResolver: r,
			IdentityStore:   store,
			ExecutablePath:  "/usr/local/bin/gh",
			EnvLookup: func(k string) (string, bool) {
				v, ok := env[k]
				return v, ok
			},
		}
	}

	t.Run("SSH clone for owner bound to SSHHost injects GIT_SSH_COMMAND and preserves pre-existing command", func(t *testing.T) {
		opts := newOpts(authresolve.Selection{}, map[string]string{
			"GIT_SSH_COMMAND": "ssh -o BatchMode=yes",
		})
		mods, idName, err := sshCloneCommandModifiers(t.Context(), opts, cfg, "github.com", "acme", "ssh", "")
		require.NoError(t, err)
		assert.Equal(t, "work-ssh", idName)
		require.Len(t, mods, 1)

		cmd := &git.Command{Cmd: &exec.Cmd{Env: []string{"PATH=/usr/bin", "GIT_SSH_COMMAND=ssh -o BatchMode=yes"}}}
		mods[0](cmd)
		assert.Contains(t, cmd.Env, "GIT_SSH_COMMAND="+identity.FormatGitSSHCommand("/usr/local/bin/gh"))
		assert.Contains(t, cmd.Env, identity.EnvIdentitySSHCommand+"=ssh -o BatchMode=yes")
		assert.Contains(t, cmd.Env, "GIT_SSH_VARIANT=ssh")
	})

	t.Run("does not copy existing gh auth git-ssh into GH_IDENTITY_SSH_COMMAND and passes fallbackIdentity for fork upstream", func(t *testing.T) {
		opts := newOpts(authresolve.Selection{}, map[string]string{
			"GIT_SSH_COMMAND": "gh auth git-ssh",
		})
		mods, idName, err := sshCloneCommandModifiers(t.Context(), opts, cfg, "github.com", "unbound-upstream", "ssh", "work-ssh")
		require.NoError(t, err)
		assert.Equal(t, "work-ssh", idName)
		require.Len(t, mods, 1)

		cmd := &git.Command{Cmd: &exec.Cmd{Env: []string{"PATH=/usr/bin", "GIT_SSH_COMMAND=gh auth git-ssh"}}}
		mods[0](cmd)
		for _, kv := range cmd.Env {
			assert.NotContains(t, kv, identity.EnvIdentitySSHCommand+"=")
		}
		assert.Contains(t, cmd.Env, identity.EnvIdentitySSHIdentity+"=work-ssh")

		// Upstream owner with an explicit HTTPS-only binding (SSHHost == "") must fail closed.
		_, _, err = sshCloneCommandModifiers(t.Context(), opts, cfg, "github.com", "plain", "ssh", "work-ssh")
		require.ErrorContains(t, err, `identity "https-only" has no SSH host alias`)
	})

	t.Run("SSH clone with --account matching SSHHost injects GIT_SSH_COMMAND", func(t *testing.T) {
		opts := newOpts(authresolve.Selection{Account: "bob", Source: authresolve.SourceFlag}, nil)
		mods, idName, err := sshCloneCommandModifiers(t.Context(), opts, cfg, "github.com", "unbound-org", "ssh", "")
		require.NoError(t, err)
		assert.Equal(t, "work-ssh", idName)
		require.Len(t, mods, 1)
	})

	t.Run("SSH clone with GH_TOKEN fails closed when SSH-enabled identity governs", func(t *testing.T) {
		t.Setenv("GH_TOKEN", "ENV_TOK")
		opts := newOpts(authresolve.Selection{}, nil)
		_, _, err := sshCloneCommandModifiers(t.Context(), opts, cfg, "github.com", "acme", "ssh", "")
		require.ErrorContains(t, err, "cannot be applied to SSH")

		// Unbound org with no SSH identity still returns nil without error.
		mods, idName, err := sshCloneCommandModifiers(t.Context(), opts, cfg, "github.com", "unbound-org", "ssh", "")
		require.NoError(t, err)
		assert.Empty(t, mods)
		assert.Empty(t, idName)
	})

	t.Run("HTTPS clone and identities without SSHHost produce zero modifiers", func(t *testing.T) {
		opts := newOpts(authresolve.Selection{}, nil)
		mods, idName, err := sshCloneCommandModifiers(t.Context(), opts, cfg, "github.com", "acme", "https", "")
		require.NoError(t, err)
		assert.Empty(t, mods)
		assert.Empty(t, idName)

		mods, idName, err = sshCloneCommandModifiers(t.Context(), opts, cfg, "github.com", "plain", "ssh", "")
		require.NoError(t, err)
		assert.Empty(t, mods)
		assert.Empty(t, idName)

		mods, idName, err = sshCloneCommandModifiers(t.Context(), opts, cfg, "github.com", "unbound-org", "ssh", "")
		require.NoError(t, err)
		assert.Empty(t, mods)
		assert.Empty(t, idName)

		optsNoSSH := newOpts(authresolve.Selection{Account: "alice", Source: authresolve.SourceFlag}, nil)
		mods, idName, err = sshCloneCommandModifiers(t.Context(), optsNoSSH, cfg, "github.com", "acme", "ssh", "")
		require.NoError(t, err)
		assert.Empty(t, mods)
		assert.Empty(t, idName)
	})
}

type noopRunnable struct{}

func (noopRunnable) Run() error              { return nil }
func (noopRunnable) Output() ([]byte, error) { return nil, nil }

func envSliceLookup(env []string) func(string) (string, bool) {
	return func(key string) (string, bool) {
		for _, e := range slices.Backward(env) {
			k, v, ok := strings.Cut(e, "=")
			if ok && strings.EqualFold(k, key) {
				return v, true
			}
		}
		return "", false
	}
}

func TestRepoClone_ScopedSSHAndForkUpstreamHandoff(t *testing.T) {
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not found in PATH")
	}
	git.IsolateConfig(t)
	for _, k := range []string{"GH_TOKEN", "GITHUB_TOKEN", "GH_ENTERPRISE_TOKEN", "GITHUB_ENTERPRISE_TOKEN", "GH_ACCOUNT", "GIT_SSH_COMMAND", "GIT_SSH_VARIANT", identity.EnvIdentitySSHCommand, identity.EnvIdentitySSHIdentity} {
		t.Setenv(k, "")
	}

	cfg, _ := config.NewIsolatedTestConfig(t, "")
	_, err = cfg.Authentication().Login("github.com", "alice", "ALICE_TOK", "ssh", false)
	require.NoError(t, err)
	_, err = cfg.Authentication().Login("github.com", "bob", "BOB_TOK", "ssh", false)
	require.NoError(t, err)
	_, err = cfg.Authentication().Login("github.com", "carol", "CAROL_TOK", "ssh", false)
	require.NoError(t, err)
	require.NoError(t, cfg.Authentication().SwitchUser("github.com", "alice"))

	tmp := t.TempDir()
	globalGitCfg := filepath.Join(tmp, "global.gitconfig")
	t.Setenv("GIT_CONFIG_GLOBAL", globalGitCfg)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	gc := &git.Client{GitPath: gitPath, GhPath: "/usr/local/bin/gh"}
	store := identity.NewStore(identity.StoreOptions{
		ConfigDir:       filepath.Join(tmp, "gh-config"),
		GhPath:          "/usr/local/bin/gh",
		GitClient:       gc,
		GlobalGitConfig: globalGitCfg,
	})

	_, err = store.CreateIdentity(t.Context(), identity.Identity{Name: "repo-ssh", Host: "github.com", Account: "bob", SSHHost: "github-repo"})
	require.NoError(t, err)
	_, err = store.CreateIdentity(t.Context(), identity.Identity{Name: "fork-ssh", Host: "github.com", Account: "bob", SSHHost: "github-fork"})
	require.NoError(t, err)
	_, err = store.CreateIdentity(t.Context(), identity.Identity{Name: "upstream-ssh", Host: "github.com", Account: "carol", SSHHost: "github-upstream"})
	require.NoError(t, err)
	_, err = store.CreateIdentity(t.Context(), identity.Identity{Name: "upstream-https", Host: "github.com", Account: "alice"})
	require.NoError(t, err)

	boundRepo := filepath.Join(tmp, "bound-repo")
	unboundDir := filepath.Join(tmp, "unbound-dir")
	cloneTarget := filepath.Join(tmp, "cloned-app")
	for _, d := range []string{boundRepo, unboundDir, cloneTarget} {
		require.NoError(t, os.MkdirAll(d, 0o755))
	}
	require.NoError(t, exec.Command(gitPath, "-C", boundRepo, "init", "-q").Run())

	require.NoError(t, store.SetBinding(t.Context(), identity.Binding{
		Identity: "repo-ssh",
		Host:     "github.com",
		Kind:     identity.ScopeRepository,
		Path:     filepath.Join(boundRepo, ".git"),
	}))
	require.NoError(t, store.SetBinding(t.Context(), identity.Binding{
		Identity: "fork-ssh",
		Host:     "github.com",
		Kind:     identity.ScopeOwner,
		Path:     "fork-org",
	}))
	require.NoError(t, store.SetBinding(t.Context(), identity.Binding{
		Identity: "upstream-ssh",
		Host:     "github.com",
		Kind:     identity.ScopeOwner,
		Path:     "upstream-org",
	}))
	require.NoError(t, store.SetBinding(t.Context(), identity.Binding{
		Identity: "upstream-https",
		Host:     "github.com",
		Kind:     identity.ScopeOwner,
		Path:     "upstream-https-org",
	}))

	type capturedCmd struct {
		args []string
		env  []string
	}
	runForkClone := func(t *testing.T, cwd, forkOwner, parentOwner string) ([]capturedCmd, error) {
		t.Helper()
		reg := &httpmock.Registry{}
		reg.Register(
			httpmock.GraphQL(`query RepositoryInfo\b`),
			httpmock.StringResponse(`{
				"data": { "repository": {
					"name": "app",
					"owner": { "login": "`+forkOwner+`" },
					"sshUrl": "git@github.com:`+forkOwner+`/app.git",
					"parent": {
						"name": "app",
						"owner": { "login": "`+parentOwner+`" },
						"sshUrl": "git@github.com:`+parentOwner+`/app.git",
						"defaultBranchRef": { "name": "main" }
					}
				} }
			}`))

		var captured []capturedCmd
		origPrepare := run.PrepareCmd
		run.PrepareCmd = func(cmd *exec.Cmd) run.Runnable {
			// Let ScopeProvider's read-only `git rev-parse` probes run against
			// the real temp repository while stubbing mutating/network git steps.
			if slices.Contains(cmd.Args, "rev-parse") {
				return origPrepare(cmd)
			}
			captured = append(captured, capturedCmd{
				args: append([]string(nil), cmd.Args...),
				env:  append([]string(nil), cmd.Env...),
			})
			return noopRunnable{}
		}
		defer func() { run.PrepareCmd = origPrepare }()

		ios, _, _, _ := iostreams.Test()
		resolver := authresolve.New(func() (gh.Config, error) { return cfg, nil })
		resolver.SetScopeProvider(identity.NewScopeProvider(store, gc, func() (string, error) { return cwd, nil }))
		err := cloneRun(&CloneOptions{
			IO:              ios,
			HttpClient:      func() (*http.Client, error) { return &http.Client{Transport: reg}, nil },
			GitClient:       gc,
			Config:          func() (gh.Config, error) { return cfg, nil },
			AccountResolver: resolver,
			IdentityStore:   store,
			ExecutablePath:  "/usr/local/bin/gh",
			EnvLookup:       func(string) (string, bool) { return "", false },
			Repository:      forkOwner + "/app",
			GitArgs:         []string{cloneTarget},
			UpstreamName:    "upstream",
		})
		return captured, err
	}

	findGitSubcmd := func(t *testing.T, cmds []capturedCmd, sub string) capturedCmd {
		t.Helper()
		for _, c := range cmds {
			if slices.Contains(c.args, sub) {
				return c
			}
		}
		t.Fatalf("did not capture git %s invocation in %+v", sub, cmds)
		return capturedCmd{}
	}

	t.Run("repository binding routes both SSH clone and fork upstream fetch in unbound cloneDir", func(t *testing.T) {
		cmds, err := runForkClone(t, boundRepo, "some-fork", "unbound-upstream")
		require.NoError(t, err)

		cloneCmd := findGitSubcmd(t, cmds, "clone")
		cloneEnv := envSliceLookup(cloneCmd.env)
		sshCmdVal, ok := cloneEnv("GIT_SSH_COMMAND")
		require.True(t, ok)
		assert.Equal(t, identity.FormatGitSSHCommand("/usr/local/bin/gh"), sshCmdVal)

		// Route clone SSH invocation from boundRepo cwd -> github-repo.
		cloneRes, err := identity.RouteSSHInvocation(t.Context(), identity.SSHRouteOptions{
			Args:          []string{"git@github.com", "git-upload-pack 'some-fork/app.git'"},
			Store:         store,
			ScopeProvider: identity.NewScopeProvider(store, gc, func() (string, error) { return boundRepo, nil }),
			AuthConfig:    cfg.Authentication(),
			GitClient:     gc,
			Translator:    ghssh.NewTranslator(),
			Cwd:           func() (string, error) { return boundRepo, nil },
			EnvLookup:     cloneEnv,
		})
		require.NoError(t, err)
		assert.True(t, cloneRes.Rewritten)
		assert.Equal(t, "github-repo", cloneRes.SSHHost)

		// Route upstream fetch SSH invocation from UNBOUND cloneTarget -> GH_IDENTITY_SSH_IDENTITY hands off github-repo!
		fetchCmd := findGitSubcmd(t, cmds, "fetch")
		fetchEnv := envSliceLookup(fetchCmd.env)
		hintVal, hasHint := fetchEnv(identity.EnvIdentitySSHIdentity)
		require.True(t, hasHint)
		assert.Equal(t, "repo-ssh", hintVal)

		fetchRes, err := identity.RouteSSHInvocation(t.Context(), identity.SSHRouteOptions{
			Args:          []string{"git@github.com", "git-upload-pack 'unbound-upstream/app.git'"},
			Store:         store,
			ScopeProvider: identity.NewScopeProvider(store, gc, func() (string, error) { return cloneTarget, nil }),
			AuthConfig:    cfg.Authentication(),
			GitClient:     gc,
			Translator:    ghssh.NewTranslator(),
			Cwd:           func() (string, error) { return cloneTarget, nil },
			EnvLookup:     fetchEnv,
		})
		require.NoError(t, err)
		assert.True(t, fetchRes.Rewritten)
		assert.Equal(t, "github-repo", fetchRes.SSHHost)
	})

	t.Run("fork upstream with distinct owner binding uses upstream SSH alias instead of fork identity", func(t *testing.T) {
		cmds, err := runForkClone(t, unboundDir, "fork-org", "upstream-org")
		require.NoError(t, err)

		cloneCmd := findGitSubcmd(t, cmds, "clone")
		cloneRes, err := identity.RouteSSHInvocation(t.Context(), identity.SSHRouteOptions{
			Args:          []string{"git@github.com", "git-upload-pack 'fork-org/app.git'"},
			Store:         store,
			ScopeProvider: identity.NewScopeProvider(store, gc, func() (string, error) { return unboundDir, nil }),
			AuthConfig:    cfg.Authentication(),
			GitClient:     gc,
			Translator:    ghssh.NewTranslator(),
			Cwd:           func() (string, error) { return unboundDir, nil },
			EnvLookup:     envSliceLookup(cloneCmd.env),
		})
		require.NoError(t, err)
		assert.Equal(t, "github-fork", cloneRes.SSHHost)

		fetchCmd := findGitSubcmd(t, cmds, "fetch")
		fetchEnv := envSliceLookup(fetchCmd.env)
		hintVal, _ := fetchEnv(identity.EnvIdentitySSHIdentity)
		assert.Empty(t, hintVal, "upstream binding must not be overridden by fork identity hint")

		fetchRes, err := identity.RouteSSHInvocation(t.Context(), identity.SSHRouteOptions{
			Args:          []string{"git@github.com", "git-upload-pack 'upstream-org/app.git'"},
			Store:         store,
			ScopeProvider: identity.NewScopeProvider(store, gc, func() (string, error) { return cloneTarget, nil }),
			AuthConfig:    cfg.Authentication(),
			GitClient:     gc,
			Translator:    ghssh.NewTranslator(),
			Cwd:           func() (string, error) { return cloneTarget, nil },
			EnvLookup:     fetchEnv,
		})
		require.NoError(t, err)
		assert.Equal(t, "github-upstream", fetchRes.SSHHost)
	})

	t.Run("fork upstream with HTTPS-only owner binding fails closed instead of using fork SSH identity", func(t *testing.T) {
		cmds, err := runForkClone(t, unboundDir, "fork-org", "upstream-https-org")
		require.ErrorContains(t, err, `identity "upstream-https" has no SSH host alias`)
		for _, c := range cmds {
			for _, a := range c.args {
				assert.NotEqual(t, "fetch", a, "upstream git fetch must not execute when upstream binding lacks --ssh-host")
			}
		}
	})
}
