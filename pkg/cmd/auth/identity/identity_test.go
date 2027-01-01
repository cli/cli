package identity

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/cli/cli/v2/git"
	"github.com/cli/cli/v2/internal/authresolve"
	"github.com/cli/cli/v2/internal/config"
	"github.com/cli/cli/v2/internal/gh"
	idstore "github.com/cli/cli/v2/internal/identity"
	"github.com/cli/cli/v2/pkg/cmdutil"
	"github.com/cli/cli/v2/pkg/iostreams"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newTestStore(t *testing.T) (*idstore.Store, string) {
	t.Helper()
	git.IsolateConfig(t)
	tmp := t.TempDir()
	cfgDir := filepath.Join(tmp, "gh-config")
	globalGitCfg := filepath.Join(tmp, "global.gitconfig")
	gitPath, err := exec.LookPath("git")
	require.NoError(t, err)
	gc := &git.Client{GitPath: gitPath, GhPath: "/usr/local/bin/gh"}
	store := idstore.NewStore(idstore.StoreOptions{
		ConfigDir:       cfgDir,
		GhPath:          "/usr/local/bin/gh",
		GitClient:       gc,
		GlobalGitConfig: globalGitCfg,
	})
	return store, globalGitCfg
}

type testAccount struct {
	host   string
	user   string
	active bool
}

func newTestConfigWithAccounts(t *testing.T, accounts ...testAccount) gh.Config {
	t.Helper()
	cfg, _ := config.NewIsolatedTestConfig(t, "")
	activeByHost := map[string]string{}
	for _, acc := range accounts {
		_, err := cfg.Authentication().Login(acc.host, acc.user, "gho_token_"+acc.user, "https", false)
		require.NoError(t, err)
		if acc.active {
			activeByHost[acc.host] = acc.user
		}
	}
	for host, user := range activeByHost {
		require.NoError(t, cfg.Authentication().SwitchUser(host, user))
	}
	return cfg
}

func TestNewCmdIdentity(t *testing.T) {
	ios, _, _, _ := iostreams.Test()
	cmd := NewCmdIdentity(&cmdutil.Factory{IOStreams: ios})

	names := make([]string, 0, len(cmd.Commands()))
	for _, sub := range cmd.Commands() {
		names = append(names, sub.Name())
	}
	assert.ElementsMatch(t, []string{"create", "list", "view", "delete"}, names)
	assert.NotContains(t, names, "edit")
}

func TestLoggedInUsersForHostMergesCaseEquivalentKeys(t *testing.T) {
	cfg := newTestConfigWithAccounts(t,
		testAccount{host: "Enterprise.Internal", user: "alice"},
		testAccount{host: "Enterprise.Internal", user: "BOB"},
		testAccount{host: "enterprise.internal", user: "bob", active: true},
		testAccount{host: "enterprise.internal", user: "carol"},
	)

	users := authresolve.LoggedInUsersForHost(cfg.Authentication(), "enterprise.internal")
	assert.Equal(t, []string{"alice", "bob", "carol"}, users)
	assert.True(t, authresolve.IsAccountLoggedIn(cfg.Authentication(), "enterprise.internal", "alice"))
	assert.True(t, authresolve.IsAccountLoggedIn(cfg.Authentication(), "enterprise.internal", "bob"))
	assert.Equal(t, "bob", authresolve.ActiveUserForHost(cfg.Authentication(), "enterprise.internal"))
}

func TestCreateBindAndResolveMixedCaseHostKey(t *testing.T) {
	store, _ := newTestStore(t)
	cfg := newTestConfigWithAccounts(t,
		testAccount{host: "Enterprise.Internal", user: "alice"},
		testAccount{host: "enterprise.internal", user: "bob", active: true},
	)

	ios, _, _, _ := iostreams.Test()
	require.NoError(t, createRun(&CreateOptions{
		IO:       ios,
		Config:   func() (gh.Config, error) { return cfg, nil },
		Store:    store,
		Context:  t.Context(),
		Name:     "corp-alice",
		Hostname: "enterprise.internal",
		Account:  "alice",
	}))

	workDir := filepath.Join(t.TempDir(), "corp-work")
	require.NoError(t, os.MkdirAll(workDir, 0o755))
	require.NoError(t, store.SetBinding(t.Context(), idstore.Binding{
		Identity: "corp-alice",
		Host:     "enterprise.internal",
		Kind:     idstore.ScopeDirectory,
		Path:     workDir,
	}))

	gitPath, err := exec.LookPath("git")
	require.NoError(t, err)
	gc := &git.Client{GitPath: gitPath, GhPath: "/usr/local/bin/gh"}
	sp := idstore.NewScopeProvider(store, gc, func() (string, error) { return workDir, nil })

	resolver := authresolve.New(func() (gh.Config, error) { return cfg, nil })
	resolver.SetScopeProvider(sp)

	res, err := resolver.ResolveWithRefresh(t.Context(), authresolve.Target{Host: "enterprise.internal"})
	require.NoError(t, err)
	assert.Equal(t, "enterprise.internal", res.Host)
	assert.Equal(t, "alice", res.Account)
	assert.Equal(t, "corp-alice", res.Identity)
	assert.Equal(t, authresolve.SourceBindingDirectory, res.Source)
	assert.Equal(t, "gho_token_alice", res.Credential.Token)
}
