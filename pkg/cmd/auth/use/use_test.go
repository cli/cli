package use

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/cli/cli/v2/git"
	"github.com/cli/cli/v2/internal/authresolve"
	"github.com/cli/cli/v2/internal/config"
	"github.com/cli/cli/v2/internal/gh"
	idstore "github.com/cli/cli/v2/internal/identity"
	"github.com/cli/cli/v2/internal/prompter"
	"github.com/cli/cli/v2/pkg/cmdutil"
	"github.com/cli/cli/v2/pkg/iostreams"
	"github.com/google/shlex"
	"github.com/spf13/pflag"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type noopSSHTranslator struct{}

func (noopSSHTranslator) Translate(u *url.URL) *url.URL { return u }

func TestNewCmdUse(t *testing.T) {
	tests := []struct {
		name           string
		input          string
		wantTarget     string
		wantDir        string
		wantOwner      string
		wantHost       string
		wantUnset      bool
		wantView       bool
		wantList       bool
		wantExplain    bool
		wantOverride   bool
		wantJSONFields []string
		wantErrMsg     string
		wantNotErrMsg  []string
	}{
		{
			name:       "no args and no mode flag fails",
			input:      "",
			wantErrMsg: "specify an identity or account name, or one of `--unset`, `--view`, `--list`, or `--explain`",
		},
		{
			name:       "too many positional args fails",
			input:      "work extra",
			wantErrMsg: "too many arguments",
		},
		{
			name:       "explicit empty hostname fails",
			input:      "work --hostname=",
			wantErrMsg: "`--hostname` cannot be empty",
		},
		{
			name:       "whitespace hostname fails",
			input:      `work --hostname "   "`,
			wantErrMsg: "`--hostname` cannot be empty",
		},
		{
			name:       "explain with explicit empty hostname fails",
			input:      `--explain --hostname=""`,
			wantErrMsg: "`--hostname` cannot be empty",
		},
		{
			name:       "explain with whitespace hostname fails",
			input:      `--explain --hostname "   "`,
			wantErrMsg: "`--hostname` cannot be empty",
		},
		{
			name:       "explicit empty directory fails",
			input:      "work --directory=",
			wantErrMsg: "`--directory` cannot be empty",
		},
		{
			name:       "whitespace directory fails",
			input:      `work --directory "  "`,
			wantErrMsg: "`--directory` cannot be empty",
		},
		{
			name:       "target with --unset fails",
			input:      "work --unset",
			wantErrMsg: "specify only one of `<identity-or-account>`, `--unset`, `--view`, `--list`, or `--explain`",
		},
		{
			name:       "target with --view fails",
			input:      "work --view",
			wantErrMsg: "specify only one of `<identity-or-account>`, `--unset`, `--view`, `--list`, or `--explain`",
		},
		{
			name:       "target with --explain fails",
			input:      "work --explain",
			wantErrMsg: "specify only one of `<identity-or-account>`, `--unset`, `--view`, `--list`, or `--explain`",
		},
		{
			name:       "--view with --list fails",
			input:      "--view --list",
			wantErrMsg: "specify only one of `<identity-or-account>`, `--unset`, `--view`, `--list`, or `--explain`",
		},
		{
			name:       "--explain with --unset fails",
			input:      "--explain --unset",
			wantErrMsg: "specify only one of `<identity-or-account>`, `--unset`, `--view`, `--list`, or `--explain`",
		},
		{
			name:       "--explain with --view fails",
			input:      "--explain --view",
			wantErrMsg: "specify only one of `<identity-or-account>`, `--unset`, `--view`, `--list`, or `--explain`",
		},
		{
			name:       "--explain with --list fails",
			input:      "--explain --list",
			wantErrMsg: "specify only one of `<identity-or-account>`, `--unset`, `--view`, `--list`, or `--explain`",
		},
		{
			name:       "--override-git-credential-helper with --unset fails",
			input:      "--unset --override-git-credential-helper",
			wantErrMsg: "`--override-git-credential-helper` cannot be used with `--unset`, `--view`, `--list`, or `--explain`",
		},
		{
			name:       "--override-git-credential-helper with --view fails",
			input:      "--view --override-git-credential-helper",
			wantErrMsg: "`--override-git-credential-helper` cannot be used with `--unset`, `--view`, `--list`, or `--explain`",
		},
		{
			name:       "--override-git-credential-helper with --explain fails",
			input:      "--explain --override-git-credential-helper",
			wantErrMsg: "`--override-git-credential-helper` cannot be used with `--unset`, `--view`, `--list`, or `--explain`",
		},
		{
			name:       "--directory with --view fails",
			input:      "--view --directory /tmp/work",
			wantErrMsg: "`--directory` cannot be used with `--view`, `--list`, or `--explain`",
		},
		{
			name:       "--directory with --list fails",
			input:      "--list --directory /tmp/work",
			wantErrMsg: "`--directory` cannot be used with `--view`, `--list`, or `--explain`",
		},
		{
			name:       "--directory with --explain fails",
			input:      "--explain --directory /tmp/work",
			wantErrMsg: "`--directory` cannot be used with `--view`, `--list`, or `--explain`",
		},
		{
			name:       "--json with bind target fails",
			input:      "work --json identity",
			wantErrMsg: "`--json` can only be used with `--view`, `--list`, or `--explain`",
		},
		{
			name:       "--json with missing argument and bind target fails with mode error",
			input:      "work --json",
			wantErrMsg: "`--json` can only be used with `--view`, `--list`, or `--explain`",
		},
		{
			name:       "--json with bogus field and bind target fails with mode error",
			input:      "work --json bogus",
			wantErrMsg: "`--json` can only be used with `--view`, `--list`, or `--explain`",
		},
		{
			name:       "--json with --unset fails",
			input:      "--unset --json identity",
			wantErrMsg: "`--json` can only be used with `--view`, `--list`, or `--explain`",
		},
		{
			name:       "--json with missing argument and --unset fails with mode error",
			input:      "--unset --json",
			wantErrMsg: "`--json` can only be used with `--view`, `--list`, or `--explain`",
		},
		{
			name:       "--json with bogus field and --unset fails with mode error",
			input:      "--unset --json bogus",
			wantErrMsg: "`--json` can only be used with `--view`, `--list`, or `--explain`",
		},
		{
			name:       "--jq without --json fails",
			input:      "--list --jq '.[].identity'",
			wantErrMsg: "cannot use `--jq` without specifying `--json`",
		},
		{
			name:          "unknown --json field with --list lists only binding fields",
			input:         "--list --json bogus",
			wantErrMsg:    `Unknown JSON field: "bogus"`,
			wantNotErrMsg: []string{"precedence", "effective", "warnings"},
		},
		{
			name:          "unknown --json field with --explain lists only explain fields",
			input:         "--explain --json bogus",
			wantErrMsg:    `Unknown JSON field: "bogus"`,
			wantNotErrMsg: []string{"loggedIn", "identity", "account"},
		},
		{
			name:          "binding-only --json field rejected with --explain",
			input:         "--explain --json loggedIn",
			wantErrMsg:    `Unknown JSON field: "loggedIn"`,
			wantNotErrMsg: []string{"account", "identity", "kind"},
		},
		{
			name:          "explain-only --json field rejected with --view",
			input:         "--view --json precedence",
			wantErrMsg:    `Unknown JSON field: "precedence"`,
			wantNotErrMsg: []string{"effective", "git", "warnings"},
		},
		{
			name:          "explain-only --json field rejected with --list",
			input:         "--list --json effective",
			wantErrMsg:    `Unknown JSON field: "effective"`,
			wantNotErrMsg: []string{"precedence", "git", "warnings"},
		},
		{
			name:         "bind repo with target, hostname, and override flag",
			input:        "work -h enterprise.internal --override-git-credential-helper",
			wantTarget:   "work",
			wantHost:     "enterprise.internal",
			wantOverride: true,
		},
		{
			name:       "bind directory",
			input:      "work --directory /tmp/work",
			wantTarget: "work",
			wantDir:    "/tmp/work",
		},
		{
			name:      "unset directory with host",
			input:     "--unset --directory /tmp/work --hostname github.com",
			wantDir:   "/tmp/work",
			wantHost:  "github.com",
			wantUnset: true,
		},
		{
			name:           "view with json fields",
			input:          "--view --hostname github.com --json identity,host,account,kind,path,loggedIn",
			wantHost:       "github.com",
			wantView:       true,
			wantJSONFields: []string{"identity", "host", "account", "kind", "path", "loggedIn"},
		},
		{
			name:           "list with json fields",
			input:          "--list --json identity,account",
			wantList:       true,
			wantJSONFields: []string{"identity", "account"},
		},
		{
			name:       "explicit empty owner fails",
			input:      "work --owner=",
			wantErrMsg: "`--owner` cannot be empty",
		},
		{
			name:       "whitespace owner fails",
			input:      `work --owner "  "`,
			wantErrMsg: "`--owner` cannot be empty",
		},
		{
			name:       "--directory and --owner are mutually exclusive",
			input:      "work --directory /tmp/work --owner acme",
			wantErrMsg: "specify only one of `--directory` or `--owner`",
		},
		{
			name:       "--owner with --view fails",
			input:      "--view --owner acme",
			wantErrMsg: "`--owner` cannot be used with `--view` or `--list`",
		},
		{
			name:       "--owner with --list fails",
			input:      "--list --owner acme",
			wantErrMsg: "`--owner` cannot be used with `--view` or `--list`",
		},
		{
			name:         "bind with --owner and --override-git-credential-helper",
			input:        "work --owner acme --hostname enterprise.internal --override-git-credential-helper",
			wantTarget:   "work",
			wantOwner:    "acme",
			wantHost:     "enterprise.internal",
			wantOverride: true,
		},
		{
			name:      "unset with --owner",
			input:     "--unset --owner acme",
			wantOwner: "acme",
			wantUnset: true,
		},
		{
			name:           "explain with --owner and json fields",
			input:          "--explain --owner acme --json host,effective,precedence",
			wantOwner:      "acme",
			wantExplain:    true,
			wantJSONFields: []string{"host", "effective", "precedence"},
		},
		{
			name:           "explain with hostname and json fields",
			input:          "--explain --hostname enterprise.internal --json host,cwd,scope,effective,precedence,git,warnings",
			wantHost:       "enterprise.internal",
			wantExplain:    true,
			wantJSONFields: []string{"host", "cwd", "scope", "effective", "precedence", "git", "warnings"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ios, _, _, _ := iostreams.Test()
			var gotOpts *UseOptions
			cmd := NewCmdUse(&cmdutil.Factory{IOStreams: ios}, func(opts *UseOptions) error {
				gotOpts = opts
				return nil
			})
			cmd.Flags().BoolP("help", "x", false, "")

			argv, err := shlex.Split(tt.input)
			require.NoError(t, err)
			cmd.SetArgs(argv)
			cmd.SetIn(&bytes.Buffer{})
			cmd.SetOut(&bytes.Buffer{})
			cmd.SetErr(&bytes.Buffer{})

			_, err = cmd.ExecuteC()
			if tt.wantErrMsg != "" {
				require.ErrorContains(t, err, tt.wantErrMsg)
				for _, unwanted := range tt.wantNotErrMsg {
					assert.NotContains(t, err.Error(), unwanted)
				}
				return
			}
			require.NoError(t, err)
			require.NotNil(t, gotOpts)
			assert.Equal(t, tt.wantTarget, gotOpts.Target)
			assert.Equal(t, tt.wantDir, gotOpts.Directory)
			assert.Equal(t, tt.wantOwner, gotOpts.Owner)
			assert.Equal(t, tt.wantHost, gotOpts.Hostname)
			assert.Equal(t, tt.wantUnset, gotOpts.Unset)
			assert.Equal(t, tt.wantView, gotOpts.View)
			assert.Equal(t, tt.wantList, gotOpts.List)
			assert.Equal(t, tt.wantExplain, gotOpts.Explain)
			assert.Equal(t, tt.wantOverride, gotOpts.OverrideGitCredentialHelper)
			if len(tt.wantJSONFields) > 0 {
				require.NotNil(t, gotOpts.Exporter)
				assert.Equal(t, tt.wantJSONFields, gotOpts.Exporter.Fields())
			} else {
				assert.Nil(t, gotOpts.Exporter)
			}
		})
	}

	t.Run("boolean flag usage strings have no backtick placeholder names", func(t *testing.T) {
		ios, _, _, _ := iostreams.Test()
		cmd := NewCmdUse(&cmdutil.Factory{IOStreams: ios}, nil)
		cmd.Flags().VisitAll(func(f *pflag.Flag) {
			if f.Value.Type() != "bool" {
				return
			}
			name, _ := pflag.UnquoteUsage(f)
			assert.Empty(t, name, "boolean flag --%s usage must not contain backticked placeholder", f.Name)
		})
	})

	t.Run("shell completion for --json returns only active mode fields", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			args    []string
			want    []string
			notWant []string
		}{
			{
				name:    "explain mode",
				args:    []string{"__complete", "--explain", "--json", ""},
				want:    []string{"cwd", "effective", "git", "host", "precedence", "scope", "warnings"},
				notWant: []string{"loggedIn", "identity", "account", "kind", "path"},
			},
			{
				name:    "view mode",
				args:    []string{"__complete", "--view", "--json", ""},
				want:    []string{"account", "host", "identity", "kind", "loggedIn", "path"},
				notWant: []string{"precedence", "effective", "warnings", "cwd", "git", "scope"},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				ios, _, _, _ := iostreams.Test()
				cmd := NewCmdUse(&cmdutil.Factory{IOStreams: ios}, nil)
				cmd.Flags().BoolP("help", "x", false, "")
				var out bytes.Buffer
				cmd.SetOut(&out)
				cmd.SetErr(&bytes.Buffer{})
				cmd.SetArgs(tc.args)
				require.NoError(t, cmd.Execute())
				got := out.String()
				for _, w := range tc.want {
					assert.Contains(t, got, w+"\n")
				}
				for _, nw := range tc.notWant {
					assert.NotContains(t, got, nw+"\n")
				}
			})
		}
	})
}

type useTestEnv struct {
	store        *idstore.Store
	gc           *git.Client
	gitPath      string
	globalGitCfg string
	repoDir      string
	workDir      string
	cfgDir       string
	confirmCalls int
}

func newUseTestEnv(t *testing.T, globalConfigContent string) *useTestEnv {
	t.Helper()
	git.IsolateConfig(t)
	for _, k := range []string{"GH_TOKEN", "GITHUB_TOKEN", "GH_ENTERPRISE_TOKEN", "GITHUB_ENTERPRISE_TOKEN", "GH_ACCOUNT"} {
		t.Setenv(k, "")
	}
	tmp := t.TempDir()
	cfgDir := filepath.Join(tmp, "gh-config")
	globalGitCfg := filepath.Join(tmp, "global.gitconfig")
	if globalConfigContent != "" {
		require.NoError(t, os.WriteFile(globalGitCfg, []byte(globalConfigContent), 0o600))
	}
	t.Setenv("GIT_CONFIG_GLOBAL", globalGitCfg)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")

	gitPath, err := exec.LookPath("git")
	require.NoError(t, err)
	gc := &git.Client{GitPath: gitPath, GhPath: "/usr/local/bin/gh"}

	repoDir := filepath.Join(tmp, "repo")
	require.NoError(t, os.MkdirAll(repoDir, 0o755))
	runGitCmd(t, gitPath, repoDir, "init", "-q")
	runGitCmd(t, gitPath, repoDir, "-c", "user.name=test", "-c", "user.email=test@example.com", "commit", "-q", "--allow-empty", "-m", "init")

	workDir := filepath.Join(tmp, "work-dir")
	require.NoError(t, os.MkdirAll(workDir, 0o755))

	store := idstore.NewStore(idstore.StoreOptions{
		ConfigDir:       cfgDir,
		GhPath:          "/usr/local/bin/gh",
		GitClient:       gc,
		GlobalGitConfig: globalGitCfg,
	})
	return &useTestEnv{
		store:        store,
		gc:           gc,
		gitPath:      gitPath,
		globalGitCfg: globalGitCfg,
		repoDir:      repoDir,
		workDir:      workDir,
		cfgDir:       cfgDir,
	}
}

func useConfigSnapshot(t *testing.T, env *useTestEnv) map[string]string {
	t.Helper()
	snapshot := map[string]string{}
	for _, root := range []string{env.cfgDir, env.globalGitCfg, filepath.Join(env.repoDir, ".git"), env.workDir} {
		err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
			if errors.Is(err, os.ErrNotExist) && path == root {
				return nil
			}
			if err != nil {
				return err
			}
			value := info.Mode().String()
			if !info.IsDir() {
				content, err := os.ReadFile(path)
				if err != nil {
					return err
				}
				value += "\x00" + string(content)
			}
			snapshot[path] = value
			return nil
		})
		require.NoError(t, err)
	}
	return snapshot
}

func runGitCmd(t *testing.T, gitPath, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command(gitPath, args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "git %v failed: %s", args, string(out))
}

func addUseChildRepo(t *testing.T, env *useTestEnv, name, remote string) string {
	t.Helper()
	dir := filepath.Join(env.workDir, name)
	require.NoError(t, os.MkdirAll(dir, 0o755))
	runGitCmd(t, env.gitPath, dir, "init", "-q")
	if remote != "" {
		runGitCmd(t, env.gitPath, dir, "remote", "add", "origin", remote)
	}
	return dir
}

func addUseBindingPair(t *testing.T, env *useTestEnv) {
	t.Helper()
	_, err := env.store.CreateIdentity(t.Context(), idstore.Identity{Name: "work", Host: "github.com", Account: "bob"})
	require.NoError(t, err)
	scope, err := idstore.ResolveRepoScope(t.Context(), env.gc, env.repoDir)
	require.NoError(t, err)
	require.NoError(t, env.store.SetBinding(t.Context(), idstore.Binding{
		Identity: "work", Host: "github.com", Kind: idstore.ScopeRepository, Path: scope.CommonDir,
	}))
	require.NoError(t, env.store.SetBinding(t.Context(), idstore.Binding{
		Identity: "work", Host: "github.com", Kind: idstore.ScopeDirectory, Path: env.workDir,
	}))
}

type testAcct struct {
	host   string
	user   string
	active bool
}

func newTestCfg(t *testing.T, accts ...testAcct) gh.Config {
	t.Helper()
	cfg, _ := config.NewIsolatedTestConfig(t, "")
	activeByHost := map[string]string{}
	for _, a := range accts {
		_, err := cfg.Authentication().Login(a.host, a.user, "gho_tok_"+a.user, "https", false)
		require.NoError(t, err)
		if a.active {
			activeByHost[a.host] = a.user
		}
	}
	for host, user := range activeByHost {
		require.NoError(t, cfg.Authentication().SwitchUser(host, user))
	}
	return cfg
}

func TestUseRun(t *testing.T) {
	tests := []struct {
		name                string
		tty                 bool
		globalGitCfg        string
		accounts            []testAcct
		setup               func(t *testing.T, env *useTestEnv, cfg gh.Config) (args []string, cwd string)
		prompterStubs       func(t *testing.T, env *useTestEnv, pm *prompter.PrompterMock)
		wantErrIs           error
		wantErrMsg          string
		wantNotErrMsg       []string
		wantNoWrites        bool
		wantErrContains     []string
		wantGlobalUnchanged bool
		wantStdout          string
		wantStderr          []string
		wantNotStderr       []string
		assertAfter         func(t *testing.T, env *useTestEnv, stdout, stderr string)
	}{
		{
			name: "binds existing saved identity to current repo when gh is only helper",
			accounts: []testAcct{
				{host: "github.com", user: "bob", active: true},
			},
			setup: func(t *testing.T, env *useTestEnv, _ gh.Config) ([]string, string) {
				runGitCmd(t, env.gitPath, env.repoDir, "remote", "add", "origin", "https://github.com/octo/app.git")
				_, err := env.store.CreateIdentity(t.Context(), idstore.Identity{Name: "work", Host: "github.com", Account: "bob"})
				require.NoError(t, err)
				return []string{"work"}, env.repoDir
			},
			wantStderr: []string{"Bound repository", "identity work (github.com account bob)"},
			assertAfter: func(t *testing.T, env *useTestEnv, _, stderr string) {
				assert.NotContains(t, stderr, "Created identity")
				bindings, err := env.store.ListBindings()
				require.NoError(t, err)
				require.Len(t, bindings, 1)
				assert.Equal(t, "work", bindings[0].Identity)
				assert.Equal(t, idstore.ScopeRepository, bindings[0].Kind)
			},
		},
		{
			name: "hybrid auto-creates identity from logged-in account using repo remote host and prints view/edit/delete hints",
			accounts: []testAcct{
				{host: "github.com", user: "alice", active: true},
				{host: "Enterprise.Internal", user: "bob"},
			},
			setup: func(t *testing.T, env *useTestEnv, _ gh.Config) ([]string, string) {
				runGitCmd(t, env.gitPath, env.repoDir, "remote", "add", "origin", "https://enterprise.internal/corp/app.git")
				return []string{"BoB"}, env.repoDir
			},
			wantStderr: []string{
				"Created identity bob for enterprise.internal account bob",
				"gh auth identity view bob",
				"gh auth identity edit bob",
				"gh auth identity delete bob",
				"Bound repository",
			},
			assertAfter: func(t *testing.T, env *useTestEnv, _, _ string) {
				id, err := env.store.GetIdentity("bob")
				require.NoError(t, err)
				assert.Equal(t, idstore.Identity{Name: "bob", Host: "enterprise.internal", Account: "bob"}, id)
				bindings, err := env.store.ListBindings()
				require.NoError(t, err)
				require.Len(t, bindings, 1)
				assert.Equal(t, "bob", bindings[0].Identity)
			},
		},
		{
			name: "hybrid maps gist.github.com clone remote to github.com",
			accounts: []testAcct{
				{host: "github.com", user: "bob", active: true},
			},
			setup: func(t *testing.T, env *useTestEnv, _ gh.Config) ([]string, string) {
				runGitCmd(t, env.gitPath, env.repoDir, "remote", "add", "origin", "https://gist.github.com/octo/abc123.git")
				return []string{"bob"}, env.repoDir
			},
			wantStderr: []string{"Created identity bob for github.com account bob", "Bound repository"},
			assertAfter: func(t *testing.T, env *useTestEnv, _, _ string) {
				id, err := env.store.GetIdentity("bob")
				require.NoError(t, err)
				assert.Equal(t, "github.com", id.Host)
			},
		},
		{
			name: "hybrid maps GHE.com gist.<tenant>.ghe.com clone remote to <tenant>.ghe.com",
			accounts: []testAcct{
				{host: "acme.ghe.com", user: "bob", active: true},
			},
			setup: func(t *testing.T, env *useTestEnv, _ gh.Config) ([]string, string) {
				runGitCmd(t, env.gitPath, env.repoDir, "remote", "add", "origin", "https://gist.acme.ghe.com/octo/abc123.git")
				return []string{"bob"}, env.repoDir
			},
			wantStderr: []string{"Created identity bob for acme.ghe.com account bob", "Bound repository"},
			assertAfter: func(t *testing.T, env *useTestEnv, _, _ string) {
				id, err := env.store.GetIdentity("bob")
				require.NoError(t, err)
				assert.Equal(t, "acme.ghe.com", id.Host)
			},
		},
		{
			name: "list surfaces IdentityErrs instead of showing empty account as logged out",
			accounts: []testAcct{
				{host: "github.com", user: "bob", active: true},
			},
			setup: func(t *testing.T, env *useTestEnv, _ gh.Config) ([]string, string) {
				_, err := env.store.CreateIdentityAndBind(context.Background(),
					idstore.Identity{Name: "work", Host: "github.com", Account: "bob"},
					idstore.Binding{Kind: idstore.ScopeDirectory, Path: env.workDir},
				)
				require.NoError(t, err)
				require.NoError(t, os.WriteFile(env.store.IdentityPath("work"), []byte("[broken\n"), 0o600))
				return []string{"--list"}, env.workDir
			},
			wantErrMsg: `loading bound identity "work"`,
		},
		{
			name: "binding repo under attributed ancestor directory warns on nested Git attribution inheritance",
			accounts: []testAcct{
				{host: "github.com", user: "alice", active: true},
				{host: "github.com", user: "bob"},
			},
			setup: func(t *testing.T, env *useTestEnv, _ gh.Config) ([]string, string) {
				_, err := env.store.CreateIdentity(t.Context(), idstore.Identity{
					Name:     "parent",
					Host:     "github.com",
					Account:  "alice",
					GitName:  "Parent Author",
					GitEmail: "parent@corp.example",
				})
				require.NoError(t, err)
				require.NoError(t, env.store.SetBinding(t.Context(), idstore.Binding{
					Identity: "parent",
					Host:     "github.com",
					Kind:     idstore.ScopeDirectory,
					Path:     filepath.Dir(env.repoDir),
				}))
				_, err = env.store.CreateIdentity(t.Context(), idstore.Identity{
					Name:    "child",
					Host:    "github.com",
					Account: "bob",
				})
				require.NoError(t, err)
				return []string{"child"}, env.repoDir
			},
			wantStderr: []string{
				"Bound repository",
				`Nested Git attribution:`,
				`will inherit user.name "Parent Author"`,
				`will inherit user.email "parent@corp.example"`,
			},
		},
		{
			name: "binding repo with conflicting cross-host Git attribution fails cleanly",
			accounts: []testAcct{
				{host: "github.com", user: "alice", active: true},
				{host: "enterprise.internal", user: "bob"},
			},
			setup: func(t *testing.T, env *useTestEnv, _ gh.Config) ([]string, string) {
				_, err := env.store.CreateIdentity(t.Context(), idstore.Identity{
					Name:     "gh-id",
					Host:     "github.com",
					Account:  "alice",
					GitEmail: "alice@public.example",
				})
				require.NoError(t, err)
				repoScope, err := idstore.ResolveRepoScope(t.Context(), env.gc, env.repoDir)
				require.NoError(t, err)
				require.NoError(t, env.store.SetBinding(t.Context(), idstore.Binding{
					Identity: "gh-id",
					Host:     "github.com",
					Kind:     idstore.ScopeRepository,
					Path:     repoScope.CommonDir,
				}))
				_, err = env.store.CreateIdentity(t.Context(), idstore.Identity{
					Name:     "ghe-id",
					Host:     "enterprise.internal",
					Account:  "bob",
					GitEmail: "bob@corp.example",
				})
				require.NoError(t, err)
				return []string{"ghe-id"}, env.repoDir
			},
			wantErrMsg: "conflicting Git user.email",
		},
		{
			name: "hybrid maps default :443 HTTPS remote port to bare host",
			accounts: []testAcct{
				{host: "corp.example", user: "bob", active: true},
			},
			setup: func(t *testing.T, env *useTestEnv, _ gh.Config) ([]string, string) {
				runGitCmd(t, env.gitPath, env.repoDir, "remote", "add", "origin", "https://corp.example:443/org/app.git")
				return []string{"bob"}, env.repoDir
			},
			wantStderr: []string{"Created identity bob for corp.example account bob", "Bound repository"},
		},
		{
			name: "hybrid rejects non-443 HTTPS remote port instead of collapsing to bare host",
			accounts: []testAcct{
				{host: "corp.example", user: "bob", active: true},
			},
			setup: func(t *testing.T, env *useTestEnv, _ gh.Config) ([]string, string) {
				runGitCmd(t, env.gitPath, env.repoDir, "remote", "add", "origin", "https://corp.example:8443/org/app.git")
				return []string{"bob"}, env.repoDir
			},
			wantErrMsg: `invalid remote hostname "corp.example:8443"`,
		},
		{
			name: "hybrid does not map arbitrary GHES gist subdomain to parent host",
			accounts: []testAcct{
				{host: "corp.example", user: "bob", active: true},
			},
			setup: func(t *testing.T, env *useTestEnv, _ gh.Config) ([]string, string) {
				runGitCmd(t, env.gitPath, env.repoDir, "remote", "add", "origin", "https://gist.corp.example/org/app.git")
				return []string{"bob"}, env.repoDir
			},
			wantErrMsg: `"bob" is neither a saved identity nor a logged-in account on gist.corp.example`,
		},
		{
			name: "hybrid refuses unknown target with typo-catching error and writes nothing",
			accounts: []testAcct{
				{host: "github.com", user: "alice", active: true},
			},
			setup: func(t *testing.T, env *useTestEnv, _ gh.Config) ([]string, string) {
				runGitCmd(t, env.gitPath, env.repoDir, "remote", "add", "origin", "https://github.com/octo/app.git")
				return []string{"alcie"}, env.repoDir
			},
			wantErrMsg: `"alcie" is neither a saved identity nor a logged-in account on github.com; run ` + "`gh auth status`" + ` or ` + "`gh auth identity list`",
			assertAfter: func(t *testing.T, env *useTestEnv, _, _ string) {
				ids, err := env.store.ListIdentities()
				require.NoError(t, err)
				assert.Empty(t, ids)
			},
		},
		{
			name: "hybrid errors when repo has remotes on multiple hosts and --hostname omitted",
			accounts: []testAcct{
				{host: "github.com", user: "bob", active: true},
				{host: "enterprise.internal", user: "bob"},
			},
			setup: func(t *testing.T, env *useTestEnv, _ gh.Config) ([]string, string) {
				runGitCmd(t, env.gitPath, env.repoDir, "remote", "add", "origin", "https://github.com/octo/app.git")
				runGitCmd(t, env.gitPath, env.repoDir, "remote", "add", "corp", "https://enterprise.internal/corp/app.git")
				return []string{"bob"}, env.repoDir
			},
			wantErrMsg: "repository has remotes on multiple hosts (enterprise.internal, github.com); specify `--hostname`",
		},
		{
			name: "saved identity referencing logged-out account fails cleanly",
			setup: func(t *testing.T, env *useTestEnv, _ gh.Config) ([]string, string) {
				_, err := env.store.CreateIdentity(t.Context(), idstore.Identity{Name: "work", Host: "github.com", Account: "bob"})
				require.NoError(t, err)
				return []string{"work"}, env.repoDir
			},
			wantErrMsg: `identity "work" references github.com account "bob", which is not logged in`,
		},
		{
			name: "saved identity with mismatched --hostname fails cleanly",
			accounts: []testAcct{
				{host: "github.com", user: "bob", active: true},
			},
			setup: func(t *testing.T, env *useTestEnv, _ gh.Config) ([]string, string) {
				_, err := env.store.CreateIdentity(t.Context(), idstore.Identity{Name: "work", Host: "github.com", Account: "bob"})
				require.NoError(t, err)
				return []string{"work", "--hostname", "enterprise.internal"}, env.repoDir
			},
			wantErrMsg: `identity "work" is for host github.com, not enterprise.internal`,
		},
		{
			name: "HTTPS fetch username mismatch refuses before identity creation and redacts userinfo",
			accounts: []testAcct{
				{host: "github.com", user: "bob", active: true},
			},
			setup: func(t *testing.T, env *useTestEnv, _ gh.Config) ([]string, string) {
				runGitCmd(t, env.gitPath, env.repoDir, "remote", "add", "origin", "https://REMOTE_USER_MARKER:REMOTE_PASSWORD_MARKER@github.com/octo/app.git")
				return []string{"bob"}, env.repoDir
			},
			wantErrMsg:    "HTTPS remote usernames differ from account bob",
			wantNotErrMsg: []string{"REMOTE_USER_MARKER", "REMOTE_PASSWORD_MARKER"},
			wantNoWrites:  true,
			assertAfter: func(t *testing.T, env *useTestEnv, _, _ string) {
				ids, err := env.store.ListIdentities()
				require.NoError(t, err)
				assert.Empty(t, ids)
				bindings, err := env.store.ListBindings()
				require.NoError(t, err)
				assert.Empty(t, bindings)
			},
		},
		{
			name: "saved identity rejects a distinct second HTTPS push URL without writes",
			accounts: []testAcct{
				{host: "github.com", user: "bob", active: true},
			},
			setup: func(t *testing.T, env *useTestEnv, _ gh.Config) ([]string, string) {
				_, err := env.store.CreateIdentity(t.Context(), idstore.Identity{Name: "work", Host: "github.com", Account: "bob"})
				require.NoError(t, err)
				runGitCmd(t, env.gitPath, env.repoDir, "remote", "add", "origin", "https://bob@github.com/octo/app.git")
				runGitCmd(t, env.gitPath, env.repoDir, "remote", "set-url", "--add", "--push", "origin", "https://BoB@github.com/octo/allowed.git")
				runGitCmd(t, env.gitPath, env.repoDir, "remote", "set-url", "--add", "--push", "origin", "https://PUSH_USER_MARKER:PUSH_PASSWORD_MARKER@github.com:443/octo/other.git")
				return []string{"work"}, env.repoDir
			},
			wantErrMsg:    "HTTPS remote usernames differ from account bob",
			wantNotErrMsg: []string{"PUSH_USER_MARKER", "PUSH_PASSWORD_MARKER", "allowed.git"},
			wantNoWrites:  true,
		},
		{
			name: "linked worktree HTTPS push username mismatch refuses before writes",
			accounts: []testAcct{
				{host: "github.com", user: "bob", active: true},
			},
			setup: func(t *testing.T, env *useTestEnv, _ gh.Config) ([]string, string) {
				runGitCmd(t, env.gitPath, env.repoDir, "remote", "add", "origin", "https://github.com/octo/app.git")
				wtDir := filepath.Join(t.TempDir(), "https-linked-wt")
				runGitCmd(t, env.gitPath, env.repoDir, "worktree", "add", "-q", "-b", "wt-https", wtDir)
				runGitCmd(t, env.gitPath, env.repoDir, "config", "extensions.worktreeConfig", "true")
				runGitCmd(t, env.gitPath, wtDir, "config", "--worktree", "remote.origin.pushurl", "https://alice@github.com/octo/other.git")
				return []string{"bob"}, env.repoDir
			},
			wantErrMsg:   "HTTPS remote usernames differ from account bob",
			wantNoWrites: true,
		},
		{
			name: "HTTPS username exceptions and unrelated hosts or ports permit binding",
			accounts: []testAcct{
				{host: "github.com", user: "bob", active: true},
			},
			setup: func(t *testing.T, env *useTestEnv, _ gh.Config) ([]string, string) {
				runGitCmd(t, env.gitPath, env.repoDir, "remote", "add", "origin", "https://BoB@GitHub.com:443/octo/app.git")
				for _, url := range []string{
					"https://github.com/octo/without-user.git",
					"https://X-ACCESS-TOKEN@github.com/octo/token.git",
					"https://BoB@gist.github.com/octo/gist.git",
					"https://alice@elsewhere.example/octo/app.git",
					"https://alice@github.com:8443/octo/app.git",
					"http://alice@github.com/octo/cleartext.git",
				} {
					runGitCmd(t, env.gitPath, env.repoDir, "remote", "set-url", "--add", "--push", "origin", url)
				}
				return []string{"bob", "--hostname", "github.com"}, env.repoDir
			},
			wantStderr: []string{"Created identity bob", "Bound repository"},
		},
		{
			name:         "earlier path-specific username does not block binding based on URL-match specificity",
			globalGitCfg: "[credential \"https://github.com/acme\"]\n\tusername = alice\n",
			accounts: []testAcct{
				{host: "github.com", user: "bob", active: true},
			},
			setup: func(t *testing.T, env *useTestEnv, _ gh.Config) ([]string, string) {
				runGitCmd(t, env.gitPath, env.repoDir, "remote", "add", "origin", "https://github.com/acme/app.git")
				return []string{"bob"}, env.repoDir
			},
			wantStderr: []string{"Created identity bob", "Bound repository"},
			assertAfter: func(t *testing.T, env *useTestEnv, _, _ string) {
				cmd := exec.Command(env.gitPath, "config", "--get-urlmatch", "credential.username", "https://github.com/acme/app.git")
				cmd.Dir = env.repoDir
				out, err := cmd.Output()
				require.NoError(t, err)
				assert.Equal(t, "alice\n", string(out))
				bindings, err := env.store.ListBindings()
				require.NoError(t, err)
				require.Len(t, bindings, 1)
				assert.Equal(t, "bob", bindings[0].Identity)
			},
		},
		{
			name: "SSH remote for target host is refused with zero writes and no auto-created identity",
			accounts: []testAcct{
				{host: "github.com", user: "bob", active: true},
			},
			setup: func(t *testing.T, env *useTestEnv, _ gh.Config) ([]string, string) {
				runGitCmd(t, env.gitPath, env.repoDir, "remote", "add", "origin", "git@github.com:octo/app.git")
				return []string{"bob"}, env.repoDir
			},
			wantErrMsg: "Core HTTPS bindings do not route SSH remotes; no configuration was modified",
			assertAfter: func(t *testing.T, env *useTestEnv, _, _ string) {
				ids, err := env.store.ListIdentities()
				require.NoError(t, err)
				assert.Empty(t, ids)
				bindings, err := env.store.ListBindings()
				require.NoError(t, err)
				assert.Empty(t, bindings)
			},
		},
		{
			name: "linked worktree SSH pushurl is refused when binding from main checkout",
			accounts: []testAcct{
				{host: "github.com", user: "bob", active: true},
			},
			setup: func(t *testing.T, env *useTestEnv, _ gh.Config) ([]string, string) {
				runGitCmd(t, env.gitPath, env.repoDir, "remote", "add", "origin", "https://github.com/octo/app.git")
				wtDir := filepath.Join(t.TempDir(), "linked-wt")
				runGitCmd(t, env.gitPath, env.repoDir, "worktree", "add", "-q", "-b", "wt-ssh", wtDir)
				runGitCmd(t, env.gitPath, env.repoDir, "config", "extensions.worktreeConfig", "true")
				runGitCmd(t, env.gitPath, wtDir, "config", "--worktree", "remote.origin.pushurl", "git@github.com:octo/app.git")
				return []string{"bob"}, env.repoDir
			},
			wantErrMsg: "Core HTTPS bindings do not route SSH remotes; no configuration was modified",
			assertAfter: func(t *testing.T, env *useTestEnv, _, _ string) {
				bindings, err := env.store.ListBindings()
				require.NoError(t, err)
				assert.Empty(t, bindings)
			},
		},
		{
			name:         "non-gh global credential helper fails non-interactively without --override-git-credential-helper and writes nothing",
			tty:          false,
			globalGitCfg: "[credential]\n\thelper = osxkeychain\n",
			accounts: []testAcct{
				{host: "github.com", user: "bob", active: true},
			},
			setup: func(t *testing.T, env *useTestEnv, _ gh.Config) ([]string, string) {
				runGitCmd(t, env.gitPath, env.repoDir, "remote", "add", "origin", "https://github.com/octo/app.git")
				return []string{"bob"}, env.repoDir
			},
			wantErrMsg: "re-run with `--override-git-credential-helper`",
			wantStderr: []string{"osxkeychain", "unbound repositories are not modified"},
			assertAfter: func(t *testing.T, env *useTestEnv, _, _ string) {
				ids, err := env.store.ListIdentities()
				require.NoError(t, err)
				assert.Empty(t, ids)
				bindings, err := env.store.ListBindings()
				require.NoError(t, err)
				assert.Empty(t, bindings)
			},
		},
		{
			name:         "redacts inline shell helper body, flag-prefixed helpers, store arguments, and credential URL userinfo",
			tty:          false,
			globalGitCfg: "[credential]\n\thelper = !f() { echo password=SUPER_SECRET_TOKEN; }; f\n\thelper = store --file=/private/secret-creds.txt\n\thelper = --flag=FLAG_SECRET\n[credential \"https://user:KEY_SECRET@github.com/org\"]\n\thelper = cache\n",
			accounts: []testAcct{
				{host: "github.com", user: "bob", active: true},
			},
			setup: func(t *testing.T, env *useTestEnv, _ gh.Config) ([]string, string) {
				runGitCmd(t, env.gitPath, env.repoDir, "remote", "add", "origin", "https://github.com/octo/app.git")
				return []string{"bob"}, env.repoDir
			},
			wantErrMsg:    "re-run with `--override-git-credential-helper`",
			wantStderr:    []string{"custom shell helper", "custom credential helper", "store", "credential.https://github.com/org.helper"},
			wantNotStderr: []string{"SUPER_SECRET_TOKEN", "secret-creds.txt", "FLAG_SECRET", "KEY_SECRET"},
		},
		{
			name:         "non-gh global credential helper prompts on TTY and writes nothing when declined",
			tty:          true,
			globalGitCfg: "[credential]\n\thelper = osxkeychain\n",
			accounts: []testAcct{
				{host: "github.com", user: "bob", active: true},
			},
			setup: func(t *testing.T, env *useTestEnv, _ gh.Config) ([]string, string) {
				runGitCmd(t, env.gitPath, env.repoDir, "remote", "add", "origin", "https://github.com/octo/app.git")
				return []string{"bob"}, env.repoDir
			},
			prompterStubs: func(t *testing.T, _ *useTestEnv, pm *prompter.PrompterMock) {
				pm.ConfirmFunc = func(prompt string, def bool) (bool, error) {
					assert.Contains(t, prompt, "Override existing Git credential helpers for github.com inside bound scopes?")
					assert.False(t, def)
					return false, nil
				}
			},
			wantErrIs:  cmdutil.CancelError,
			wantStderr: []string{"osxkeychain"},
			assertAfter: func(t *testing.T, env *useTestEnv, _, _ string) {
				ids, err := env.store.ListIdentities()
				require.NoError(t, err)
				assert.Empty(t, ids)
				bindings, err := env.store.ListBindings()
				require.NoError(t, err)
				assert.Empty(t, bindings)
			},
		},
		{
			name:         "non-gh global credential helper prompts on TTY and binds when accepted",
			tty:          true,
			globalGitCfg: "[credential]\n\thelper = osxkeychain\n",
			accounts: []testAcct{
				{host: "github.com", user: "bob", active: true},
			},
			setup: func(t *testing.T, env *useTestEnv, _ gh.Config) ([]string, string) {
				runGitCmd(t, env.gitPath, env.repoDir, "remote", "add", "origin", "https://github.com/octo/app.git")
				return []string{"bob"}, env.repoDir
			},
			prompterStubs: func(t *testing.T, _ *useTestEnv, pm *prompter.PrompterMock) {
				pm.ConfirmFunc = func(prompt string, def bool) (bool, error) {
					assert.Contains(t, prompt, "Override existing Git credential helpers for github.com inside bound scopes?")
					assert.False(t, def)
					return true, nil
				}
			},
			wantStderr: []string{"osxkeychain", "Created identity bob", "Bound repository"},
			assertAfter: func(t *testing.T, env *useTestEnv, _, _ string) {
				bindings, err := env.store.ListBindings()
				require.NoError(t, err)
				require.Len(t, bindings, 1)
			},
		},
		{
			name:         "existing identity replaced during consent prompt fails with ErrIdentityChanged",
			tty:          true,
			globalGitCfg: "[credential]\n\thelper = osxkeychain\n",
			accounts: []testAcct{
				{host: "github.com", user: "alice", active: true},
				{host: "github.com", user: "bob"},
			},
			setup: func(t *testing.T, env *useTestEnv, _ gh.Config) ([]string, string) {
				runGitCmd(t, env.gitPath, env.repoDir, "remote", "add", "origin", "https://github.com/octo/app.git")
				_, err := env.store.CreateIdentity(t.Context(), idstore.Identity{Name: "work", Host: "github.com", Account: "bob"})
				require.NoError(t, err)
				return []string{"work"}, env.repoDir
			},
			prompterStubs: func(t *testing.T, env *useTestEnv, pm *prompter.PrompterMock) {
				pm.ConfirmFunc = func(_ string, _ bool) (bool, error) {
					_, _, err := env.store.DeleteIdentity(t.Context(), "work")
					require.NoError(t, err)
					_, err = env.store.CreateIdentity(t.Context(), idstore.Identity{Name: "work", Host: "github.com", Account: "alice"})
					require.NoError(t, err)
					return true, nil
				}
			},
			wantErrIs: idstore.ErrIdentityChanged,
			assertAfter: func(t *testing.T, env *useTestEnv, _, _ string) {
				bindings, err := env.store.ListBindings()
				require.NoError(t, err)
				assert.Empty(t, bindings)
			},
		},
		{
			name:         "rebinding an already-bound repo with global helper does not re-prompt",
			tty:          false,
			globalGitCfg: "[credential]\n\thelper = osxkeychain\n",
			accounts: []testAcct{
				{host: "github.com", user: "alice", active: true},
				{host: "github.com", user: "bob"},
			},
			setup: func(t *testing.T, env *useTestEnv, _ gh.Config) ([]string, string) {
				runGitCmd(t, env.gitPath, env.repoDir, "remote", "add", "origin", "https://github.com/octo/app.git")
				_, err := env.store.CreateIdentity(t.Context(), idstore.Identity{Name: "work-a", Host: "github.com", Account: "alice"})
				require.NoError(t, err)
				_, err = env.store.CreateIdentity(t.Context(), idstore.Identity{Name: "work-b", Host: "github.com", Account: "bob"})
				require.NoError(t, err)
				repoScope, err := idstore.ResolveRepoScope(t.Context(), env.gc, env.repoDir)
				require.NoError(t, err)
				require.NoError(t, env.store.SetBinding(t.Context(), idstore.Binding{
					Identity: "work-a",
					Host:     "github.com",
					Kind:     idstore.ScopeRepository,
					Path:     repoScope.CommonDir,
				}))
				return []string{"work-b"}, env.repoDir
			},
			wantStderr:    []string{"Bound repository", "identity work-b"},
			wantNotStderr: []string{"osxkeychain"},
			assertAfter: func(t *testing.T, env *useTestEnv, _, _ string) {
				bindings, err := env.store.ListBindings()
				require.NoError(t, err)
				require.Len(t, bindings, 1)
				assert.Equal(t, "work-b", bindings[0].Identity)
			},
		},
		{
			name:         "case-insensitive identity name collision fails before prompting for helper consent",
			tty:          true,
			globalGitCfg: "[credential]\n\thelper = osxkeychain\n",
			accounts: []testAcct{
				{host: "github.com", user: "bob", active: true},
				{host: "enterprise.internal", user: "bob-corp"},
			},
			setup: func(t *testing.T, env *useTestEnv, _ gh.Config) ([]string, string) {
				runGitCmd(t, env.gitPath, env.repoDir, "remote", "add", "origin", "https://github.com/octo/app.git")
				_, err := env.store.CreateIdentity(t.Context(), idstore.Identity{Name: "Bob", Host: "enterprise.internal", Account: "bob-corp"})
				require.NoError(t, err)
				return []string{"bob"}, env.repoDir
			},
			wantErrMsg: `cannot automatically create identity "bob" for github.com account bob because identity "Bob" already exists for enterprise.internal account bob-corp`,
			assertAfter: func(t *testing.T, env *useTestEnv, _, _ string) {
				bindings, err := env.store.ListBindings()
				require.NoError(t, err)
				assert.Empty(t, bindings)
			},
		},
		{
			name: "directory inside existing git repository is rejected",
			accounts: []testAcct{
				{host: "github.com", user: "bob", active: true},
			},
			setup: func(t *testing.T, env *useTestEnv, _ gh.Config) ([]string, string) {
				return []string{"bob", "--directory", env.repoDir}, filepath.Dir(env.repoDir)
			},
			wantErrIs: idstore.ErrDirectoryInsideRepo,
		},
		{
			name:     "empty directory requires non-interactive helper consent before writes",
			accounts: []testAcct{{host: "github.com", user: "bob", active: true}},
			setup: func(t *testing.T, env *useTestEnv, _ gh.Config) ([]string, string) {
				return []string{"bob", "--directory", env.workDir}, filepath.Dir(env.workDir)
			},
			wantErrMsg:   "directory bindings require consent",
			wantStderr:   []string{"current and future child repositories"},
			wantNoWrites: true,
		},
		{
			name:         "directory asks once for current and future helper overrides",
			tty:          true,
			globalGitCfg: "[credential]\n\thelper = cache\n\thelper = store\n",
			accounts:     []testAcct{{host: "github.com", user: "bob", active: true}},
			setup: func(t *testing.T, env *useTestEnv, _ gh.Config) ([]string, string) {
				addUseChildRepo(t, env, "one", "")
				addUseChildRepo(t, env, "two", "")
				return []string{"bob", "--directory", env.workDir}, filepath.Dir(env.workDir)
			},
			prompterStubs: func(t *testing.T, env *useTestEnv, pm *prompter.PrompterMock) {
				pm.ConfirmFunc = func(prompt string, defaultValue bool) (bool, error) {
					env.confirmCalls++
					assert.Contains(t, prompt, "current and future child repositories")
					assert.False(t, defaultValue)
					return true, nil
				}
			},
			wantStderr: []string{"cache", "store", "Bound directory"},
			assertAfter: func(t *testing.T, env *useTestEnv, _, _ string) {
				assert.Equal(t, 1, env.confirmCalls)
			},
		},
		{
			name:     "declining empty-directory helper consent leaves all state unchanged",
			tty:      true,
			accounts: []testAcct{{host: "github.com", user: "bob", active: true}},
			setup: func(t *testing.T, env *useTestEnv, _ gh.Config) ([]string, string) {
				return []string{"bob", "--directory", env.workDir}, filepath.Dir(env.workDir)
			},
			prompterStubs: func(t *testing.T, env *useTestEnv, pm *prompter.PrompterMock) {
				pm.ConfirmFunc = func(prompt string, defaultValue bool) (bool, error) {
					env.confirmCalls++
					assert.Contains(t, prompt, "current and future child repositories")
					assert.False(t, defaultValue)
					return false, nil
				}
			},
			wantErrIs:    cmdutil.CancelError,
			wantNoWrites: true,
			assertAfter: func(t *testing.T, env *useTestEnv, _, _ string) {
				assert.Equal(t, 1, env.confirmCalls)
			},
		},
		{
			name:     "directory SSH checks name all inheriting repositories and redact URL userinfo",
			accounts: []testAcct{{host: "github.com", user: "bob", active: true}},
			setup: func(t *testing.T, env *useTestEnv, _ gh.Config) ([]string, string) {
				addUseChildRepo(t, env, "ssh-one", "ssh://SSH_USER_MARKER:SSH_PASSWORD_MARKER@github.com/octo/one.git")
				addUseChildRepo(t, env, "ssh-two", "git@github.com:octo/two.git")
				return []string{"bob", "--directory", env.workDir, "--override-git-credential-helper"}, filepath.Dir(env.workDir)
			},
			wantErrMsg:      "cannot bind directory",
			wantErrContains: []string{"ssh-one", "ssh-two", "SSH remote"},
			wantNotErrMsg:   []string{"SSH_USER_MARKER", "SSH_PASSWORD_MARKER"},
			wantNoWrites:    true,
		},
		{
			name:     "directory SSH checks include external worktrees of inheriting child repositories",
			accounts: []testAcct{{host: "github.com", user: "bob", active: true}},
			setup: func(t *testing.T, env *useTestEnv, _ gh.Config) ([]string, string) {
				child := addUseChildRepo(t, env, "child-main", "https://github.com/octo/app.git")
				runGitCmd(t, env.gitPath, child, "-c", "user.name=test", "-c", "user.email=test@example.com", "commit", "-q", "--allow-empty", "-m", "init")
				linked := filepath.Join(t.TempDir(), "ssh-linked-wt")
				runGitCmd(t, env.gitPath, child, "worktree", "add", "-q", "-b", "ssh-linked", linked)
				runGitCmd(t, env.gitPath, child, "config", "extensions.worktreeConfig", "true")
				runGitCmd(t, env.gitPath, linked, "config", "--worktree", "remote.origin.pushurl", "git@github.com:octo/push.git")
				return []string{"bob", "--directory", env.workDir, "--override-git-credential-helper"}, filepath.Dir(env.workDir)
			},
			wantErrMsg:      "cannot bind directory",
			wantErrContains: []string{"ssh-linked-wt", "octo/push.git"},
			wantNoWrites:    true,
		},
		{
			name:     "directory does not apply the repository HTTPS username rule or unrelated SSH host checks",
			accounts: []testAcct{{host: "github.com", user: "bob", active: true}},
			setup: func(t *testing.T, env *useTestEnv, _ gh.Config) ([]string, string) {
				child := addUseChildRepo(t, env, "https-child", "https://alice@github.com/octo/app.git")
				runGitCmd(t, env.gitPath, child, "remote", "add", "elsewhere", "git@elsewhere.example:octo/app.git")
				return []string{"bob", "--directory", env.workDir, "--override-git-credential-helper"}, filepath.Dir(env.workDir)
			},
			wantStderr: []string{"Created identity bob", "Bound directory"},
		},
		{
			name:     "routable identity permits inheriting directory SSH remotes",
			accounts: []testAcct{{host: "github.com", user: "bob", active: true}},
			setup: func(t *testing.T, env *useTestEnv, _ gh.Config) ([]string, string) {
				t.Setenv("GIT_SSH_COMMAND", "")
				t.Setenv("GIT_SSH", "")
				t.Setenv("GIT_SSH_VARIANT", "")
				_, err := env.store.CreateIdentity(t.Context(), idstore.Identity{
					Name: "routed", Host: "github.com", Account: "bob", SSHHost: "github-work",
				})
				require.NoError(t, err)
				addUseChildRepo(t, env, "routed-child", "git@github.com:octo/app.git")
				return []string{"routed", "--directory", env.workDir, "--override-git-credential-helper"}, filepath.Dir(env.workDir)
			},
			wantStderr: []string{"Bound directory", "identity routed"},
		},
		{
			name:     "routable directory identity still refuses an unsupported gist SSH host",
			accounts: []testAcct{{host: "github.com", user: "bob", active: true}},
			setup: func(t *testing.T, env *useTestEnv, _ gh.Config) ([]string, string) {
				_, err := env.store.CreateIdentity(t.Context(), idstore.Identity{
					Name: "routed", Host: "github.com", Account: "bob", SSHHost: "github-work",
				})
				require.NoError(t, err)
				addUseChildRepo(t, env, "gist-child", "git@gist.github.com:octo/app.git")
				return []string{"routed", "--directory", env.workDir, "--override-git-credential-helper"}, filepath.Dir(env.workDir)
			},
			wantErrMsg:      "cannot bind directory",
			wantErrContains: []string{"gist-child", "separate host not routed"},
			wantNoWrites:    true,
		},
		{
			name: "directory binding inspects child repos for gitdir includeIf helper and requires consent",
			tty:  false,
			accounts: []testAcct{
				{host: "github.com", user: "bob", active: true},
			},
			setup: func(t *testing.T, env *useTestEnv, _ gh.Config) ([]string, string) {
				childRepo := filepath.Join(env.workDir, "child-app")
				require.NoError(t, os.MkdirAll(childRepo, 0o755))
				runGitCmd(t, env.gitPath, childRepo, "init", "-q")

				incCfg := filepath.Join(filepath.Dir(env.globalGitCfg), "work-helper.gitconfig")
				require.NoError(t, os.WriteFile(incCfg, []byte("[credential]\n\thelper = osxkeychain\n"), 0o600))
				canonWork, err := idstore.CanonicalizeScopePath(env.workDir)
				require.NoError(t, err)
				canonInc, err := idstore.CanonicalizeFSPath(incCfg)
				require.NoError(t, err)
				globalContent := "[includeIf \"gitdir:" + canonWork + "/\"]\n\tpath = " + canonInc + "\n"
				require.NoError(t, os.WriteFile(env.globalGitCfg, []byte(globalContent), 0o600))

				return []string{"bob", "--directory", env.workDir}, filepath.Dir(env.workDir)
			},
			wantErrMsg: "re-run with `--override-git-credential-helper`",
			wantStderr: []string{"osxkeychain"},
		},
		{
			name: "directory binding skips stale .git gitfiles and external linked worktrees without failing",
			tty:  false,
			accounts: []testAcct{
				{host: "github.com", user: "bob", active: true},
			},
			setup: func(t *testing.T, env *useTestEnv, _ gh.Config) ([]string, string) {
				// Stale .git file pointing to a deleted repo.
				staleDir := filepath.Join(env.workDir, "stale-worktree")
				require.NoError(t, os.MkdirAll(staleDir, 0o755))
				require.NoError(t, os.WriteFile(filepath.Join(staleDir, ".git"), []byte("gitdir: /nonexistent/repo/.git/worktrees/stale\n"), 0o600))

				// External repo outside workDir with a conflicting local username,
				// whose linked worktree sits inside workDir.
				runGitCmd(t, env.gitPath, env.repoDir, "config", "--local", "credential.https://github.com.username", "external-other")
				extWT := filepath.Join(env.workDir, "external-wt")
				runGitCmd(t, env.gitPath, env.repoDir, "worktree", "add", "-q", "-b", "ext-wt", extWT)

				return []string{"bob", "--directory", env.workDir, "--override-git-credential-helper"}, filepath.Dir(env.workDir)
			},
			wantStderr: []string{"Created identity bob", "Bound directory"},
		},
		{
			name: "directory binding blocks when child repo has conflicting local credential setting",
			tty:  false,
			accounts: []testAcct{
				{host: "github.com", user: "bob", active: true},
			},
			setup: func(t *testing.T, env *useTestEnv, _ gh.Config) ([]string, string) {
				childRepo := filepath.Join(env.workDir, "child-app")
				require.NoError(t, os.MkdirAll(childRepo, 0o755))
				runGitCmd(t, env.gitPath, childRepo, "init", "-q")
				runGitCmd(t, env.gitPath, childRepo, "config", "--local", "credential.https://github.com.username", "wrong-user")
				return []string{"bob", "--directory", env.workDir, "--override-git-credential-helper"}, filepath.Dir(env.workDir)
			},
			wantErrIs:    cmdutil.SilentError,
			wantStderr:   []string{"conflicting Git credential settings take precedence", "wrong-user"},
			wantNoWrites: true,
		},
		{
			name: "directory binding inspects nested standalone repository inside child repo",
			tty:  false,
			accounts: []testAcct{
				{host: "github.com", user: "bob", active: true},
			},
			setup: func(t *testing.T, env *useTestEnv, _ gh.Config) ([]string, string) {
				outerRepo := filepath.Join(env.workDir, "outer")
				nestedRepo := filepath.Join(outerRepo, "nested")
				require.NoError(t, os.MkdirAll(nestedRepo, 0o755))
				runGitCmd(t, env.gitPath, outerRepo, "init", "-q")
				runGitCmd(t, env.gitPath, nestedRepo, "init", "-q")
				runGitCmd(t, env.gitPath, nestedRepo, "config", "--local", "credential.https://github.com.username", "nested-wrong")
				return []string{"bob", "--directory", env.workDir, "--override-git-credential-helper"}, filepath.Dir(env.workDir)
			},
			wantErrIs:  cmdutil.SilentError,
			wantStderr: []string{"conflicting Git credential settings take precedence", "nested-wrong"},
		},
		{
			name: "directory binding skips child repo governed by a more-specific repository binding",
			tty:  false,
			accounts: []testAcct{
				{host: "github.com", user: "alice", active: true},
				{host: "github.com", user: "bob"},
			},
			setup: func(t *testing.T, env *useTestEnv, _ gh.Config) ([]string, string) {
				childRepo := filepath.Join(env.workDir, "child-app")
				require.NoError(t, os.MkdirAll(childRepo, 0o755))
				runGitCmd(t, env.gitPath, childRepo, "init", "-q")
				runGitCmd(t, env.gitPath, childRepo, "config", "--local", "credential.https://github.com.username", "alice")
				runGitCmd(t, env.gitPath, childRepo, "remote", "add", "origin", "git@github.com:octo/app.git")

				_, err := env.store.CreateIdentity(t.Context(), idstore.Identity{Name: "alice-id", Host: "github.com", Account: "alice"})
				require.NoError(t, err)
				childScope, err := idstore.ResolveRepoScope(t.Context(), env.gc, childRepo)
				require.NoError(t, err)
				require.NoError(t, env.store.SetBinding(t.Context(), idstore.Binding{
					Identity: "alice-id",
					Host:     "github.com",
					Kind:     idstore.ScopeRepository,
					Path:     childScope.CommonDir,
				}))
				return []string{"bob", "--directory", env.workDir, "--override-git-credential-helper"}, filepath.Dir(env.workDir)
			},
			wantStderr: []string{"Created identity bob", "Bound directory"},
			assertAfter: func(t *testing.T, env *useTestEnv, _, _ string) {
				bindings, err := env.store.ListBindings()
				require.NoError(t, err)
				require.Len(t, bindings, 2)
				childRepo := filepath.Join(env.workDir, "child-app")
				sp := idstore.NewScopeProvider(env.store, env.gc, func() (string, error) { return childRepo, nil })
				match, ok, err := sp.ResolveScope(t.Context(), "github.com")
				require.NoError(t, err)
				require.True(t, ok)
				assert.Equal(t, "alice-id", match.Identity)
				assert.Equal(t, "alice", match.Account)
			},
		},
		{
			name: "directory binding skips child repo governed by a strictly deeper directory binding",
			tty:  false,
			accounts: []testAcct{
				{host: "github.com", user: "alice", active: true},
				{host: "github.com", user: "bob"},
			},
			setup: func(t *testing.T, env *useTestEnv, _ gh.Config) ([]string, string) {
				teamDir := filepath.Join(env.workDir, "team")
				childRepo := filepath.Join(teamDir, "app")
				require.NoError(t, os.MkdirAll(childRepo, 0o755))
				runGitCmd(t, env.gitPath, childRepo, "init", "-q")
				runGitCmd(t, env.gitPath, childRepo, "config", "--local", "credential.https://github.com.username", "alice")
				runGitCmd(t, env.gitPath, childRepo, "remote", "add", "origin", "git@github.com:octo/app.git")

				_, err := env.store.CreateIdentity(t.Context(), idstore.Identity{Name: "alice-team", Host: "github.com", Account: "alice"})
				require.NoError(t, err)
				canonTeam, err := idstore.CanonicalizeScopePath(teamDir)
				require.NoError(t, err)
				require.NoError(t, env.store.SetBinding(t.Context(), idstore.Binding{
					Identity: "alice-team",
					Host:     "github.com",
					Kind:     idstore.ScopeDirectory,
					Path:     canonTeam,
				}))
				return []string{"bob", "--directory", env.workDir, "--override-git-credential-helper"}, filepath.Dir(env.workDir)
			},
			wantStderr: []string{"Created identity bob", "Bound directory"},
			assertAfter: func(t *testing.T, env *useTestEnv, _, _ string) {
				bindings, err := env.store.ListBindings()
				require.NoError(t, err)
				require.Len(t, bindings, 2)
				childRepo := filepath.Join(env.workDir, "team", "app")
				sp := idstore.NewScopeProvider(env.store, env.gc, func() (string, error) { return childRepo, nil })
				match, ok, err := sp.ResolveScope(t.Context(), "github.com")
				require.NoError(t, err)
				require.True(t, ok)
				assert.Equal(t, "alice-team", match.Identity)
				assert.Equal(t, "alice", match.Account)
			},
		},
		{
			name:     "nonfinal unset preserves include position and final unset removes the owned include",
			accounts: []testAcct{{host: "github.com", user: "bob", active: true}},
			setup: func(t *testing.T, env *useTestEnv, _ gh.Config) ([]string, string) {
				addUseBindingPair(t, env)
				runGitCmd(t, env.gitPath, env.repoDir, "config", "--global", "--add", "credential.https://github.com.helper", "")
				runGitCmd(t, env.gitPath, env.repoDir, "config", "--global", "--add", "credential.https://github.com.helper", "external-later")
				return []string{"--unset"}, env.repoDir
			},
			wantGlobalUnchanged: true,
			assertAfter: func(t *testing.T, env *useTestEnv, _, _ string) {
				bindings, err := env.store.ListBindings()
				require.NoError(t, err)
				require.Len(t, bindings, 1)
				_, err = env.store.UnsetBinding(t.Context(), idstore.ScopeDirectory, env.workDir, "github.com")
				require.NoError(t, err)
				data, err := os.ReadFile(env.globalGitCfg)
				require.NoError(t, err)
				assert.NotContains(t, string(data), "auth.gitconfig")
				assert.Contains(t, string(data), "external-later")
			},
		},
		{
			name:     "nonfinal unset does not repair a missing owned include",
			accounts: []testAcct{{host: "github.com", user: "bob", active: true}},
			setup: func(t *testing.T, env *useTestEnv, _ gh.Config) ([]string, string) {
				addUseBindingPair(t, env)
				runGitCmd(t, env.gitPath, env.repoDir, "config", "--global", "--unset-all", "include.path")
				runGitCmd(t, env.gitPath, env.repoDir, "config", "--global", "alias.preserved", "status")
				return []string{"--unset"}, env.repoDir
			},
			wantGlobalUnchanged: true,
		},
		{
			name:     "nonfinal unset leaves an absent global config absent",
			accounts: []testAcct{{host: "github.com", user: "bob", active: true}},
			setup: func(t *testing.T, env *useTestEnv, _ gh.Config) ([]string, string) {
				addUseBindingPair(t, env)
				require.NoError(t, os.Remove(env.globalGitCfg))
				return []string{"--unset"}, env.repoDir
			},
			wantGlobalUnchanged: true,
		},
		{
			name: "unset on current repo removes repository binding cleanly",
			accounts: []testAcct{
				{host: "github.com", user: "bob", active: true},
			},
			setup: func(t *testing.T, env *useTestEnv, _ gh.Config) ([]string, string) {
				_, err := env.store.CreateIdentity(t.Context(), idstore.Identity{Name: "work", Host: "github.com", Account: "bob"})
				require.NoError(t, err)
				repoScope, err := idstore.ResolveRepoScope(t.Context(), env.gc, env.repoDir)
				require.NoError(t, err)
				require.NoError(t, env.store.SetBinding(t.Context(), idstore.Binding{
					Identity: "work",
					Host:     "github.com",
					Kind:     idstore.ScopeRepository,
					Path:     repoScope.CommonDir,
				}))
				return []string{"--unset"}, env.repoDir
			},
			wantStderr: []string{"Removed repository binding", "identity work"},
			assertAfter: func(t *testing.T, env *useTestEnv, _, _ string) {
				bindings, err := env.store.ListBindings()
				require.NoError(t, err)
				assert.Empty(t, bindings)
			},
		},
		{
			name:         "non-gh global credential helper proceeds when --override-git-credential-helper is passed",
			tty:          false,
			globalGitCfg: "[credential]\n\thelper = osxkeychain\n",
			accounts: []testAcct{
				{host: "github.com", user: "bob", active: true},
			},
			setup: func(t *testing.T, env *useTestEnv, _ gh.Config) ([]string, string) {
				runGitCmd(t, env.gitPath, env.repoDir, "remote", "add", "origin", "https://github.com/octo/app.git")
				return []string{"bob", "--override-git-credential-helper"}, env.repoDir
			},
			wantStderr: []string{"osxkeychain", "Created identity bob", "Bound repository"},
			assertAfter: func(t *testing.T, env *useTestEnv, _, _ string) {
				bindings, err := env.store.ListBindings()
				require.NoError(t, err)
				require.Len(t, bindings, 1)
			},
		},
		{
			name: "blocking local repo credential override fails with exact origin and writes nothing",
			accounts: []testAcct{
				{host: "github.com", user: "bob", active: true},
			},
			setup: func(t *testing.T, env *useTestEnv, _ gh.Config) ([]string, string) {
				runGitCmd(t, env.gitPath, env.repoDir, "remote", "add", "origin", "https://github.com/octo/app.git")
				runGitCmd(t, env.gitPath, env.repoDir, "config", "--local", "credential.https://github.com.username", "other-user")
				return []string{"bob", "--override-git-credential-helper"}, env.repoDir
			},
			wantErrIs:  cmdutil.SilentError,
			wantStderr: []string{"conflicting Git credential settings take precedence", "credential.https://github.com.username", "other-user", "No configuration was modified"},
			assertAfter: func(t *testing.T, env *useTestEnv, _, _ string) {
				ids, err := env.store.ListIdentities()
				require.NoError(t, err)
				assert.Empty(t, ids)
			},
		},
		{
			name: "binds directory outside repo and unsets even after directory is deleted",
			accounts: []testAcct{
				{host: "github.com", user: "bob", active: true},
			},
			setup: func(t *testing.T, env *useTestEnv, _ gh.Config) ([]string, string) {
				_, err := env.store.CreateIdentity(t.Context(), idstore.Identity{Name: "work", Host: "github.com", Account: "bob"})
				require.NoError(t, err)
				require.NoError(t, env.store.SetBinding(t.Context(), idstore.Binding{
					Identity: "work",
					Host:     "github.com",
					Kind:     idstore.ScopeDirectory,
					Path:     env.workDir,
				}))
				require.NoError(t, os.RemoveAll(env.workDir))
				return []string{"--unset", "--directory", env.workDir}, filepath.Dir(env.workDir)
			},
			wantStderr: []string{"Removed directory binding", "identity work"},
			assertAfter: func(t *testing.T, env *useTestEnv, _, _ string) {
				bindings, err := env.store.ListBindings()
				require.NoError(t, err)
				assert.Empty(t, bindings)
			},
		},
		{
			name: "view shows active binding in human format and json format",
			accounts: []testAcct{
				{host: "github.com", user: "bob", active: true},
			},
			setup: func(t *testing.T, env *useTestEnv, _ gh.Config) ([]string, string) {
				_, err := env.store.CreateIdentity(t.Context(), idstore.Identity{Name: "work", Host: "github.com", Account: "bob"})
				require.NoError(t, err)
				repoScope, err := idstore.ResolveRepoScope(t.Context(), env.gc, env.repoDir)
				require.NoError(t, err)
				require.NoError(t, env.store.SetBinding(t.Context(), idstore.Binding{
					Identity: "work",
					Host:     "github.com",
					Kind:     idstore.ScopeRepository,
					Path:     repoScope.CommonDir,
				}))
				return []string{"--view"}, env.repoDir
			},
			assertAfter: func(t *testing.T, _ *useTestEnv, stdout, stderr string) {
				assert.Empty(t, stderr)
				assert.Contains(t, stdout, "Identity: work\n")
				assert.Contains(t, stdout, "Host:     github.com\n")
				assert.Contains(t, stdout, "Account:  bob\n")
				assert.Contains(t, stdout, "Status:   logged in\n")
				assert.Contains(t, stdout, "Scope:    repository\n")
			},
		},
		{
			name: "view with --json returns structured array",
			accounts: []testAcct{
				{host: "github.com", user: "bob", active: true},
			},
			setup: func(t *testing.T, env *useTestEnv, _ gh.Config) ([]string, string) {
				_, err := env.store.CreateIdentity(t.Context(), idstore.Identity{Name: "work", Host: "github.com", Account: "bob"})
				require.NoError(t, err)
				repoScope, err := idstore.ResolveRepoScope(t.Context(), env.gc, env.repoDir)
				require.NoError(t, err)
				require.NoError(t, env.store.SetBinding(t.Context(), idstore.Binding{
					Identity: "work",
					Host:     "github.com",
					Kind:     idstore.ScopeRepository,
					Path:     repoScope.CommonDir,
				}))
				return []string{"--view", "--json", "identity,host,account,kind,loggedIn"}, env.repoDir
			},
			assertAfter: func(t *testing.T, _ *useTestEnv, stdout, _ string) {
				var got []bindingExport
				require.NoError(t, json.Unmarshal([]byte(stdout), &got))
				require.Len(t, got, 1)
				assert.Equal(t, "work", got[0].Identity)
				assert.Equal(t, "github.com", got[0].Host)
				assert.Equal(t, "bob", got[0].Account)
				assert.Equal(t, "repository", got[0].Kind)
				assert.True(t, got[0].LoggedIn)
			},
		},
		{
			name: "view returns NoResultsError when cwd has no binding",
			setup: func(t *testing.T, env *useTestEnv, _ gh.Config) ([]string, string) {
				return []string{"--view"}, env.repoDir
			},
			wantErrIs: cmdutil.NewNoResultsError("no identity bound for this directory"),
		},
		{
			name: "view warns with quoted --directory unset advice when directory-bound account is logged out",
			setup: func(t *testing.T, env *useTestEnv, _ gh.Config) ([]string, string) {
				dirWithSpace := filepath.Join(t.TempDir(), "my work")
				require.NoError(t, os.MkdirAll(dirWithSpace, 0o755))
				_, err := env.store.CreateIdentity(t.Context(), idstore.Identity{Name: "work", Host: "github.com", Account: "bob"})
				require.NoError(t, err)
				require.NoError(t, env.store.SetBinding(t.Context(), idstore.Binding{
					Identity: "work",
					Host:     "github.com",
					Kind:     idstore.ScopeDirectory,
					Path:     dirWithSpace,
				}))
				return []string{"--view"}, dirWithSpace
			},
			assertAfter: func(t *testing.T, env *useTestEnv, _, stderr string) {
				bindings, err := env.store.ListBindings()
				require.NoError(t, err)
				require.Len(t, bindings, 1)
				wantCmd := authresolve.FormatUnsetCommand(authresolve.SourceBindingDirectory, bindings[0].Path, "github.com")
				assert.Contains(t, stderr, wantCmd)
			},
		},
		{
			name: "list returns NoResultsError when empty without json",
			setup: func(t *testing.T, env *useTestEnv, _ gh.Config) ([]string, string) {
				return []string{"--list"}, env.repoDir
			},
			wantErrIs: cmdutil.NewNoResultsError("no identity bindings configured; run `gh auth use <name>` to bind an identity"),
		},
		{
			name: "list returns empty JSON array when empty with --json",
			setup: func(t *testing.T, env *useTestEnv, _ gh.Config) ([]string, string) {
				return []string{"--list", "--json", "identity"}, env.repoDir
			},
			wantStdout: "[]\n",
		},
		{
			name: "list renders table and logged in/out status",
			tty:  true,
			accounts: []testAcct{
				{host: "github.com", user: "bob", active: true},
			},
			setup: func(t *testing.T, env *useTestEnv, _ gh.Config) ([]string, string) {
				_, err := env.store.CreateIdentity(t.Context(), idstore.Identity{Name: "work", Host: "github.com", Account: "bob"})
				require.NoError(t, err)
				_, err = env.store.CreateIdentity(t.Context(), idstore.Identity{Name: "corp", Host: "enterprise.internal", Account: "alice"})
				require.NoError(t, err)
				require.NoError(t, env.store.SetBinding(t.Context(), idstore.Binding{
					Identity: "work",
					Host:     "github.com",
					Kind:     idstore.ScopeDirectory,
					Path:     env.workDir,
				}))
				repoScope, err := idstore.ResolveRepoScope(t.Context(), env.gc, env.repoDir)
				require.NoError(t, err)
				require.NoError(t, env.store.SetBinding(t.Context(), idstore.Binding{
					Identity: "corp",
					Host:     "enterprise.internal",
					Kind:     idstore.ScopeRepository,
					Path:     repoScope.CommonDir,
				}))
				return []string{"--list"}, env.repoDir
			},
			assertAfter: func(t *testing.T, _ *useTestEnv, stdout, stderr string) {
				assert.Empty(t, stderr)
				assert.Contains(t, stdout, "IDENTITY")
				assert.Contains(t, stdout, "STATUS")
				assert.Contains(t, stdout, "work")
				assert.Contains(t, stdout, "logged in")
				assert.Contains(t, stdout, "corp")
				assert.Contains(t, stdout, "logged out")
			},
		},
		{
			name: "list with --jq filters bindings",
			accounts: []testAcct{
				{host: "github.com", user: "bob", active: true},
			},
			setup: func(t *testing.T, env *useTestEnv, _ gh.Config) ([]string, string) {
				_, err := env.store.CreateIdentity(t.Context(), idstore.Identity{Name: "work", Host: "github.com", Account: "bob"})
				require.NoError(t, err)
				require.NoError(t, env.store.SetBinding(t.Context(), idstore.Binding{
					Identity: "work",
					Host:     "github.com",
					Kind:     idstore.ScopeDirectory,
					Path:     env.workDir,
				}))
				return []string{"--list", "--json", "identity,loggedIn", "--jq", ".[] | select(.loggedIn) | .identity"}, env.repoDir
			},
			wantStdout: "work\n",
		},
		{
			name: "explain warns about a later HTTPS username change without a blocking conflict",
			accounts: []testAcct{
				{host: "github.com", user: "alice", active: true},
				{host: "github.com", user: "bob"},
			},
			setup: func(t *testing.T, env *useTestEnv, _ gh.Config) ([]string, string) {
				runGitCmd(t, env.gitPath, env.repoDir, "remote", "add", "origin", "https://github.com/octo/app.git")
				_, err := env.store.CreateIdentity(t.Context(), idstore.Identity{Name: "work", Host: "github.com", Account: "bob"})
				require.NoError(t, err)
				repoScope, err := idstore.ResolveRepoScope(t.Context(), env.gc, env.repoDir)
				require.NoError(t, err)
				require.NoError(t, env.store.SetBinding(t.Context(), idstore.Binding{
					Identity: "work",
					Host:     "github.com",
					Kind:     idstore.ScopeRepository,
					Path:     repoScope.CommonDir,
				}))
				runGitCmd(t, env.gitPath, env.repoDir, "remote", "set-url", "origin", "https://EXPLAIN_USER_MARKER:EXPLAIN_PASSWORD_MARKER@github.com/octo/app.git")
				return []string{"--explain"}, env.repoDir
			},
			assertAfter: func(t *testing.T, _ *useTestEnv, stdout, _ string) {
				assert.Contains(t, stdout, "Host:      github.com")
				assert.Contains(t, stdout, "Source:   repository binding")
				assert.Contains(t, stdout, "Identity: work")
				assert.Contains(t, stdout, "Account:  bob (logged in)")
				assert.Contains(t, stdout, "* 3. Repository binding:")
				assert.Contains(t, stdout, "Include:   included")
				assert.Contains(t, stdout, "Username:  bob")
				assert.Contains(t, stdout, "gh auth git-credential")
				assert.Contains(t, stdout, "Conflicts: none")
				assert.Contains(t, stdout, "SSH:       none")
				assert.Contains(t, stdout, "The binding takes precedence.")
				assert.NotContains(t, stdout, "EXPLAIN_USER_MARKER")
				assert.NotContains(t, stdout, "EXPLAIN_PASSWORD_MARKER")
			},
		},
		{
			name: "explain shows GH_ACCOUNT overriding repository binding",
			accounts: []testAcct{
				{host: "github.com", user: "alice", active: true},
				{host: "github.com", user: "bob"},
			},
			setup: func(t *testing.T, env *useTestEnv, _ gh.Config) ([]string, string) {
				t.Setenv("GH_ACCOUNT", "alice")
				runGitCmd(t, env.gitPath, env.repoDir, "remote", "add", "origin", "https://github.com/octo/app.git")
				_, err := env.store.CreateIdentity(t.Context(), idstore.Identity{Name: "work", Host: "github.com", Account: "bob"})
				require.NoError(t, err)
				repoScope, err := idstore.ResolveRepoScope(t.Context(), env.gc, env.repoDir)
				require.NoError(t, err)
				require.NoError(t, env.store.SetBinding(t.Context(), idstore.Binding{
					Identity: "work",
					Host:     "github.com",
					Kind:     idstore.ScopeRepository,
					Path:     repoScope.CommonDir,
				}))
				return []string{"--explain"}, env.repoDir
			},
			assertAfter: func(t *testing.T, _ *useTestEnv, stdout, _ string) {
				assert.Contains(t, stdout, "Source:   invocation override")
				assert.Contains(t, stdout, "Variable: GH_ACCOUNT")
				assert.Contains(t, stdout, "Account:  alice (logged in)")
				assert.Contains(t, stdout, "* 2. Invocation override:")
				assert.Contains(t, stdout, `GH_ACCOUNT "alice" overrides repository binding`)
			},
		},
		{
			name: "explain shows GH_TOKEN overriding GH_ACCOUNT and binding without printing token value",
			accounts: []testAcct{
				{host: "github.com", user: "alice", active: true},
				{host: "github.com", user: "bob"},
			},
			setup: func(t *testing.T, env *useTestEnv, _ gh.Config) ([]string, string) {
				t.Setenv("GH_TOKEN", "ghp_NEVER_PRINT_THIS_SECRET")
				t.Setenv("GH_ACCOUNT", "alice")
				runGitCmd(t, env.gitPath, env.repoDir, "remote", "add", "origin", "https://github.com/octo/app.git")
				_, err := env.store.CreateIdentity(t.Context(), idstore.Identity{Name: "work", Host: "github.com", Account: "bob"})
				require.NoError(t, err)
				repoScope, err := idstore.ResolveRepoScope(t.Context(), env.gc, env.repoDir)
				require.NoError(t, err)
				require.NoError(t, env.store.SetBinding(t.Context(), idstore.Binding{
					Identity: "work",
					Host:     "github.com",
					Kind:     idstore.ScopeRepository,
					Path:     repoScope.CommonDir,
				}))
				return []string{"--explain"}, env.repoDir
			},
			assertAfter: func(t *testing.T, _ *useTestEnv, stdout, stderr string) {
				assert.Contains(t, stdout, "Source:   environment token")
				assert.Contains(t, stdout, "Variable: GH_TOKEN")
				assert.Contains(t, stdout, "* 1. Environment token:")
				assert.NotContains(t, stdout, "ghp_NEVER_PRINT_THIS_SECRET")
				assert.NotContains(t, stderr, "ghp_NEVER_PRINT_THIS_SECRET")
			},
		},
		{
			name: "explain flags local git conflict and SSH remote while redacting secrets",
			accounts: []testAcct{
				{host: "github.com", user: "bob", active: true},
			},
			setup: func(t *testing.T, env *useTestEnv, _ gh.Config) ([]string, string) {
				runGitCmd(t, env.gitPath, env.repoDir, "remote", "add", "origin", "https://github.com/octo/app.git")
				_, err := env.store.CreateIdentity(t.Context(), idstore.Identity{Name: "work", Host: "github.com", Account: "bob"})
				require.NoError(t, err)
				repoScope, err := idstore.ResolveRepoScope(t.Context(), env.gc, env.repoDir)
				require.NoError(t, err)
				require.NoError(t, env.store.SetBinding(t.Context(), idstore.Binding{
					Identity: "work",
					Host:     "github.com",
					Kind:     idstore.ScopeRepository,
					Path:     repoScope.CommonDir,
				}))
				runGitCmd(t, env.gitPath, env.repoDir, "remote", "add", "ssh-mirror", "ssh://user:SSH_PASS_SECRET@github.com/octo/app.git")
				runGitCmd(t, env.gitPath, env.repoDir, "config", "--local", "credential.https://github.com.username", "other-user")
				runGitCmd(t, env.gitPath, env.repoDir, "config", "--local", "credential.https://user:KEY_PASS@github.com.helper", "!echo SECRET_HELPER_BODY")
				return []string{"--explain"}, env.repoDir
			},
			assertAfter: func(t *testing.T, _ *useTestEnv, stdout, stderr string) {
				assert.Contains(t, stdout, "Conflicts:")
				assert.Contains(t, stdout, "other-user")
				assert.Contains(t, stdout, "custom shell helper")
				assert.Contains(t, stdout, "SSH:")
				assert.Contains(t, stdout, "ssh-mirror (ssh://github.com/octo/app.git)")
				assert.NotContains(t, stdout, "SSH_PASS_SECRET")
				assert.NotContains(t, stdout, "KEY_PASS")
				assert.NotContains(t, stdout, "SECRET_HELPER_BODY")
				assert.NotContains(t, stderr, "SSH_PASS_SECRET")
			},
		},
		{
			name: "explain shows Git attribution provenance in human and JSON output when configured",
			accounts: []testAcct{
				{host: "github.com", user: "alice", active: true},
				{host: "github.com", user: "bob"},
			},
			setup: func(t *testing.T, env *useTestEnv, _ gh.Config) ([]string, string) {
				runGitCmd(t, env.gitPath, env.repoDir, "remote", "add", "origin", "https://github.com/octo/app.git")
				_, err := env.store.CreateIdentity(t.Context(), idstore.Identity{
					Name:     "work",
					Host:     "github.com",
					Account:  "bob",
					GitName:  "Ada Lovelace",
					GitEmail: "ada@corp.example",
				})
				require.NoError(t, err)
				repoScope, err := idstore.ResolveRepoScope(t.Context(), env.gc, env.repoDir)
				require.NoError(t, err)
				require.NoError(t, env.store.SetBinding(t.Context(), idstore.Binding{
					Identity: "work",
					Host:     "github.com",
					Kind:     idstore.ScopeRepository,
					Path:     repoScope.CommonDir,
				}))
				return []string{"--explain"}, env.repoDir
			},
			assertAfter: func(t *testing.T, _ *useTestEnv, stdout, _ string) {
				assert.Contains(t, stdout, "Git name:  Ada Lovelace [global]")
				assert.Contains(t, stdout, "Git email: ada@corp.example [global]")
			},
		},
		{
			name: "explain JSON reports a later username change only as a sanitized warning",
			accounts: []testAcct{
				{host: "github.com", user: "alice", active: true},
				{host: "github.com", user: "bob"},
			},
			setup: func(t *testing.T, env *useTestEnv, _ gh.Config) ([]string, string) {
				runGitCmd(t, env.gitPath, env.repoDir, "remote", "add", "origin", "https://github.com/octo/app.git")
				_, err := env.store.CreateIdentity(t.Context(), idstore.Identity{Name: "work", Host: "github.com", Account: "bob"})
				require.NoError(t, err)
				repoScope, err := idstore.ResolveRepoScope(t.Context(), env.gc, env.repoDir)
				require.NoError(t, err)
				require.NoError(t, env.store.SetBinding(t.Context(), idstore.Binding{
					Identity: "work",
					Host:     "github.com",
					Kind:     idstore.ScopeRepository,
					Path:     repoScope.CommonDir,
				}))
				runGitCmd(t, env.gitPath, env.repoDir, "remote", "set-url", "origin", "https://JSON_USER_MARKER:JSON_PASSWORD_MARKER@github.com/octo/app.git")
				return []string{"--explain", "--json", "host,effective,precedence,git,warnings"}, env.repoDir
			},
			assertAfter: func(t *testing.T, _ *useTestEnv, stdout, _ string) {
				var got struct {
					Host       string                           `json:"host"`
					Effective  idstore.ExplainEffective         `json:"effective"`
					Precedence []idstore.ExplainPrecedenceLevel `json:"precedence"`
					Git        idstore.ExplainGitProvenance     `json:"git"`
					Warnings   []string                         `json:"warnings"`
				}
				require.NoError(t, json.Unmarshal([]byte(stdout), &got))
				assert.Equal(t, "github.com", got.Host)
				assert.Equal(t, idstore.ExplainLevelRepositoryBinding, got.Effective.Source)
				assert.Equal(t, "bob", got.Effective.Account)
				assert.Equal(t, "work", got.Effective.Identity)
				assert.Len(t, got.Precedence, 6)
				assert.True(t, got.Git.Available)
				assert.True(t, got.Git.AuthConfigIncluded)
				assert.Empty(t, got.Git.BlockingConflicts)
				require.Len(t, got.Warnings, 1)
				assert.Contains(t, got.Warnings[0], "The binding takes precedence.")
				assert.NotContains(t, stdout, "JSON_USER_MARKER")
				assert.NotContains(t, stdout, "JSON_PASSWORD_MARKER")
			},
		},
		{
			name: "owner bind hybrid auto-creates identity, writes *-owner.gitconfig, and unset prunes it",
			accounts: []testAcct{
				{host: "github.com", user: "alice", active: true},
				{host: "github.com", user: "bob"},
			},
			setup: func(_ *testing.T, env *useTestEnv, _ gh.Config) ([]string, string) {
				return []string{"bob", "--owner", "AcMe"}, env.workDir
			},
			wantStderr: []string{
				"Created identity bob for github.com account bob",
				"Bound owner (acme) to identity bob (github.com account bob)",
			},
			assertAfter: func(t *testing.T, env *useTestEnv, _, _ string) {
				_, err := os.Stat(env.store.CredentialOwnerPath("github.com"))
				require.NoError(t, err)
				_, err = os.Stat(env.store.CredentialPath("github.com"))
				require.ErrorIs(t, err, os.ErrNotExist)
				bindings, err := env.store.ListBindings()
				require.NoError(t, err)
				require.Len(t, bindings, 1)
				assert.Equal(t, idstore.ScopeOwner, bindings[0].Kind)
				assert.Equal(t, "acme", bindings[0].Path)
			},
		},
		{
			name: "owner binding accepts the normalized GitHub alias and preserves quoted attribution",
			accounts: []testAcct{
				{host: "github.com", user: "bob", active: true},
				{host: "gist.github.com", user: "gist-user", active: true},
			},
			setup: func(t *testing.T, env *useTestEnv, _ gh.Config) ([]string, string) {
				_, err := env.store.CreateIdentity(t.Context(), idstore.Identity{
					Name:    "work+ci@corp",
					Host:    "github.com",
					Account: "bob",
					GitName: `Bob "CI" \ Team`,
				})
				require.NoError(t, err)
				return []string{"work+ci@corp", "--owner", "AcMe", "--hostname", "API.GitHub.Com"}, env.workDir
			},
			wantStderr: []string{"Bound owner (acme) to identity work+ci@corp (github.com account bob)"},
			assertAfter: func(t *testing.T, env *useTestEnv, _, _ string) {
				bindings, err := env.store.ListBindings()
				require.NoError(t, err)
				assert.Equal(t, []idstore.Binding{{
					Identity: "work+ci@corp",
					Host:     "github.com",
					Kind:     idstore.ScopeOwner,
					Path:     "acme",
				}}, bindings)
				cmd := exec.Command(env.gitPath, "config", "--file", env.store.IdentityAttributionPath("work+ci@corp"), "--get", "user.name")
				out, err := cmd.Output()
				require.NoError(t, err)
				assert.Equal(t, "Bob \"CI\" \\ Team\n", string(out))
			},
		},
		{
			name: "owner bind checks non-gh credential helper consent non-interactively",
			accounts: []testAcct{
				{host: "github.com", user: "bob", active: true},
			},
			globalGitCfg: "[credential]\n\thelper = osxkeychain\n",
			setup: func(_ *testing.T, env *useTestEnv, _ gh.Config) ([]string, string) {
				return []string{"bob", "--owner", "acme"}, env.workDir
			},
			wantErrMsg: "--override-git-credential-helper",
		},
		{
			name: "owner bind ignores unrelated local blocking helper in cwd",
			accounts: []testAcct{
				{host: "github.com", user: "bob", active: true},
			},
			setup: func(t *testing.T, env *useTestEnv, _ gh.Config) ([]string, string) {
				runGitCmd(t, env.gitPath, env.repoDir, "config", "--local", "credential.https://github.com.username", "unrelated-local-user")
				return []string{"bob", "--owner", "acme"}, env.repoDir
			},
			wantStderr: []string{"Bound owner (acme) to identity bob"},
		},
		{
			name: "owner bind inside already-bound repo still requires global helper consent",
			accounts: []testAcct{
				{host: "github.com", user: "alice", active: true},
				{host: "github.com", user: "bob"},
			},
			globalGitCfg: "[credential]\n\thelper = osxkeychain\n",
			setup: func(t *testing.T, env *useTestEnv, _ gh.Config) ([]string, string) {
				_, err := env.store.CreateIdentity(t.Context(), idstore.Identity{Name: "repo-alice", Host: "github.com", Account: "alice"})
				require.NoError(t, err)
				repoScope, err := idstore.ResolveRepoScope(t.Context(), env.gc, env.repoDir)
				require.NoError(t, err)
				require.NoError(t, env.store.SetBinding(t.Context(), idstore.Binding{Identity: "repo-alice", Host: "github.com", Kind: idstore.ScopeRepository, Path: repoScope.CommonDir}))
				return []string{"bob", "--owner", "acme"}, env.repoDir
			},
			wantErrMsg: "--override-git-credential-helper",
		},
		{
			name: "explain inside owner-bound repo renders path-based username and HTTP path",
			accounts: []testAcct{
				{host: "github.com", user: "alice", active: true},
				{host: "github.com", user: "bob"},
			},
			setup: func(t *testing.T, env *useTestEnv, _ gh.Config) ([]string, string) {
				runGitCmd(t, env.gitPath, env.repoDir, "remote", "add", "origin", "https://github.com/acme/app.git")
				_, err := env.store.CreateIdentity(t.Context(), idstore.Identity{Name: "acme-bob", Host: "github.com", Account: "bob"})
				require.NoError(t, err)
				require.NoError(t, env.store.SetBinding(t.Context(), idstore.Binding{Identity: "acme-bob", Host: "github.com", Kind: idstore.ScopeOwner, Path: "acme"}))
				return []string{"--explain"}, env.repoDir
			},
			assertAfter: func(t *testing.T, _ *useTestEnv, stdout, _ string) {
				assert.Contains(t, stdout, "Source:   owner binding")
				assert.Contains(t, stdout, "Username:  selected via path (useHttpPath = true)")
				assert.Contains(t, stdout, "HTTP path: true [global]")
			},
		},
		{
			name: "owner unset removes binding and prunes *-owner.gitconfig",
			accounts: []testAcct{
				{host: "github.com", user: "bob", active: true},
			},
			setup: func(t *testing.T, env *useTestEnv, _ gh.Config) ([]string, string) {
				_, err := env.store.CreateIdentity(t.Context(), idstore.Identity{Name: "acme-bob", Host: "github.com", Account: "bob"})
				require.NoError(t, err)
				require.NoError(t, env.store.SetBinding(t.Context(), idstore.Binding{Identity: "acme-bob", Host: "github.com", Kind: idstore.ScopeOwner, Path: "acme"}))
				return []string{"--unset", "--owner", "ACME"}, env.workDir
			},
			wantStderr: []string{"Removed owner binding (acme) for github.com identity acme-bob"},
			assertAfter: func(t *testing.T, env *useTestEnv, _, _ string) {
				_, err := os.Stat(env.store.CredentialOwnerPath("github.com"))
				require.ErrorIs(t, err, os.ErrNotExist)
			},
		},
		{
			name: "explain --owner shows owner binding outside a repo",
			accounts: []testAcct{
				{host: "github.com", user: "alice", active: true},
				{host: "github.com", user: "bob"},
			},
			setup: func(t *testing.T, env *useTestEnv, _ gh.Config) ([]string, string) {
				_, err := env.store.CreateIdentity(t.Context(), idstore.Identity{Name: "acme-bob", Host: "github.com", Account: "bob"})
				require.NoError(t, err)
				require.NoError(t, env.store.SetBinding(t.Context(), idstore.Binding{Identity: "acme-bob", Host: "github.com", Kind: idstore.ScopeOwner, Path: "acme"}))
				return []string{"--explain", "--owner", "acme"}, env.workDir
			},
			assertAfter: func(t *testing.T, _ *useTestEnv, stdout, _ string) {
				assert.Contains(t, stdout, "Source:   owner binding")
				assert.Contains(t, stdout, "Identity: acme-bob")
				assert.Contains(t, stdout, "Owner:    acme")
				assert.Contains(t, stdout, "5. Owner binding:")
			},
		},
		{
			name: "view and list display owner bindings cleanly",
			accounts: []testAcct{
				{host: "github.com", user: "bob", active: true},
			},
			setup: func(t *testing.T, env *useTestEnv, _ gh.Config) ([]string, string) {
				runGitCmd(t, env.gitPath, env.repoDir, "remote", "add", "origin", "https://github.com/acme/app.git")
				_, err := env.store.CreateIdentity(t.Context(), idstore.Identity{Name: "acme-bob", Host: "github.com", Account: "bob"})
				require.NoError(t, err)
				require.NoError(t, env.store.SetBinding(t.Context(), idstore.Binding{Identity: "acme-bob", Host: "github.com", Kind: idstore.ScopeOwner, Path: "acme"}))
				return []string{"--view"}, env.repoDir
			},
			assertAfter: func(t *testing.T, _ *useTestEnv, stdout, _ string) {
				assert.Contains(t, stdout, "Identity: acme-bob")
				assert.Contains(t, stdout, "Scope:    owner")
				assert.Contains(t, stdout, "Owner:    acme")
			},
		},
		{
			name: "binds SSH-remote repository when identity configures --ssh-host and creates credentials/ssh/config.gitconfig",
			accounts: []testAcct{
				{host: "github.com", user: "bob", active: true},
			},
			setup: func(t *testing.T, env *useTestEnv, _ gh.Config) ([]string, string) {
				runGitCmd(t, env.gitPath, env.repoDir, "remote", "add", "origin", "git@github.com:octo/app.git")
				_, err := env.store.CreateIdentity(t.Context(), idstore.Identity{
					Name:    "work-ssh",
					Host:    "github.com",
					Account: "bob",
					SSHHost: "github-work",
				})
				require.NoError(t, err)
				return []string{"work-ssh"}, env.repoDir
			},
			wantStderr: []string{"Bound repository", "identity work-ssh (github.com account bob)"},
			assertAfter: func(t *testing.T, env *useTestEnv, _, _ string) {
				_, err := os.Stat(env.store.SSHConfigPath())
				require.NoError(t, err)
			},
		},
		{
			name: "refuses gist.<host> SSH remote even when identity configures --ssh-host",
			accounts: []testAcct{
				{host: "github.com", user: "bob", active: true},
			},
			setup: func(t *testing.T, env *useTestEnv, _ gh.Config) ([]string, string) {
				runGitCmd(t, env.gitPath, env.repoDir, "remote", "add", "origin", "git@gist.github.com:123456.git")
				_, err := env.store.CreateIdentity(t.Context(), idstore.Identity{
					Name:    "work-ssh",
					Host:    "github.com",
					Account: "bob",
					SSHHost: "github-work",
				})
				require.NoError(t, err)
				return []string{"work-ssh"}, env.repoDir
			},
			wantErrMsg: "on a separate host not routed by `--ssh-host`",
		},
		{
			name: "refuses binding SSH-enabled identity when local core.sshCommand overrides it",
			accounts: []testAcct{
				{host: "github.com", user: "bob", active: true},
			},
			setup: func(t *testing.T, env *useTestEnv, _ gh.Config) ([]string, string) {
				runGitCmd(t, env.gitPath, env.repoDir, "remote", "add", "origin", "git@github.com:octo/app.git")
				runGitCmd(t, env.gitPath, env.repoDir, "config", "--local", "core.sshCommand", "ssh -i /secret/key")
				_, err := env.store.CreateIdentity(t.Context(), idstore.Identity{
					Name:    "work-ssh",
					Host:    "github.com",
					Account: "bob",
					SSHHost: "github-work",
				})
				require.NoError(t, err)
				return []string{"work-ssh"}, env.repoDir
			},
			wantErrIs:     cmdutil.SilentError,
			wantStderr:    []string{"conflicting Git SSH settings take precedence", "core.sshCommand", "No configuration was modified."},
			wantNotStderr: []string{"/secret/key"},
		},
		{
			name: "explain shows SSH host, SSH cmd provenance, and routed SSH remote without refusal warning",
			accounts: []testAcct{
				{host: "github.com", user: "bob", active: true},
			},
			setup: func(t *testing.T, env *useTestEnv, _ gh.Config) ([]string, string) {
				runGitCmd(t, env.gitPath, env.repoDir, "remote", "add", "origin", "git@github.com:octo/app.git")
				_, err := env.store.CreateIdentity(t.Context(), idstore.Identity{
					Name:    "work-ssh",
					Host:    "github.com",
					Account: "bob",
					SSHHost: "github-work",
				})
				require.NoError(t, err)
				repoScope, err := idstore.ResolveRepoScope(t.Context(), env.gc, env.repoDir)
				require.NoError(t, err)
				require.NoError(t, env.store.SetBinding(t.Context(), idstore.Binding{
					Identity: "work-ssh",
					Host:     "github.com",
					Kind:     idstore.ScopeRepository,
					Path:     repoScope.CommonDir,
				}))
				return []string{"--explain"}, env.repoDir
			},
			assertAfter: func(t *testing.T, _ *useTestEnv, stdout, _ string) {
				assert.Contains(t, stdout, "SSH host: github-work")
				assert.Contains(t, stdout, "SSH cmd:   gh auth git-ssh [global]")
				assert.Contains(t, stdout, "SSH var:   ssh [global]")
				assert.Contains(t, stdout, "origin (git@github.com:octo/app.git) (routed via github-work)")
				assert.NotContains(t, stdout, "Warnings")
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := newUseTestEnv(t, tt.globalGitCfg)
			cfg := newTestCfg(t, tt.accounts...)
			argv, cwd := tt.setup(t, env, cfg)
			var beforeConfig map[string]string
			if tt.wantNoWrites {
				beforeConfig = useConfigSnapshot(t, env)
			}
			var globalBefore []byte
			var globalBeforeInfo os.FileInfo
			if tt.wantGlobalUnchanged {
				data, err := os.ReadFile(env.globalGitCfg)
				if err != nil {
					require.ErrorIs(t, err, os.ErrNotExist)
				} else {
					globalBefore = data
					globalBeforeInfo, err = os.Stat(env.globalGitCfg)
					require.NoError(t, err)
				}
			}

			ios, _, stdout, stderr := iostreams.Test()
			ios.SetStdinTTY(tt.tty)
			ios.SetStdoutTTY(tt.tty)

			pm := &prompter.PrompterMock{}
			if tt.prompterStubs != nil {
				tt.prompterStubs(t, env, pm)
			}

			cmd := NewCmdUse(&cmdutil.Factory{
				IOStreams:     ios,
				Config:        func() (gh.Config, error) { return cfg, nil },
				GitClient:     env.gc,
				IdentityStore: env.store,
				Prompter:      pm,
			}, func(opts *UseOptions) error {
				opts.Cwd = func() (string, error) { return cwd, nil }
				opts.RepoRemoteHosts = func(ctx context.Context, gc *git.Client, dir string) ([]string, error) {
					return idstore.RepoRemoteHosts(ctx, gc, dir, noopSSHTranslator{})
				}
				opts.DetectSSHRemotes = func(ctx context.Context, gc *git.Client, dir, host string) ([]idstore.SSHRemote, error) {
					return idstore.DetectSSHRemotes(ctx, gc, dir, host, noopSSHTranslator{})
				}
				return useRun(opts)
			})
			cmd.Flags().BoolP("help", "x", false, "")

			cmd.SetArgs(argv)
			cmd.SetIn(&bytes.Buffer{})
			cmd.SetOut(&bytes.Buffer{})
			cmd.SetErr(&bytes.Buffer{})

			_, err := cmd.ExecuteC()
			if tt.wantErrIs != nil {
				require.ErrorIs(t, err, tt.wantErrIs)
			} else if tt.wantErrMsg != "" {
				require.ErrorContains(t, err, tt.wantErrMsg)
			} else {
				require.NoError(t, err)
			}
			if len(tt.wantNotErrMsg) > 0 {
				require.Error(t, err)
				for _, substr := range tt.wantNotErrMsg {
					assert.NotContains(t, err.Error(), substr)
				}
			}
			for _, expected := range tt.wantErrContains {
				require.ErrorContains(t, err, expected)
			}
			if tt.wantNoWrites {
				assert.Equal(t, beforeConfig, useConfigSnapshot(t, env))
			}
			if tt.wantGlobalUnchanged {
				data, err := os.ReadFile(env.globalGitCfg)
				if globalBeforeInfo == nil {
					require.ErrorIs(t, err, os.ErrNotExist)
				} else {
					require.NoError(t, err)
					assert.Equal(t, globalBefore, data)
					info, err := os.Stat(env.globalGitCfg)
					require.NoError(t, err)
					assert.True(t, os.SameFile(globalBeforeInfo, info))
					assert.Equal(t, globalBeforeInfo.ModTime(), info.ModTime())
					assert.Equal(t, globalBeforeInfo.Mode(), info.Mode())
				}
			}
			if tt.wantStdout != "" {
				assert.Equal(t, tt.wantStdout, stdout.String())
			}
			for _, substr := range tt.wantStderr {
				assert.Contains(t, stderr.String(), substr)
			}
			for _, substr := range tt.wantNotStderr {
				assert.NotContains(t, stderr.String(), substr)
			}
			if tt.assertAfter != nil {
				tt.assertAfter(t, env, stdout.String(), stderr.String())
			}
		})
	}

	t.Run("preserves physical symlink parent resolution for relative --directory bind and unset", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("symlink test requires Unix symlink permissions")
		}
		env := newUseTestEnv(t, "")
		cfg := newTestCfg(t, testAcct{host: "github.com", user: "bob", active: true})

		base := t.TempDir()
		realParent := filepath.Join(base, "real-parent")
		realChild := filepath.Join(realParent, "child")
		cwdDir := filepath.Join(base, "cwd")
		require.NoError(t, os.MkdirAll(realChild, 0o755))
		require.NoError(t, os.MkdirAll(cwdDir, 0o755))
		require.NoError(t, os.Symlink(realChild, filepath.Join(cwdDir, "link")))

		execUse := func(args ...string) error {
			ios, _, _, _ := iostreams.Test()
			cmd := NewCmdUse(&cmdutil.Factory{
				IOStreams:     ios,
				Config:        func() (gh.Config, error) { return cfg, nil },
				GitClient:     env.gc,
				IdentityStore: env.store,
			}, func(opts *UseOptions) error {
				opts.Cwd = func() (string, error) { return cwdDir, nil }
				return useRun(opts)
			})
			cmd.Flags().BoolP("help", "x", false, "")
			cmd.SetArgs(args)
			cmd.SetIn(&bytes.Buffer{})
			cmd.SetOut(&bytes.Buffer{})
			cmd.SetErr(&bytes.Buffer{})
			_, err := cmd.ExecuteC()
			return err
		}

		relLinkParent := "link" + string(filepath.Separator) + ".."
		require.NoError(t, execUse("bob", "--directory", relLinkParent, "--override-git-credential-helper"))
		canonParent, err := idstore.CanonicalizeScopePath(realParent)
		require.NoError(t, err)
		bindings, err := env.store.ListBindings()
		require.NoError(t, err)
		require.Len(t, bindings, 1)
		assert.Equal(t, canonParent, bindings[0].Path, "link/.. must resolve physically to real-parent, not cwd")

		require.NoError(t, execUse("--unset", "--directory", relLinkParent))
		bindings, err = env.store.ListBindings()
		require.NoError(t, err)
		assert.Empty(t, bindings)
	})

	t.Run("resolveDirectoryArg preserves absolute paths and relative symlink traversal", func(t *testing.T) {
		tmp := t.TempDir()
		gotAbs, err := resolveDirectoryArg(&UseOptions{
			Directory: tmp,
			Cwd:       func() (string, error) { return "/unused", nil },
		})
		require.NoError(t, err)
		assert.Equal(t, tmp, gotAbs)

		gotRel, err := resolveDirectoryArg(&UseOptions{
			Directory: filepath.Join("link", ".."),
			Cwd:       func() (string, error) { return tmp, nil },
		})
		require.NoError(t, err)
		assert.Equal(t, tmp+string(filepath.Separator)+filepath.Join("link", ".."), gotRel)
	})
}
