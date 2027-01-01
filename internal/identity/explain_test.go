package identity

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/cli/cli/v2/git"
	"github.com/cli/cli/v2/internal/config"
	"github.com/cli/cli/v2/internal/gh"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestExplainPrecedenceAndGitProvenance(t *testing.T) {
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not found in PATH")
	}

	ctx := context.Background()
	for _, k := range []string{"GH_TOKEN", "GITHUB_TOKEN", "GH_ENTERPRISE_TOKEN", "GITHUB_ENTERPRISE_TOKEN", "GH_ACCOUNT"} {
		t.Setenv(k, "")
	}
	store, tmp, globalGitCfg := newIsolatedTestStore(t)
	gc := &git.Client{GitPath: gitPath}

	// Build a directory hierarchy: work/team/app with a repository and ancestor directory bindings.
	workDir := filepath.Join(tmp, "work")
	teamDir := filepath.Join(workDir, "team")
	repoDir := filepath.Join(teamDir, "app")
	require.NoError(t, os.MkdirAll(repoDir, 0o755))
	runGit(t, gitPath, repoDir, "init", "-q")
	runGit(t, gitPath, repoDir, "remote", "add", "origin", "https://github.com/octo/app.git")

	cfg, _ := config.NewIsolatedTestConfig(t, "")
	_, err = cfg.Authentication().Login("github.com", "alice", "ALICE_SECRET_TOK", "https", false)
	require.NoError(t, err)
	_, err = cfg.Authentication().Login("github.com", "bob", "BOB_SECRET_TOK", "https", false)
	require.NoError(t, err)
	_, err = cfg.Authentication().Login("github.com", "carol", "CAROL_SECRET_TOK", "https", false)
	require.NoError(t, err)
	// Keep alice active.
	require.NoError(t, cfg.Authentication().SwitchUser("github.com", "alice"))

	_, err = store.CreateIdentity(ctx, Identity{Name: "work-id", Host: "github.com", Account: "alice"})
	require.NoError(t, err)
	_, err = store.CreateIdentity(ctx, Identity{Name: "team-id", Host: "github.com", Account: "carol"})
	require.NoError(t, err)
	_, err = store.CreateIdentity(ctx, Identity{Name: "repo-id", Host: "github.com", Account: "bob"})
	require.NoError(t, err)

	canonWork, err := CanonicalizeScopePath(workDir)
	require.NoError(t, err)
	canonTeam, err := CanonicalizeScopePath(teamDir)
	require.NoError(t, err)
	repoScope, err := ResolveRepoScope(ctx, gc, repoDir)
	require.NoError(t, err)

	require.NoError(t, store.SetBinding(ctx, Binding{Identity: "work-id", Host: "github.com", Kind: ScopeDirectory, Path: canonWork}))
	require.NoError(t, store.SetBinding(ctx, Binding{Identity: "team-id", Host: "github.com", Kind: ScopeDirectory, Path: canonTeam}))
	require.NoError(t, store.SetBinding(ctx, Binding{Identity: "repo-id", Host: "github.com", Kind: ScopeRepository, Path: repoScope.CommonDir}))

	noEnv := func(string) (string, bool) { return "", false }
	isolatedRemoteHosts := func(ctx context.Context, client *git.Client, dir string) ([]string, error) {
		return RepoRemoteHosts(ctx, client, dir, mapSSHTranslator{})
	}
	isolatedDetectSSH := func(ctx context.Context, client *git.Client, dir, host string) ([]SSHRemote, error) {
		return DetectSSHRemotes(ctx, client, dir, host, mapSSHTranslator{})
	}
	baseOpts := func(dir string) ExplainOptions {
		return ExplainOptions{
			Store:            store,
			AuthConfig:       cfg.Authentication(),
			GitClient:        gc,
			Cwd:              func() (string, error) { return dir, nil },
			EnvLookup:        noEnv,
			RepoRemoteHosts:  isolatedRemoteHosts,
			DetectSSHRemotes: isolatedDetectSSH,
		}
	}

	t.Run("repository binding wins with shadowed directory hierarchy and live git provenance", func(t *testing.T) {
		report, err := Explain(ctx, baseOpts(repoDir))
		require.NoError(t, err)

		assert.Equal(t, "github.com", report.Host)
		assert.Equal(t, string(ScopeRepository), report.Scope.Kind)
		assert.True(t, report.Scope.InRepo)
		assert.Equal(t, ExplainLevelRepositoryBinding, report.Effective.Source)
		assert.Equal(t, "bob", report.Effective.Account)
		assert.Equal(t, "repo-id", report.Effective.Identity)
		assert.Equal(t, ExplainStatusLoggedIn, report.Effective.Status)
		assert.Empty(t, report.Warnings)

		require.Len(t, report.Precedence, 6)
		assert.False(t, report.Precedence[0].Present)
		assert.False(t, report.Precedence[1].Present)
		assert.True(t, report.Precedence[2].Active)
		assert.Equal(t, "repo-id", report.Precedence[2].Identity)
		assert.True(t, report.Precedence[3].Present)
		assert.False(t, report.Precedence[3].Active)
		assert.Equal(t, "team-id", report.Precedence[3].Identity)
		require.Len(t, report.Precedence[3].ShadowedScopes, 1)
		assert.Equal(t, "work-id", report.Precedence[3].ShadowedScopes[0].Identity)
		assert.False(t, report.Precedence[4].Present)
		assert.Equal(t, ExplainLevelOwnerBinding, report.Precedence[4].Level)
		assert.True(t, report.Precedence[5].Present)
		assert.Equal(t, "alice", report.Precedence[5].Account)

		assert.True(t, report.Git.Available)
		assert.True(t, report.Git.AuthConfigIncluded)
		require.NotNil(t, report.Git.EffectiveUsername)
		assert.Equal(t, "bob", report.Git.EffectiveUsername.Value)
		assert.True(t, report.Git.EffectiveUsername.IsGH)
		require.NotEmpty(t, report.Git.CredentialHelpers)
		assert.Equal(t, "gh auth git-credential", report.Git.CredentialHelpers[0].Value)
		assert.True(t, report.Git.CredentialHelpers[0].IsGH)

		raw, err := json.Marshal(report)
		require.NoError(t, err)
		assert.NotContains(t, string(raw), "BOB_SECRET_TOK")
		assert.NotContains(t, string(raw), "ALICE_SECRET_TOK")
	})

	t.Run("GH_ACCOUNT overrides repository binding with warning", func(t *testing.T) {
		opts := baseOpts(repoDir)
		opts.EnvLookup = func(k string) (string, bool) {
			if k == "GH_ACCOUNT" {
				return "alice", true
			}
			return "", false
		}
		report, err := Explain(ctx, opts)
		require.NoError(t, err)

		assert.Equal(t, ExplainLevelInvocationOverride, report.Effective.Source)
		assert.Equal(t, "alice", report.Effective.Account)
		assert.Equal(t, ExplainStatusLoggedIn, report.Effective.Status)
		assert.True(t, report.Precedence[1].Active)
		assert.False(t, report.Precedence[2].Active)
		require.NotEmpty(t, report.Warnings)
		assert.Contains(t, report.Warnings[0], `GH_ACCOUNT "alice" overrides repository binding`)
	})

	t.Run("GH_TOKEN overrides GH_ACCOUNT and repository binding without leaking token value", func(t *testing.T) {
		t.Setenv("GH_TOKEN", "ghp_SUPER_SECRET_ENV_VALUE")
		opts := baseOpts(repoDir)
		opts.EnvLookup = func(k string) (string, bool) {
			if k == "GH_ACCOUNT" {
				return "alice", true
			}
			return "", false
		}
		report, err := Explain(ctx, opts)
		require.NoError(t, err)

		assert.Equal(t, ExplainLevelEnvToken, report.Effective.Source)
		assert.Equal(t, "GH_TOKEN", report.Effective.EnvVar)
		assert.Equal(t, ExplainStatusEnvToken, report.Effective.Status)
		assert.True(t, report.Precedence[0].Active)
		assert.False(t, report.Precedence[1].Active)
		assert.Equal(t, "overridden by GH_TOKEN", report.Precedence[1].Detail)

		raw, err := json.Marshal(report)
		require.NoError(t, err)
		assert.NotContains(t, string(raw), "ghp_SUPER_SECRET_ENV_VALUE")
	})

	t.Run("bound repo sanitizes helpers and URLs while warning about a differing HTTPS username", func(t *testing.T) {
		secretRepo := filepath.Join(tmp, "secret-repo")
		require.NoError(t, os.MkdirAll(secretRepo, 0o755))
		runGit(t, gitPath, secretRepo, "init", "-q")
		runGit(t, gitPath, secretRepo, "remote", "add", "origin", "https://ghp_REMOTE_USER_SECRET@github.com/octo/secret.git")
		runGit(t, gitPath, secretRepo, "remote", "add", "ssh-push", "ssh://user:SSH_SECRET_PASS@github.com/octo/secret.git")
		runGit(t, gitPath, secretRepo, "config", "--local", "credential.https://user:KEY_SECRET@github.com.helper", "!f() { echo password=INLINE_SHELL_SECRET; }; f")
		runGit(t, gitPath, secretRepo, "config", "--local", "credential.https://github.com.helper", "--token=FLAG_SECRET")

		secretScope, err := ResolveRepoScope(ctx, gc, secretRepo)
		require.NoError(t, err)
		require.NoError(t, store.SetBinding(ctx, Binding{Identity: "repo-id", Host: "github.com", Kind: ScopeRepository, Path: secretScope.CommonDir}))

		report, err := Explain(ctx, baseOpts(secretRepo))
		require.NoError(t, err)

		require.NotEmpty(t, report.Git.BlockingConflicts)
		for _, conflict := range report.Git.BlockingConflicts {
			assert.NotEqual(t, "remote.origin.url", conflict.Key)
		}
		require.Len(t, report.Git.SSHRemotes, 1)
		assert.Equal(t, "ssh://github.com/octo/secret.git", report.Git.SSHRemotes[0].URL)
		foundRemoteWarn := false
		for _, w := range report.Warnings {
			if strings.Contains(w, "binding takes precedence") {
				foundRemoteWarn = true
			}
		}
		assert.True(t, foundRemoteWarn, "expected advisory HTTPS username warning, got %v", report.Warnings)

		raw, err := json.Marshal(report)
		require.NoError(t, err)
		serialized := string(raw)
		assert.NotContains(t, serialized, "ghp_REMOTE_USER_SECRET")
		assert.NotContains(t, serialized, "SSH_SECRET_PASS")
		assert.NotContains(t, serialized, "KEY_SECRET")
		assert.NotContains(t, serialized, "INLINE_SHELL_SECRET")
		assert.NotContains(t, serialized, "FLAG_SECRET")

		// An invocation override suppresses the binding's advisory warning.
		overrideOpts := baseOpts(secretRepo)
		overrideOpts.EnvLookup = func(k string) (string, bool) {
			if k == "GH_ACCOUNT" {
				return "alice", true
			}
			return "", false
		}
		overrideReport, err := Explain(ctx, overrideOpts)
		require.NoError(t, err)
		for _, w := range overrideReport.Warnings {
			assert.NotContains(t, w, "binding takes precedence")
		}
	})

	t.Run("live git provenance handles username reset, path-scoped username, helper reset, and unbound repo", func(t *testing.T) {
		unboundRepo := filepath.Join(tmp, "unbound-prov-repo")
		require.NoError(t, os.MkdirAll(unboundRepo, 0o755))
		runGit(t, gitPath, unboundRepo, "init", "-q")
		runGit(t, gitPath, unboundRepo, "remote", "add", "origin", "https://github.com/octo/unbound.git")
		// Put path-scoped helper in global config BEFORE local host-wide empty reset
		// so the local host-wide reset executes after it in Git's declaration order.
		origGlobal, readErr := os.ReadFile(globalGitCfg)
		require.NoError(t, readErr)
		t.Cleanup(func() { _ = os.WriteFile(globalGitCfg, origGlobal, 0o600) })
		require.NoError(t, os.WriteFile(globalGitCfg, append(origGlobal, []byte("\n[credential \"https://github.com/org/special\"]\n\thelper = store\n")...), 0o600))
		runGit(t, gitPath, unboundRepo, "config", "--local", "credential.https://github.com.username", "alice")
		runGit(t, gitPath, unboundRepo, "config", "--local", "credential.https://github.com/org/special.username", "path-only")
		runGit(t, gitPath, unboundRepo, "config", "--local", "--add", "credential.https://github.com.helper", "")
		runGit(t, gitPath, unboundRepo, "config", "--local", "--add", "credential.https://github.com.helper", "osxkeychain")

		report, err := Explain(ctx, baseOpts(unboundRepo))
		require.NoError(t, err)
		assert.Empty(t, report.Git.BlockingConflicts, "unbound repo local username must not be mislabeled as blocking")
		require.NotNil(t, report.Git.EffectiveUsername)
		assert.Equal(t, "alice", report.Git.EffectiveUsername.Value)
		require.Len(t, report.Git.CredentialHelpers, 1)
		assert.Equal(t, "osxkeychain", report.Git.CredentialHelpers[0].Value)
		assert.Empty(t, report.Git.ConditionalHelpers, "host-wide empty reset must clear earlier conditional helpers too")

		// Unrelated path-scoped and user-scoped helpers stay out of active CredentialHelpers
		// and are surfaced separately in ConditionalHelpers (sanitized).
		runGit(t, gitPath, unboundRepo, "config", "--local", "credential.https://github.com/other-repo.helper", "store")
		runGit(t, gitPath, unboundRepo, "config", "--local", "credential.https://other:SECRET_U@github.com.helper", "cache")
		reportCond, err := Explain(ctx, baseOpts(unboundRepo))
		require.NoError(t, err)
		require.Len(t, reportCond.Git.CredentialHelpers, 1)
		assert.Equal(t, "osxkeychain", reportCond.Git.CredentialHelpers[0].Value)
		require.Len(t, reportCond.Git.ConditionalHelpers, 2)
		assert.Equal(t, "store", reportCond.Git.ConditionalHelpers[0].Value)
		assert.Equal(t, "cache", reportCond.Git.ConditionalHelpers[1].Value)
		assert.Equal(t, "credential.https://github.com.helper", reportCond.Git.ConditionalHelpers[1].Key)
		rawCond, err := json.Marshal(reportCond)
		require.NoError(t, err)
		assert.NotContains(t, string(rawCond), "SECRET_U")

		runGit(t, gitPath, unboundRepo, "config", "--local", "--add", "credential.https://github.com.username", "")
		reportCleared, err := Explain(ctx, baseOpts(unboundRepo))
		require.NoError(t, err)
		assert.Nil(t, reportCleared.Git.EffectiveUsername)
	})

	t.Run("read-only explain does not create identities.lock and works on read-only config dir", func(t *testing.T) {
		roStore, roTmp, _ := newIsolatedTestStore(t)
		roRepo := filepath.Join(roTmp, "ro-repo")
		require.NoError(t, os.MkdirAll(roRepo, 0o755))
		runGit(t, gitPath, roRepo, "init", "-q")
		runGit(t, gitPath, roRepo, "remote", "add", "origin", "https://github.com/octo/ro.git")

		_, err := roStore.CreateIdentity(ctx, Identity{Name: "ro-id", Host: "github.com", Account: "bob"})
		require.NoError(t, err)
		roScope, err := ResolveRepoScope(ctx, gc, roRepo)
		require.NoError(t, err)
		require.NoError(t, roStore.SetBinding(ctx, Binding{Identity: "ro-id", Host: "github.com", Kind: ScopeRepository, Path: roScope.CommonDir}))

		// Remove identities.lock and make config dir read-only (on Unix) to prove Explain never writes.
		lockFile := roStore.lockPath()
		require.NoError(t, os.Remove(lockFile))
		cfgDir := filepath.Dir(roStore.AuthConfigPath())
		if runtime.GOOS != "windows" {
			require.NoError(t, os.Chmod(cfgDir, 0o500))
			t.Cleanup(func() { _ = os.Chmod(cfgDir, 0o700) })
		}

		opts := baseOpts(roRepo)
		opts.Store = roStore
		report, err := Explain(ctx, opts)
		require.NoError(t, err)
		assert.Equal(t, ExplainLevelRepositoryBinding, report.Effective.Source)
		assert.Equal(t, "bob", report.Effective.Account)
		_, statLockErr := os.Stat(lockFile)
		assert.True(t, os.IsNotExist(statLockErr), "Explain must not create identities.lock")
	})

	t.Run("legacy token-only active credential without saved username resolves active_account tier", func(t *testing.T) {
		legacyCfg, _ := config.NewIsolatedTestConfig(t, "")
		legacyCfg.Set("github.com", "oauth_token", "LEGACY_TOK_NO_USER_SECRET")
		require.NoError(t, legacyCfg.Write())
		emptyStore, legacyTmp, _ := newIsolatedTestStore(t)
		plainDir := filepath.Join(legacyTmp, "plain")
		require.NoError(t, os.MkdirAll(plainDir, 0o755))

		opts := baseOpts(plainDir)
		opts.Store = emptyStore
		opts.AuthConfig = legacyCfg.Authentication()
		report, err := Explain(ctx, opts)
		require.NoError(t, err)
		assert.Equal(t, ExplainLevelActiveAccount, report.Effective.Source)
		assert.Empty(t, report.Effective.Account)
		assert.Equal(t, ExplainStatusLoggedIn, report.Effective.Status)
		assert.True(t, report.Precedence[5].Active)
		assert.Equal(t, "stored token (username unknown)", report.Precedence[5].Detail)
		assert.Empty(t, report.Warnings)

		raw, err := json.Marshal(report)
		require.NoError(t, err)
		assert.NotContains(t, string(raw), "LEGACY_TOK_NO_USER_SECRET")
	})

	t.Run("logged-out bound account warns with unset advice and does not fall back", func(t *testing.T) {
		loggedOutDir := filepath.Join(tmp, "logged-out-dir")
		require.NoError(t, os.MkdirAll(loggedOutDir, 0o755))
		_, err := store.CreateIdentity(ctx, Identity{Name: "gone-id", Host: "github.com", Account: "dave"})
		require.NoError(t, err)
		canonGone, err := CanonicalizeScopePath(loggedOutDir)
		require.NoError(t, err)
		require.NoError(t, store.SetBinding(ctx, Binding{Identity: "gone-id", Host: "github.com", Kind: ScopeDirectory, Path: canonGone}))

		report, err := Explain(ctx, baseOpts(loggedOutDir))
		require.NoError(t, err)

		assert.Equal(t, ExplainLevelDirectoryBinding, report.Effective.Source)
		assert.Equal(t, "dave", report.Effective.Account)
		assert.Equal(t, ExplainStatusLoggedOut, report.Effective.Status)
		require.NotEmpty(t, report.Warnings)
		assert.Contains(t, report.Warnings[0], "gh auth use --unset --directory")
		assert.Contains(t, report.Warnings[0], "gh auth login --hostname github.com")
	})

	t.Run("missing and corrupt identity files report safe warnings without leaking raw file content", func(t *testing.T) {
		corruptDir := filepath.Join(tmp, "corrupt-id-dir")
		require.NoError(t, os.MkdirAll(corruptDir, 0o755))
		_, err := store.CreateIdentity(ctx, Identity{Name: "corrupt-id", Host: "github.com", Account: "bob"})
		require.NoError(t, err)
		canonCorrupt, err := CanonicalizeScopePath(corruptDir)
		require.NoError(t, err)
		require.NoError(t, store.SetBinding(ctx, Binding{Identity: "corrupt-id", Host: "github.com", Kind: ScopeDirectory, Path: canonCorrupt}))
		require.NoError(t, os.WriteFile(store.IdentityPath("corrupt-id"), []byte("[broken RAW_CONFIG_SECRET_999\n"), 0o600))

		report, err := Explain(ctx, baseOpts(corruptDir))
		require.NoError(t, err)

		assert.Equal(t, ExplainLevelDirectoryBinding, report.Effective.Source)
		assert.Equal(t, "corrupt-id", report.Effective.Identity)
		assert.Equal(t, ExplainStatusMissingIdentity, report.Effective.Status)
		require.NotEmpty(t, report.Warnings)
		assert.Contains(t, report.Warnings[0], "invalid or unreadable identity config")
		assert.Contains(t, report.Warnings[0], "gh auth use --unset --directory")

		raw, err := json.Marshal(report)
		require.NoError(t, err)
		assert.NotContains(t, string(raw), "RAW_CONFIG_SECRET_999")
	})

	t.Run("corrupt auth.gitconfig preserves GH_TOKEN winner and fails closed when no override is set", func(t *testing.T) {
		badStore, badTmp, _ := newIsolatedTestStore(t)
		require.NoError(t, os.MkdirAll(filepath.Dir(badStore.AuthConfigPath()), 0o700))
		require.NoError(t, os.WriteFile(badStore.AuthConfigPath(), []byte("[broken AUTH_FILE_SECRET_888\n"), 0o600))

		plainDir := filepath.Join(badTmp, "plain")
		require.NoError(t, os.MkdirAll(plainDir, 0o755))

		opts := baseOpts(plainDir)
		opts.Store = badStore
		reportFailClosed, err := Explain(ctx, opts)
		require.NoError(t, err)
		assert.Equal(t, ExplainStatusError, reportFailClosed.Effective.Source)
		assert.Equal(t, ExplainStatusError, reportFailClosed.Effective.Status)
		rawFail, err := json.Marshal(reportFailClosed)
		require.NoError(t, err)
		assert.NotContains(t, string(rawFail), "AUTH_FILE_SECRET_888")

		t.Setenv("GH_TOKEN", "ghp_ENV_WINS_OVER_BAD_STORE")
		reportEnvWins, err := Explain(ctx, opts)
		require.NoError(t, err)
		assert.Equal(t, ExplainLevelEnvToken, reportEnvWins.Effective.Source)
		assert.Equal(t, "GH_TOKEN", reportEnvWins.Effective.EnvVar)
	})

	t.Run("malformed git config sanitizes UnavailableReason without echoing raw config text", func(t *testing.T) {
		badGitCfg := filepath.Join(tmp, "malformed.gitconfig")
		require.NoError(t, os.WriteFile(badGitCfg, []byte("[credential \"https://github.com\"\n\thelper = MALFORMED_GIT_CONFIG_SECRET_777\n"), 0o600))
		t.Setenv("GIT_CONFIG_GLOBAL", badGitCfg)

		plainDir := filepath.Join(tmp, "plain-bad-gitcfg")
		require.NoError(t, os.MkdirAll(plainDir, 0o755))

		emptyStore, _, _ := newIsolatedTestStore(t)
		t.Setenv("GIT_CONFIG_GLOBAL", badGitCfg)
		opts := baseOpts(plainDir)
		opts.Store = emptyStore
		report, err := Explain(ctx, opts)
		require.NoError(t, err)
		assert.False(t, report.Git.Available)
		assert.Equal(t, "git config could not be read; check your Git configuration", report.Git.UnavailableReason)

		raw, err := json.Marshal(report)
		require.NoError(t, err)
		assert.NotContains(t, string(raw), "MALFORMED_GIT_CONFIG_SECRET_777")
	})

	t.Run("bare repo discovers remote host and SSH remotes while remaining excluded from persistent bindings", func(t *testing.T) {
		bareDir := filepath.Join(workDir, "bare.git")
		require.NoError(t, os.MkdirAll(bareDir, 0o755))
		runGit(t, gitPath, bareDir, "init", "-q", "--bare")
		runGit(t, gitPath, bareDir, "remote", "add", "origin", "git@ghe.corp:octo/bare.git")

		bareReport, err := Explain(ctx, baseOpts(bareDir))
		require.NoError(t, err)
		assert.Equal(t, "ghe.corp", bareReport.Host)
		assert.Equal(t, "bare_repository", bareReport.Scope.Kind)
		assert.False(t, bareReport.Precedence[2].Present)
		assert.False(t, bareReport.Precedence[3].Present)
		require.Len(t, bareReport.Git.SSHRemotes, 1)
		assert.Equal(t, "git@ghe.corp:octo/bare.git", bareReport.Git.SSHRemotes[0].URL)
	})

	t.Run("host resolution preserves exact gist.github.com binding, maps unbound gist, rejects non-443 ports, and requires --hostname for multi-host repos", func(t *testing.T) {
		gistRepo := filepath.Join(tmp, "gist-repo")
		require.NoError(t, os.MkdirAll(gistRepo, 0o755))
		runGit(t, gitPath, gistRepo, "init", "-q")
		runGit(t, gitPath, gistRepo, "remote", "add", "origin", "https://gist.github.com/12345.git")

		gistReport, err := Explain(ctx, baseOpts(gistRepo))
		require.NoError(t, err)
		assert.Equal(t, "github.com", gistReport.Host)

		// With an exact-host gist.github.com binding on an UNRELATED repo, current gistRepo still maps to github.com.
		unrelatedGistRepo := filepath.Join(tmp, "unrelated-gist-repo")
		require.NoError(t, os.MkdirAll(unrelatedGistRepo, 0o755))
		runGit(t, gitPath, unrelatedGistRepo, "init", "-q")
		gistStore, _, _ := newIsolatedTestStore(t)
		_, err = gistStore.CreateIdentity(ctx, Identity{Name: "gist-id", Host: "gist.github.com", Account: "ghost"})
		require.NoError(t, err)
		unrelatedScope, err := ResolveRepoScope(ctx, gc, unrelatedGistRepo)
		require.NoError(t, err)
		require.NoError(t, gistStore.SetBinding(ctx, Binding{Identity: "gist-id", Host: "gist.github.com", Kind: ScopeRepository, Path: unrelatedScope.CommonDir}))
		unrelatedOpts := baseOpts(gistRepo)
		unrelatedOpts.Store = gistStore
		unrelatedReport, err := Explain(ctx, unrelatedOpts)
		require.NoError(t, err)
		assert.Equal(t, "github.com", unrelatedReport.Host)

		// When gistRepo itself is bound to gist.github.com (even logged out), gist.github.com is preserved.
		gistScope, err := ResolveRepoScope(ctx, gc, gistRepo)
		require.NoError(t, err)
		require.NoError(t, gistStore.SetBinding(ctx, Binding{Identity: "gist-id", Host: "gist.github.com", Kind: ScopeRepository, Path: gistScope.CommonDir}))
		gistBoundOpts := baseOpts(gistRepo)
		gistBoundOpts.Store = gistStore
		gistBoundReport, err := Explain(ctx, gistBoundOpts)
		require.NoError(t, err)
		assert.Equal(t, "gist.github.com", gistBoundReport.Host)
		assert.Equal(t, ExplainLevelRepositoryBinding, gistBoundReport.Effective.Source)
		assert.Equal(t, ExplainStatusLoggedOut, gistBoundReport.Effective.Status)

		// Exact logged-out gist.<tenant>.ghe.com binding is preserved while an unbound clone maps to <tenant>.ghe.com.
		gheGistRepo := filepath.Join(tmp, "ghe-gist-repo")
		require.NoError(t, os.MkdirAll(gheGistRepo, 0o755))
		runGit(t, gitPath, gheGistRepo, "init", "-q")
		runGit(t, gitPath, gheGistRepo, "remote", "add", "origin", "https://gist.acme.ghe.com/67890.git")
		unboundGHEReport, err := Explain(ctx, baseOpts(gheGistRepo))
		require.NoError(t, err)
		assert.Equal(t, "acme.ghe.com", unboundGHEReport.Host)

		_, err = gistStore.CreateIdentity(ctx, Identity{Name: "ghe-gist-id", Host: "gist.acme.ghe.com", Account: "ghost"})
		require.NoError(t, err)
		gheGistScope, err := ResolveRepoScope(ctx, gc, gheGistRepo)
		require.NoError(t, err)
		require.NoError(t, gistStore.SetBinding(ctx, Binding{Identity: "ghe-gist-id", Host: "gist.acme.ghe.com", Kind: ScopeRepository, Path: gheGistScope.CommonDir}))
		gheGistBoundOpts := baseOpts(gheGistRepo)
		gheGistBoundOpts.Store = gistStore
		gheGistBoundReport, err := Explain(ctx, gheGistBoundOpts)
		require.NoError(t, err)
		assert.Equal(t, "gist.acme.ghe.com", gheGistBoundReport.Host)
		assert.Equal(t, ExplainLevelRepositoryBinding, gheGistBoundReport.Effective.Source)
		assert.Equal(t, ExplainStatusLoggedOut, gheGistBoundReport.Effective.Status)

		portRepo := filepath.Join(tmp, "port-repo")
		require.NoError(t, os.MkdirAll(portRepo, 0o755))
		runGit(t, gitPath, portRepo, "init", "-q")
		runGit(t, gitPath, portRepo, "remote", "add", "origin", "https://corp.example:8443/octo/app.git")
		_, err = Explain(ctx, baseOpts(portRepo))
		require.Error(t, err)

		multiRepo := filepath.Join(tmp, "multi-repo")
		require.NoError(t, os.MkdirAll(multiRepo, 0o755))
		runGit(t, gitPath, multiRepo, "init", "-q")
		runGit(t, gitPath, multiRepo, "remote", "add", "origin", "https://github.com/octo/app.git")
		runGit(t, gitPath, multiRepo, "remote", "add", "corp", "https://ghe.corp/octo/app.git")
		_, err = Explain(ctx, baseOpts(multiRepo))
		require.ErrorContains(t, err, "--hostname")
	})

	t.Run("api_host is noted without gateway token and GH_ENTERPRISE_TOKEN wins directly without exposing value", func(t *testing.T) {
		entDir := filepath.Join(tmp, "ent-dir")
		require.NoError(t, os.MkdirAll(entDir, 0o755))
		cfg.Set("github.com", "api_host", "gateway.corp")

		optsNoEnv := baseOpts(entDir)
		optsNoEnv.Hostname = "gateway.corp"
		reportNoEnv, err := Explain(ctx, optsNoEnv)
		require.NoError(t, err)
		assert.Equal(t, "gateway.corp", reportNoEnv.Host)
		foundAPIHostNote := false
		for _, w := range reportNoEnv.Warnings {
			if strings.Contains(w, "api_host for github.com") {
				foundAPIHostNote = true
			}
		}
		assert.True(t, foundAPIHostNote, "expected api_host note when gateway has no token, got %v", reportNoEnv.Warnings)

		t.Setenv("GH_ENTERPRISE_TOKEN", "ghe_TOP_SECRET_TOKEN")
		opts := baseOpts(entDir)
		opts.Hostname = "gateway.corp"
		report, err := Explain(ctx, opts)
		require.NoError(t, err)
		assert.Equal(t, "gateway.corp", report.Host)
		assert.Equal(t, ExplainLevelEnvToken, report.Effective.Source)
		assert.Equal(t, "GH_ENTERPRISE_TOKEN", report.Effective.EnvVar)
		for _, w := range report.Warnings {
			assert.NotContains(t, w, "api_host for github.com", "gateway env token wins directly")
		}

		raw, err := json.Marshal(report)
		require.NoError(t, err)
		assert.NotContains(t, string(raw), "ghe_TOP_SECRET_TOKEN")
	})

	t.Run("unavailable git degrades to active account without bindings and fails closed when bindings exist", func(t *testing.T) {
		badGC := &git.Client{GitPath: filepath.Join(tmp, "no-such-git")}
		plainDir := filepath.Join(tmp, "plain-no-git")
		require.NoError(t, os.MkdirAll(plainDir, 0o755))

		boundBadOpts := baseOpts(plainDir)
		boundBadOpts.GitClient = badGC
		reportClosed, err := Explain(ctx, boundBadOpts)
		require.NoError(t, err)
		assert.False(t, reportClosed.Git.Available)
		assert.Equal(t, ExplainStatusError, reportClosed.Effective.Source)
		assert.Equal(t, ExplainStatusError, reportClosed.Effective.Status)

		emptyStore, _, _ := newIsolatedTestStore(t)
		emptyBadOpts := baseOpts(plainDir)
		emptyBadOpts.Store = emptyStore
		emptyBadOpts.GitClient = badGC
		reportOpen, err := Explain(ctx, emptyBadOpts)
		require.NoError(t, err)
		assert.False(t, reportOpen.Git.Available)
		assert.Equal(t, ExplainLevelActiveAccount, reportOpen.Effective.Source)
		assert.Equal(t, "alice", reportOpen.Effective.Account)
	})

	_, statErr := os.Stat(globalGitCfg)
	require.NoError(t, statErr)
}

func TestSanitizeRemoteURLAndCredentialKey(t *testing.T) {
	urlTests := []struct {
		in   string
		want string
	}{
		{in: "https://github.com/octo/repo.git", want: "https://github.com/octo/repo.git"},
		{in: "https://ghp_SECRET@github.com/octo/repo.git", want: "https://github.com/octo/repo.git"},
		{in: "https://alice:pass@github.com/octo/repo.git?foo=bar#frag", want: "https://github.com/octo/repo.git"},
		{in: "ssh://git@ssh.github.com:443/octo/repo.git", want: "ssh://git@ssh.github.com:443/octo/repo.git"},
		{in: "ssh://user:pass@github.com/octo/repo.git", want: "ssh://github.com/octo/repo.git"},
		{in: "ssh://ghp_SECRET@github.com/octo/repo.git", want: "ssh://github.com/octo/repo.git"},
		{in: "git@github.com:octo/repo.git", want: "git@github.com:octo/repo.git"},
		{in: "git@github.com:org/repo@v2.git", want: "git@github.com:org/repo@v2.git"},
		{in: "git@SECRET@github.com:org/repo.git", want: "github.com:org/repo.git"},
		{in: "user:p@ss@github.com:org/repo.git", want: "github.com:org/repo.git"},
		{in: "git@github.com:org/repo.git?token=secret#frag", want: "git@github.com:org/repo.git"},
		{in: "user:pass@github.com:org/repo.git?tok=1#sec", want: "github.com:org/repo.git"},
		{in: "ghp_SECRET@github.com:octo/repo.git", want: "github.com:octo/repo.git"},
	}
	for _, tt := range urlTests {
		assert.Equal(t, tt.want, SanitizeRemoteURL(tt.in), tt.in)
	}

	assert.Equal(t, "credential.https://github.com.helper", SanitizeCredentialKey("credential.https://github.com#secret.helper"))
	assert.Equal(t, "credential.https://github.com.helper", SanitizeCredentialKey("credential.https://user:pass@github.com?q=1#frag.helper"))
}

func TestCheckCredentialExpiryWarning(t *testing.T) {
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	past := now.Add(-time.Hour)
	future := now.Add(time.Hour)

	t.Run("access valid and refresh expired emits future renewal notice", func(t *testing.T) {
		msg := checkCredentialExpiryWarning("github.com", "bob", gh.Credential{
			Token:                 "tok",
			RefreshToken:          "rtok",
			ExpiresAt:             &future,
			RefreshTokenExpiresAt: &past,
		}, now)
		assert.Contains(t, msg, "refresh token for github.com account bob has expired")
		assert.Contains(t, msg, "current access token is still valid")
		assert.NotContains(t, msg, "the token for github.com account bob has expired")
	})

	t.Run("access expired and refresh expired emits expired token error", func(t *testing.T) {
		msg := checkCredentialExpiryWarning("github.com", "bob", gh.Credential{
			Token:                 "tok",
			RefreshToken:          "rtok",
			ExpiresAt:             &past,
			RefreshTokenExpiresAt: &past,
		}, now)
		assert.Contains(t, msg, "the token for github.com account bob has expired")
		assert.Contains(t, msg, "gh auth login --hostname github.com")
	})

	t.Run("access expired and non-refreshable emits expired token error", func(t *testing.T) {
		msg := checkCredentialExpiryWarning("github.com", "bob", gh.Credential{
			Token:     "tok",
			ExpiresAt: &past,
		}, now)
		assert.Contains(t, msg, "the token for github.com account bob has expired")
	})

	t.Run("access expired and refresh valid emits no warning", func(t *testing.T) {
		msg := checkCredentialExpiryWarning("github.com", "bob", gh.Credential{
			Token:                 "tok",
			RefreshToken:          "rtok",
			ExpiresAt:             &past,
			RefreshTokenExpiresAt: &future,
		}, now)
		assert.Empty(t, msg)
	})

	t.Run("access valid and refresh valid emits no warning", func(t *testing.T) {
		msg := checkCredentialExpiryWarning("github.com", "bob", gh.Credential{
			Token:                 "tok",
			RefreshToken:          "rtok",
			ExpiresAt:             &future,
			RefreshTokenExpiresAt: &future,
		}, now)
		assert.Empty(t, msg)
	})
}

func TestExplainBlockingConflictsPluralizationAndActiveUserExpiry(t *testing.T) {
	t.Run("multiple blocking conflicts pluralize cleanly", func(t *testing.T) {
		gitPath, err := exec.LookPath("git")
		require.NoError(t, err)
		git.IsolateConfig(t)
		ctx := t.Context()
		tmp := t.TempDir()
		cfgDir := filepath.Join(tmp, "gh-config")
		globalGitCfg := filepath.Join(tmp, "global.gitconfig")
		gc := &git.Client{GitPath: gitPath, GhPath: "/usr/local/bin/gh"}
		store := NewStore(StoreOptions{
			ConfigDir:       cfgDir,
			GhPath:          "/usr/local/bin/gh",
			GitClient:       gc,
			GlobalGitConfig: globalGitCfg,
		})
		cfg, _ := config.NewIsolatedTestConfig(t, "")
		_, err = cfg.Authentication().Login("github.com", "bob", "BOB_TOK", "https", false)
		require.NoError(t, err)

		repoDir := filepath.Join(tmp, "repo")
		require.NoError(t, os.MkdirAll(repoDir, 0o755))
		runGit(t, gitPath, repoDir, "init", "-q")
		runGit(t, gitPath, repoDir, "remote", "add", "origin", "https://github.com/octo/app.git")
		_, err = store.CreateIdentity(ctx, Identity{Name: "work", Host: "github.com", Account: "bob"})
		require.NoError(t, err)
		rs, err := ResolveRepoScope(ctx, gc, repoDir)
		require.NoError(t, err)
		require.NoError(t, store.SetBinding(ctx, Binding{Identity: "work", Host: "github.com", Kind: ScopeRepository, Path: rs.CommonDir}))

		runGit(t, gitPath, repoDir, "config", "--local", "credential.https://github.com.helper", "store")
		runGit(t, gitPath, repoDir, "config", "--local", "credential.https://github.com.username", "wrong-user")

		report, err := Explain(ctx, ExplainOptions{
			Store:      store,
			AuthConfig: cfg.Authentication(),
			GitClient:  gc,
			Cwd:        func() (string, error) { return repoDir, nil },
			EnvLookup:  func(string) (string, bool) { return "", false },
			RepoRemoteHosts: func(ctx context.Context, gc *git.Client, dir string) ([]string, error) {
				return RepoRemoteHosts(ctx, gc, dir, mapSSHTranslator{})
			},
			DetectSSHRemotes: func(ctx context.Context, gc *git.Client, dir, host string) ([]SSHRemote, error) {
				return DetectSSHRemotes(ctx, gc, dir, host, mapSSHTranslator{})
			},
		})
		require.NoError(t, err)
		assert.Len(t, report.Git.BlockingConflicts, 2)
		assert.Contains(t, strings.Join(report.Warnings, "\n"), "2 blocking conflicts found")
	})

	t.Run("expired refreshable active user on gist.github.com is not masked by github.com plaintext token", func(t *testing.T) {
		cfg, _ := config.NewIsolatedTestConfig(t, "")
		_, err := cfg.Authentication().Login("github.com", "alice", "PLAIN_GH_TOK", "https", false)
		require.NoError(t, err)
		past := time.Now().Add(-time.Hour)
		_, err = cfg.Authentication().LoginRefreshable("gist.github.com", "gist-user", gh.Credential{
			Token:                 "EXPIRED_GIST_TOK",
			RefreshToken:          "EXPIRED_GIST_RT",
			ExpiresAt:             &past,
			RefreshTokenExpiresAt: &past,
		}, "https", false)
		require.NoError(t, err)

		msg := verifyEffectiveCredentialReadOnly(cfg.Authentication(), "gist.github.com", ExplainEffective{
			Source:  ExplainLevelActiveAccount,
			Account: "gist-user",
			Status:  ExplainStatusLoggedIn,
		})
		assert.Contains(t, msg, "the token for gist.github.com account gist-user has expired")
	})
}

func TestExplainGitAttributionProvenance(t *testing.T) {
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not found in PATH")
	}

	ctx := t.Context()
	for _, k := range []string{"GH_TOKEN", "GITHUB_TOKEN", "GH_ENTERPRISE_TOKEN", "GITHUB_ENTERPRISE_TOKEN", "GH_ACCOUNT"} {
		t.Setenv(k, "")
	}
	store, root, globalGitCfg := newIsolatedTestStore(t)
	require.NoError(t, os.WriteFile(globalGitCfg, []byte("[user]\n\tname = Global User\n\temail = global@example.com\n"), 0o600))

	gc := &git.Client{GitPath: gitPath, GhPath: "/usr/local/bin/gh"}
	cfg, _ := config.NewIsolatedTestConfig(t, "")
	_, err = cfg.Authentication().Login("github.com", "alice", "gho_alice", "https", false)
	require.NoError(t, err)
	_, err = cfg.Authentication().Login("github.com", "bob", "gho_bob", "https", false)
	require.NoError(t, err)
	require.NoError(t, cfg.Authentication().SwitchUser("github.com", "alice"))

	unboundRepo := filepath.Join(root, "unbound")
	boundRepo := filepath.Join(root, "bound")
	emailOnlyRepo := filepath.Join(root, "email-only")
	for _, d := range []string{unboundRepo, boundRepo, emailOnlyRepo} {
		require.NoError(t, os.MkdirAll(d, 0o755))
		runGit(t, gitPath, d, "init", "-q")
		runGit(t, gitPath, d, "remote", "add", "origin", "https://github.com/octo/app.git")
	}

	_, err = store.CreateIdentity(ctx, Identity{
		Name:     "work",
		Host:     "github.com",
		Account:  "bob",
		GitName:  "Ada Lovelace",
		GitEmail: "ada@corp.example",
	})
	require.NoError(t, err)
	_, err = store.CreateIdentity(ctx, Identity{
		Name:     "email-only",
		Host:     "github.com",
		Account:  "bob",
		GitEmail: "team@corp.example",
	})
	require.NoError(t, err)

	boundScope, err := ResolveRepoScope(ctx, gc, boundRepo)
	require.NoError(t, err)
	require.NoError(t, store.SetBinding(ctx, Binding{
		Identity: "work",
		Host:     "github.com",
		Kind:     ScopeRepository,
		Path:     boundScope.CommonDir,
	}))

	emailScope, err := ResolveRepoScope(ctx, gc, emailOnlyRepo)
	require.NoError(t, err)
	require.NoError(t, store.SetBinding(ctx, Binding{
		Identity: "email-only",
		Host:     "github.com",
		Kind:     ScopeRepository,
		Path:     emailScope.CommonDir,
	}))

	makeOpts := func(dir string, env map[string]string) ExplainOptions {
		return ExplainOptions{
			Store:      store,
			AuthConfig: cfg.Authentication(),
			GitClient:  gc,
			Cwd:        func() (string, error) { return dir, nil },
			EnvLookup: func(k string) (string, bool) {
				v, ok := env[k]
				return v, ok
			},
			RepoRemoteHosts: func(ctx context.Context, client *git.Client, d string) ([]string, error) {
				return RepoRemoteHosts(ctx, client, d, mapSSHTranslator{})
			},
			DetectSSHRemotes: func(ctx context.Context, client *git.Client, d, h string) ([]SSHRemote, error) {
				return DetectSSHRemotes(ctx, client, d, h, mapSSHTranslator{})
			},
		}
	}

	t.Run("unbound repo omits user.name and user.email provenance", func(t *testing.T) {
		report, err := Explain(ctx, makeOpts(unboundRepo, nil))
		require.NoError(t, err)
		assert.Nil(t, report.Git.UserName)
		assert.Nil(t, report.Git.UserEmail)
		assert.Empty(t, report.Warnings)

		rawJSON, err := json.Marshal(report.Git)
		require.NoError(t, err)
		assert.NotContains(t, string(rawJSON), `"userName"`)
		assert.NotContains(t, string(rawJSON), `"userEmail"`)
	})

	t.Run("bound identity with attribution reports managed user.name and user.email", func(t *testing.T) {
		report, err := Explain(ctx, makeOpts(boundRepo, nil))
		require.NoError(t, err)
		require.NotNil(t, report.Git.UserName)
		require.NotNil(t, report.Git.UserEmail)
		assert.Equal(t, "Ada Lovelace", report.Git.UserName.Value)
		assert.Equal(t, "global", report.Git.UserName.Scope)
		assert.True(t, report.Git.UserName.IsGH)
		assert.Equal(t, "ada@corp.example", report.Git.UserEmail.Value)
		assert.Equal(t, "global", report.Git.UserEmail.Scope)
		assert.True(t, report.Git.UserEmail.IsGH)
		assert.Empty(t, report.Warnings)

		rawJSON, err := json.Marshal(report.Git)
		require.NoError(t, err)
		assert.Contains(t, string(rawJSON), `"userName":{`)
		assert.Contains(t, string(rawJSON), `"userEmail":{`)
	})

	t.Run("bound identity with email only populates only userEmail without warning", func(t *testing.T) {
		report, err := Explain(ctx, makeOpts(emailOnlyRepo, nil))
		require.NoError(t, err)
		assert.Nil(t, report.Git.UserName)
		require.NotNil(t, report.Git.UserEmail)
		assert.Equal(t, "team@corp.example", report.Git.UserEmail.Value)
		assert.True(t, report.Git.UserEmail.IsGH)
		assert.Empty(t, report.Warnings)
	})

	t.Run("bound directory outside a Git repo avoids false global override warnings while still checking include", func(t *testing.T) {
		boundDir := filepath.Join(root, "bound-dir")
		require.NoError(t, os.MkdirAll(boundDir, 0o755))
		require.NoError(t, store.SetBinding(ctx, Binding{
			Identity: "work",
			Host:     "github.com",
			Kind:     ScopeDirectory,
			Path:     boundDir,
		}))

		report, err := Explain(ctx, makeOpts(boundDir, nil))
		require.NoError(t, err)
		assert.Equal(t, string(ScopeDirectory), report.Scope.Kind)
		assert.Nil(t, report.Git.UserName)
		assert.Nil(t, report.Git.UserEmail)
		assert.Empty(t, report.Warnings)

		// Remove global include temporarily and confirm missing-include warning still fires outside a repo.
		savedGlobal, err := os.ReadFile(globalGitCfg)
		require.NoError(t, err)
		t.Cleanup(func() {
			require.NoError(t, os.WriteFile(globalGitCfg, savedGlobal, 0o600))
		})
		require.NoError(t, os.WriteFile(globalGitCfg, []byte("[user]\n\tname = Global User\n\temail = global@example.com\n"), 0o600))

		reportNoInc, err := Explain(ctx, makeOpts(boundDir, nil))
		require.NoError(t, err)
		assert.False(t, reportNoInc.Git.AuthConfigIncluded)
		assert.Contains(t, strings.Join(reportNoInc.Warnings, "\n"), "not included in global Git config")
	})

	t.Run("inherited attribution from another managed identity is reported and warned", func(t *testing.T) {
		nestedDir := filepath.Join(root, "attributed-parent")
		nestedRepo := filepath.Join(nestedDir, "plain-child")
		require.NoError(t, os.MkdirAll(nestedRepo, 0o755))
		runGit(t, gitPath, nestedRepo, "init", "-q")
		runGit(t, gitPath, nestedRepo, "remote", "add", "origin", "https://github.com/octo/child.git")

		_, err := store.CreateIdentity(ctx, Identity{
			Name:    "plain-child",
			Host:    "github.com",
			Account: "alice",
		})
		require.NoError(t, err)
		require.NoError(t, store.SetBinding(ctx, Binding{
			Identity: "work",
			Host:     "github.com",
			Kind:     ScopeDirectory,
			Path:     nestedDir,
		}))
		childScope, err := ResolveRepoScope(ctx, gc, nestedRepo)
		require.NoError(t, err)
		require.NoError(t, store.SetBinding(ctx, Binding{
			Identity: "plain-child",
			Host:     "github.com",
			Kind:     ScopeRepository,
			Path:     childScope.CommonDir,
		}))

		report, err := Explain(ctx, makeOpts(nestedRepo, nil))
		require.NoError(t, err)
		assert.Equal(t, "plain-child", report.Effective.Identity)
		require.NotNil(t, report.Git.UserName)
		require.NotNil(t, report.Git.UserEmail)
		assert.Equal(t, "Ada Lovelace", report.Git.UserName.Value)
		assert.True(t, report.Git.UserName.IsGH)
		assert.Equal(t, "ada@corp.example", report.Git.UserEmail.Value)
		assert.True(t, report.Git.UserEmail.IsGH)

		joined := strings.Join(report.Warnings, "\n")
		assert.Contains(t, joined, "Git user.name is inherited from managed identity config")
		assert.Contains(t, joined, "Git user.email is inherited from managed identity config")
		assert.Contains(t, joined, "work.gitconfig")

		// Inherited attribution overridden by local user.email, author.email, and GIT_AUTHOR_EMAIL.
		runGit(t, gitPath, nestedRepo, "config", "--local", "user.email", "local@override.example")
		runGit(t, gitPath, nestedRepo, "config", "--local", "author.email", "author@override.example")
		t.Cleanup(func() {
			runGit(t, gitPath, nestedRepo, "config", "--local", "--unset", "user.email")
			runGit(t, gitPath, nestedRepo, "config", "--local", "--unset", "author.email")
		})

		overridden, err := Explain(ctx, makeOpts(nestedRepo, map[string]string{
			"GIT_AUTHOR_EMAIL": "SECRET_INHERITED_ENV@example.com",
		}))
		require.NoError(t, err)
		require.NotNil(t, overridden.Git.UserName)
		assert.Equal(t, "Ada Lovelace", overridden.Git.UserName.Value)
		require.NotNil(t, overridden.Git.UserEmail)
		assert.Equal(t, "local@override.example", overridden.Git.UserEmail.Value)
		assert.Equal(t, "local", overridden.Git.UserEmail.Scope)
		assert.False(t, overridden.Git.UserEmail.IsGH)

		ovWarnings := strings.Join(overridden.Warnings, "\n")
		assert.Contains(t, ovWarnings, "Git user.email from [local]")
		assert.Contains(t, ovWarnings, "overrides inherited managed identity config")
		assert.Contains(t, ovWarnings, "Git author.email from [local]")
		assert.Contains(t, ovWarnings, "GIT_AUTHOR_EMAIL is set in the environment and overrides inherited managed identity config")
		assert.Contains(t, ovWarnings, "work.gitconfig")
		assert.NotContains(t, ovWarnings, "SECRET_INHERITED_ENV")
	})

	t.Run("identical cross-host attribution on same repo emits no override warning", func(t *testing.T) {
		crossRepo := filepath.Join(root, "cross-host-repo")
		require.NoError(t, os.MkdirAll(crossRepo, 0o755))
		runGit(t, gitPath, crossRepo, "init", "-q")
		runGit(t, gitPath, crossRepo, "remote", "add", "origin", "https://github.com/octo/shared.git")

		_, err := cfg.Authentication().Login("z-enterprise.internal", "bob-corp", "gho_bob_corp", "https", false)
		require.NoError(t, err)
		_, err = store.CreateIdentity(ctx, Identity{
			Name:     "z-corp-same",
			Host:     "z-enterprise.internal",
			Account:  "bob-corp",
			GitName:  "Ada Lovelace",
			GitEmail: "ada@corp.example",
		})
		require.NoError(t, err)

		crossScope, err := ResolveRepoScope(ctx, gc, crossRepo)
		require.NoError(t, err)
		require.NoError(t, store.SetBinding(ctx, Binding{
			Identity: "work",
			Host:     "github.com",
			Kind:     ScopeRepository,
			Path:     crossScope.CommonDir,
		}))
		require.NoError(t, store.SetBinding(ctx, Binding{
			Identity: "z-corp-same",
			Host:     "z-enterprise.internal",
			Kind:     ScopeRepository,
			Path:     crossScope.CommonDir,
		}))

		// z-enterprise.internal sorts after github.com, so z-corp-same.gitconfig is included last.
		// Explain for github.com keeps the actual origin (z-corp-same.gitconfig) and emits no warning.
		report, err := Explain(ctx, makeOpts(crossRepo, nil))
		require.NoError(t, err)
		assert.Equal(t, "work", report.Effective.Identity)
		require.NotNil(t, report.Git.UserName)
		require.NotNil(t, report.Git.UserEmail)
		assert.Equal(t, "Ada Lovelace", report.Git.UserName.Value)
		assert.Equal(t, "ada@corp.example", report.Git.UserEmail.Value)
		assert.True(t, report.Git.UserName.IsGH)
		assert.Contains(t, report.Git.UserName.Origin, "z-corp-same.gitconfig")
		assert.Empty(t, report.Warnings)
	})

	t.Run("local config, author/committer keys, explicit empty value, and env presence overrides warn without leaking values", func(t *testing.T) {
		runGit(t, gitPath, boundRepo, "config", "--local", "user.name", "")
		runGit(t, gitPath, boundRepo, "config", "--local", "author.name", "Author Override")
		runGit(t, gitPath, boundRepo, "config", "--local", "committer.email", "committer@override.example")
		t.Cleanup(func() {
			runGit(t, gitPath, boundRepo, "config", "--local", "--unset", "user.name")
			runGit(t, gitPath, boundRepo, "config", "--local", "--unset", "author.name")
			runGit(t, gitPath, boundRepo, "config", "--local", "--unset", "committer.email")
		})

		report, err := Explain(ctx, makeOpts(boundRepo, map[string]string{
			"GIT_AUTHOR_NAME":     "",
			"GIT_AUTHOR_EMAIL":    "SECRET_ENV_VALUE@example.com",
			"GIT_COMMITTER_EMAIL": "OTHER_SECRET@example.com",
		}))
		require.NoError(t, err)
		require.NotNil(t, report.Git.UserName)
		assert.Equal(t, "", report.Git.UserName.Value)
		assert.Equal(t, "local", report.Git.UserName.Scope)
		assert.False(t, report.Git.UserName.IsGH)

		joined := strings.Join(report.Warnings, "\n")
		assert.Contains(t, joined, `Git user.name is explicitly empty in [local]`)
		assert.Contains(t, joined, `Git author.name from [local]`)
		assert.Contains(t, joined, `Git committer.email from [local]`)
		assert.Contains(t, joined, `GIT_AUTHOR_NAME is set in the environment and overrides identity "work" Git user.name attribution`)
		assert.Contains(t, joined, `GIT_AUTHOR_EMAIL, GIT_COMMITTER_EMAIL are set in the environment and override identity "work" Git user.email attribution`)
		assert.NotContains(t, joined, "SECRET_ENV_VALUE")
		assert.NotContains(t, joined, "OTHER_SECRET")
	})

	t.Run("command scope override redacts value while reporting command origin and warning", func(t *testing.T) {
		t.Setenv("GIT_CONFIG_PARAMETERS", "'user.email=SECRET_CMD_EMAIL@override.example'")
		report, err := Explain(ctx, makeOpts(boundRepo, nil))
		require.NoError(t, err)
		require.NotNil(t, report.Git.UserEmail)
		assert.Equal(t, "", report.Git.UserEmail.Value)
		assert.Equal(t, "command", report.Git.UserEmail.Scope)
		assert.False(t, report.Git.UserEmail.IsGH)
		assert.Contains(t, strings.Join(report.Warnings, "\n"), `Git user.email from [command]`)

		rawJSON, err := json.Marshal(report)
		require.NoError(t, err)
		assert.NotContains(t, string(rawJSON), "SECRET_CMD_EMAIL")
	})

	t.Run("worktree scope override reports worktree origin and warns", func(t *testing.T) {
		runGit(t, gitPath, boundRepo, "commit", "--allow-empty", "-m", "init")
		wtDir := filepath.Join(root, "bound-wt")
		runGit(t, gitPath, boundRepo, "worktree", "add", "-b", "wt-branch", wtDir)
		runGit(t, gitPath, boundRepo, "config", "extensions.worktreeConfig", "true")
		runGit(t, gitPath, wtDir, "config", "--worktree", "user.email", "wt@override.example")

		report, err := Explain(ctx, makeOpts(wtDir, nil))
		require.NoError(t, err)
		require.NotNil(t, report.Git.UserEmail)
		assert.Equal(t, "wt@override.example", report.Git.UserEmail.Value)
		assert.Equal(t, "worktree", report.Git.UserEmail.Scope)
		assert.False(t, report.Git.UserEmail.IsGH)
		assert.Contains(t, strings.Join(report.Warnings, "\n"), `Git user.email from [worktree]`)
	})
}

func TestExplainOwnerBindingAndAmbiguity(t *testing.T) {
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not found in PATH")
	}
	ctx := t.Context()
	for _, k := range []string{"GH_TOKEN", "GITHUB_TOKEN", "GH_ENTERPRISE_TOKEN", "GITHUB_ENTERPRISE_TOKEN", "GH_ACCOUNT"} {
		t.Setenv(k, "")
	}

	store, root, _ := newIsolatedTestStore(t)
	gc := &git.Client{GitPath: gitPath, GhPath: "/usr/local/bin/gh"}
	cfg, _ := config.NewIsolatedTestConfig(t, "")
	_, err = cfg.Authentication().Login("github.com", "alice", "gho_alice", "https", false)
	require.NoError(t, err)
	_, err = cfg.Authentication().Login("github.com", "bob", "gho_bob", "https", false)
	require.NoError(t, err)
	_, err = cfg.Authentication().Login("github.com", "carol", "gho_carol", "https", false)
	require.NoError(t, err)
	require.NoError(t, cfg.Authentication().SwitchUser("github.com", "alice"))

	_, err = store.CreateIdentity(ctx, Identity{Name: "acme-bob", Host: "github.com", Account: "bob", GitName: "Bob Acme", GitEmail: "bob@acme.example"})
	require.NoError(t, err)
	_, err = store.CreateIdentity(ctx, Identity{Name: "beta-carol", Host: "github.com", Account: "carol"})
	require.NoError(t, err)
	require.NoError(t, store.SetBinding(ctx, Binding{Identity: "acme-bob", Host: "github.com", Kind: ScopeOwner, Path: "acme"}))
	require.NoError(t, store.SetBinding(ctx, Binding{Identity: "beta-carol", Host: "github.com", Kind: ScopeOwner, Path: "beta"}))

	plainDir := filepath.Join(root, "plain")
	acmeRepo := filepath.Join(root, "acme-repo")
	ambigRepo := filepath.Join(root, "ambig-repo")
	for _, d := range []string{plainDir, acmeRepo, ambigRepo} {
		require.NoError(t, os.MkdirAll(d, 0o755))
	}
	runGit(t, gitPath, acmeRepo, "init", "-q")
	runGit(t, gitPath, acmeRepo, "remote", "add", "origin", "https://github.com/AcMe/app.git")
	runGit(t, gitPath, ambigRepo, "init", "-q")
	runGit(t, gitPath, ambigRepo, "remote", "add", "origin", "https://github.com/acme/app.git")
	runGit(t, gitPath, ambigRepo, "remote", "add", "upstream", "https://github.com/beta/app.git")

	makeOpts := func(dir, owner string) ExplainOptions {
		return ExplainOptions{
			Store:      store,
			AuthConfig: cfg.Authentication(),
			GitClient:  gc,
			Cwd:        func() (string, error) { return dir, nil },
			Owner:      owner,
			EnvLookup:  func(string) (string, bool) { return "", false },
			RepoRemoteHosts: func(ctx context.Context, client *git.Client, d string) ([]string, error) {
				return RepoRemoteHosts(ctx, client, d, mapSSHTranslator{})
			},
			DetectSSHRemotes: func(ctx context.Context, client *git.Client, d, h string) ([]SSHRemote, error) {
				return DetectSSHRemotes(ctx, client, d, h, mapSSHTranslator{})
			},
		}
	}

	t.Run("owner binding wins in acme repo with useHttpPath and attribution provenance and no host-wide username", func(t *testing.T) {
		report, err := Explain(ctx, makeOpts(acmeRepo, ""))
		require.NoError(t, err)
		assert.Equal(t, ExplainLevelOwnerBinding, report.Effective.Source)
		assert.Equal(t, "acme-bob", report.Effective.Identity)
		assert.Equal(t, "bob", report.Effective.Account)
		assert.Equal(t, "acme", report.Effective.ScopePath)
		require.Len(t, report.Precedence, 6)
		assert.True(t, report.Precedence[4].Active)
		assert.Nil(t, report.Git.EffectiveUsername)
		require.NotNil(t, report.Git.UseHTTPPath)
		assert.Equal(t, "true", report.Git.UseHTTPPath.Value)
		assert.True(t, report.Git.UseHTTPPath.IsGH)
		assert.Contains(t, filepath.ToSlash(report.Git.UseHTTPPath.Origin), "/credentials/owners/github.com.gitconfig")
		require.NotNil(t, report.Git.UserName)
		assert.Equal(t, "Bob Acme", report.Git.UserName.Value)
		assert.True(t, report.Git.UserName.IsGH)
		assert.Contains(t, filepath.ToSlash(report.Git.UserName.Origin), "/identities/attribution/acme-bob.gitconfig")
		assert.Empty(t, report.Warnings)
	})

	t.Run("owner binding applies in submodules matching Git hasconfig", func(t *testing.T) {
		subSrc := filepath.Join(root, "sub-src")
		require.NoError(t, os.MkdirAll(subSrc, 0o755))
		runGit(t, gitPath, subSrc, "init", "-q")
		runGit(t, gitPath, subSrc, "config", "user.name", "Test")
		runGit(t, gitPath, subSrc, "config", "user.email", "test@example.com")
		runGit(t, gitPath, subSrc, "commit", "--allow-empty", "-m", "init")

		superDir := filepath.Join(root, "super")
		require.NoError(t, os.MkdirAll(superDir, 0o755))
		runGit(t, gitPath, superDir, "init", "-q")
		runGit(t, gitPath, superDir, "config", "user.name", "Test")
		runGit(t, gitPath, superDir, "config", "user.email", "test@example.com")
		runGit(t, gitPath, superDir, "-c", "protocol.file.allow=always", "submodule", "add", subSrc, "sub")
		subDir := filepath.Join(superDir, "sub")
		runGit(t, gitPath, subDir, "remote", "set-url", "origin", "https://github.com/acme/sub.git")

		report, err := Explain(ctx, makeOpts(subDir, ""))
		require.NoError(t, err)
		assert.Equal(t, "submodule", report.Scope.Kind)
		assert.Equal(t, ExplainLevelOwnerBinding, report.Effective.Source)
		assert.Equal(t, "acme-bob", report.Effective.Identity)
		require.NotNil(t, report.Git.UseHTTPPath)
		assert.Empty(t, report.Warnings)
	})

	t.Run("owner binding filters conflicting HTTPS remotes to bound owner and checks submodules", func(t *testing.T) {
		forkRepo := filepath.Join(root, "acme-fork-remotes")
		require.NoError(t, os.MkdirAll(forkRepo, 0o755))
		runGit(t, gitPath, forkRepo, "init", "-q")
		runGit(t, gitPath, forkRepo, "remote", "add", "origin", "https://github.com/acme/app.git")
		runGit(t, gitPath, forkRepo, "remote", "add", "upstream", "https://alice@github.com/other-org/app.git")
		runGit(t, gitPath, forkRepo, "remote", "add", "gist", "https://alice@gist.github.com/123456.git")

		// Unbound fork remote and gist remote with embedded usernames must NOT be flagged under acme owner binding.
		report, err := Explain(ctx, makeOpts(forkRepo, ""))
		require.NoError(t, err)
		assert.Equal(t, ExplainLevelOwnerBinding, report.Effective.Source)
		assert.Empty(t, report.Git.BlockingConflicts)
		assert.Empty(t, report.Warnings)

		// A differing username on the bound acme remote is advisory.
		runGit(t, gitPath, forkRepo, "remote", "set-url", "origin", "https://alice@github.com/acme/app.git")
		report, err = Explain(ctx, makeOpts(forkRepo, ""))
		require.NoError(t, err)
		assert.Empty(t, report.Git.BlockingConflicts)
		require.Len(t, report.Warnings, 1)
		assert.Contains(t, report.Warnings[0], "binding takes precedence")

		// Also checks conflicting bound HTTPS remotes inside bare repositories.
		bareRepo := filepath.Join(root, "acme-bare.git")
		require.NoError(t, os.MkdirAll(bareRepo, 0o755))
		runGit(t, gitPath, bareRepo, "init", "--bare", "-q")
		runGit(t, gitPath, bareRepo, "remote", "add", "origin", "https://alice@github.com/acme/bare.git")
		runGit(t, gitPath, bareRepo, "remote", "add", "other", "https://alice@github.com/other-org/bare.git")
		bareReport, err := Explain(ctx, makeOpts(bareRepo, ""))
		require.NoError(t, err)
		assert.Equal(t, "bare_repository", bareReport.Scope.Kind)
		assert.Equal(t, ExplainLevelOwnerBinding, bareReport.Effective.Source)
		assert.Empty(t, bareReport.Git.BlockingConflicts)
		require.Len(t, bareReport.Warnings, 1)
		assert.Contains(t, bareReport.Warnings[0], "binding takes precedence")
	})

	t.Run("explicit --owner inside an unrelated repo uses GlobalOnly and skips unrelated repo checks", func(t *testing.T) {
		unrelatedRepo := filepath.Join(root, "unrelated-repo")
		require.NoError(t, os.MkdirAll(unrelatedRepo, 0o755))
		runGit(t, gitPath, unrelatedRepo, "init", "-q")
		runGit(t, gitPath, unrelatedRepo, "remote", "add", "origin", "https://alice@github.com/other-org/app.git")
		runGit(t, gitPath, unrelatedRepo, "remote", "add", "ssh-upstream", "git@github.com:other-org/app.git")
		runGit(t, gitPath, unrelatedRepo, "config", "--local", "credential.https://github.com.username", "blocking-local")
		runGit(t, gitPath, unrelatedRepo, "config", "--local", "user.name", "Unrelated Local Name")

		report, err := Explain(ctx, makeOpts(unrelatedRepo, "acme"))
		require.NoError(t, err)
		assert.Equal(t, ExplainLevelOwnerBinding, report.Effective.Source)
		assert.Equal(t, "acme-bob", report.Effective.Identity)
		assert.Empty(t, report.Git.BlockingConflicts)
		assert.Nil(t, report.Git.UserName)
		assert.Empty(t, report.Git.SSHRemotes)
		assert.Empty(t, report.Warnings)
	})

	t.Run("explicit --owner works outside a repository", func(t *testing.T) {
		report, err := Explain(ctx, makeOpts(plainDir, "ACME"))
		require.NoError(t, err)
		assert.Equal(t, ExplainLevelOwnerBinding, report.Effective.Source)
		assert.Equal(t, "acme-bob", report.Effective.Identity)
		assert.Equal(t, "acme", report.Effective.ScopePath)
		assert.Empty(t, report.Warnings)
	})

	t.Run("ambiguous multi-owner repo reports error status and warning", func(t *testing.T) {
		report, err := Explain(ctx, makeOpts(ambigRepo, ""))
		require.NoError(t, err)
		assert.Equal(t, ExplainStatusError, report.Effective.Source)
		assert.Equal(t, ExplainStatusError, report.Effective.Status)
		assert.True(t, report.Precedence[4].Active)
		assert.Contains(t, report.Precedence[4].Detail, "ambiguous")
		assert.Contains(t, strings.Join(report.Warnings, "\n"), "multiple owner bindings on github.com match")
	})

	t.Run("ignores schemeless wildcard useHttpPath keys", func(t *testing.T) {
		wcRepo := filepath.Join(root, "wildcard-usehttppath-repo")
		require.NoError(t, os.MkdirAll(wcRepo, 0o755))
		runGit(t, gitPath, wcRepo, "init", "-q")
		runGit(t, gitPath, wcRepo, "remote", "add", "origin", "https://github.com/acme/wc.git")
		runGit(t, gitPath, wcRepo, "config", "--local", "credential.*.com.useHttpPath", "false")

		report, err := Explain(ctx, makeOpts(wcRepo, ""))
		require.NoError(t, err)
		require.NotNil(t, report.Git.UseHTTPPath)
		assert.Equal(t, "true", report.Git.UseHTTPPath.Value)
		assert.True(t, report.Git.UseHTTPPath.IsGH)
	})

	t.Run("warns when multiple owner bindings contribute conflicting or partial Git attribution", func(t *testing.T) {
		attrStore, attrRoot, _ := newIsolatedTestStore(t)
		_, err := attrStore.CreateIdentity(ctx, Identity{Name: "acme-attr", Host: "github.com", Account: "bob", GitName: "Bob Acme", GitEmail: "bob@acme.example"})
		require.NoError(t, err)
		_, err = attrStore.CreateIdentity(ctx, Identity{Name: "beta-attr", Host: "github.com", Account: "carol", GitName: "Carol Beta", GitEmail: "carol@beta.example"})
		require.NoError(t, err)
		_, err = attrStore.CreateIdentity(ctx, Identity{Name: "name-only", Host: "github.com", Account: "bob", GitName: "Partial Name"})
		require.NoError(t, err)
		_, err = attrStore.CreateIdentity(ctx, Identity{Name: "email-only", Host: "github.com", Account: "carol", GitEmail: "partial@example.com"})
		require.NoError(t, err)
		_, err = attrStore.CreateIdentity(ctx, Identity{Name: "corp-attr", Host: "ghe.corp", Account: "carol", GitName: "Carol Corp", GitEmail: "carol@corp.example"})
		require.NoError(t, err)
		_, err = attrStore.CreateIdentity(ctx, Identity{Name: "repo-explicit", Host: "github.com", Account: "bob", GitName: "Explicit Repo", GitEmail: "repo@example.com"})
		require.NoError(t, err)

		require.NoError(t, attrStore.SetBinding(ctx, Binding{Identity: "acme-attr", Host: "github.com", Kind: ScopeOwner, Path: "acme"}))
		require.NoError(t, attrStore.SetBinding(ctx, Binding{Identity: "beta-attr", Host: "github.com", Kind: ScopeOwner, Path: "beta"}))
		require.NoError(t, attrStore.SetBinding(ctx, Binding{Identity: "name-only", Host: "github.com", Kind: ScopeOwner, Path: "org-a"}))
		require.NoError(t, attrStore.SetBinding(ctx, Binding{Identity: "email-only", Host: "github.com", Kind: ScopeOwner, Path: "org-b"}))
		require.NoError(t, attrStore.SetBinding(ctx, Binding{Identity: "corp-attr", Host: "ghe.corp", Kind: ScopeOwner, Path: "corp-team"}))

		makeAttrOpts := func(dir, host string) ExplainOptions {
			o := makeOpts(dir, "")
			o.Store = attrStore
			o.Hostname = host
			return o
		}

		// (a) Conflicting full attribution across two matching owners on github.com:
		// live Git picks beta-attr (alphabetical last-writer-wins) and --explain warns.
		conflictRepo := filepath.Join(attrRoot, "conflict-attr-repo")
		require.NoError(t, os.MkdirAll(conflictRepo, 0o755))
		runGit(t, gitPath, conflictRepo, "init", "-q")
		runGit(t, gitPath, conflictRepo, "remote", "add", "origin", "https://github.com/acme/app.git")
		runGit(t, gitPath, conflictRepo, "remote", "add", "upstream", "https://github.com/beta/app.git")

		liveName := strings.TrimSpace(runGit(t, gitPath, conflictRepo, "config", "--get", "user.name"))
		liveEmail := strings.TrimSpace(runGit(t, gitPath, conflictRepo, "config", "--get", "user.email"))
		assert.Equal(t, "Carol Beta", liveName)
		assert.Equal(t, "carol@beta.example", liveEmail)

		repConflict, err := Explain(ctx, makeAttrOpts(conflictRepo, "github.com"))
		require.NoError(t, err)
		joinedConflict := strings.Join(repConflict.Warnings, "\n")
		assert.Contains(t, joinedConflict, "multiple owner bindings contribute Git commit attribution")
		assert.Contains(t, joinedConflict, "acme (acme-attr)")
		assert.Contains(t, joinedConflict, "beta (beta-attr)")
		assert.Contains(t, joinedConflict, "gh auth use <identity>")

		// Adding a repository binding with explicit Git attribution resolves the warning.
		conflictScope, err := ResolveRepoScope(ctx, gc, conflictRepo)
		require.NoError(t, err)
		require.NoError(t, attrStore.SetBinding(ctx, Binding{Identity: "repo-explicit", Host: "github.com", Kind: ScopeRepository, Path: conflictScope.CommonDir}))
		repResolved, err := Explain(ctx, makeAttrOpts(conflictRepo, "github.com"))
		require.NoError(t, err)
		assert.NotContains(t, strings.Join(repResolved.Warnings, "\n"), "multiple owner bindings contribute Git commit attribution")
		require.NotNil(t, repResolved.Git.UserName)
		assert.Equal(t, "Explicit Repo", repResolved.Git.UserName.Value)
		require.NotNil(t, repResolved.Git.UserEmail)
		assert.Equal(t, "repo@example.com", repResolved.Git.UserEmail.Value)

		// (b) Partial profiles across two matching owners: live Git mixes name from org-a
		// and email from org-b, and --explain warns naming both bindings.
		partialRepo := filepath.Join(attrRoot, "partial-attr-repo")
		require.NoError(t, os.MkdirAll(partialRepo, 0o755))
		runGit(t, gitPath, partialRepo, "init", "-q")
		runGit(t, gitPath, partialRepo, "remote", "add", "origin", "https://github.com/org-a/app.git")
		runGit(t, gitPath, partialRepo, "remote", "add", "upstream", "https://github.com/org-b/app.git")

		assert.Equal(t, "Partial Name", strings.TrimSpace(runGit(t, gitPath, partialRepo, "config", "--get", "user.name")))
		assert.Equal(t, "partial@example.com", strings.TrimSpace(runGit(t, gitPath, partialRepo, "config", "--get", "user.email")))

		repPartial, err := Explain(ctx, makeAttrOpts(partialRepo, "github.com"))
		require.NoError(t, err)
		joinedPartial := strings.Join(repPartial.Warnings, "\n")
		assert.Contains(t, joinedPartial, "multiple owner bindings contribute Git commit attribution")
		assert.Contains(t, joinedPartial, "org-a (name-only)")
		assert.Contains(t, joinedPartial, "org-b (email-only)")
		assert.Contains(t, joinedPartial, "gh auth use <identity>")

		// (c) Cross-host attributed owner bindings in one checkout also warn with host/owner labels.
		crossRepo := filepath.Join(attrRoot, "cross-host-attr-repo")
		require.NoError(t, os.MkdirAll(crossRepo, 0o755))
		runGit(t, gitPath, crossRepo, "init", "-q")
		runGit(t, gitPath, crossRepo, "remote", "add", "origin", "https://github.com/acme/app.git")
		runGit(t, gitPath, crossRepo, "remote", "add", "mirror", "https://ghe.corp/corp-team/app.git")

		repCross, err := Explain(ctx, makeAttrOpts(crossRepo, "github.com"))
		require.NoError(t, err)
		joinedCross := strings.Join(repCross.Warnings, "\n")
		assert.Contains(t, joinedCross, "multiple owner bindings contribute Git commit attribution")
		assert.Contains(t, joinedCross, "ghe.corp/corp-team (corp-attr)")
		assert.Contains(t, joinedCross, "github.com/acme (acme-attr)")
		assert.Contains(t, joinedCross, "gh auth identity edit")

		// (d) Explicit repo-local user.name and user.email overrides cover those fields
		// and clear the multi-owner attribution warning (partial local name leaves email conflict active).
		runGit(t, gitPath, crossRepo, "config", "--local", "user.name", "Local Explicit")
		repLocalPartial, err := Explain(ctx, makeAttrOpts(crossRepo, "github.com"))
		require.NoError(t, err)
		assert.Contains(t, strings.Join(repLocalPartial.Warnings, "\n"), "multiple owner bindings contribute Git commit attribution")

		runGit(t, gitPath, crossRepo, "config", "--local", "user.email", "local@example.com")
		repLocalFull, err := Explain(ctx, makeAttrOpts(crossRepo, "github.com"))
		require.NoError(t, err)
		assert.NotContains(t, strings.Join(repLocalFull.Warnings, "\n"), "multiple owner bindings contribute Git commit attribution")
	})
}

func TestExplainScopedSSH(t *testing.T) {
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not found in PATH")
	}
	ctx := t.Context()
	for _, k := range []string{"GH_TOKEN", "GITHUB_TOKEN", "GH_ENTERPRISE_TOKEN", "GITHUB_ENTERPRISE_TOKEN", "GH_ACCOUNT", "GIT_SSH_COMMAND", "GIT_SSH_VARIANT"} {
		t.Setenv(k, "")
	}

	store, root, _ := newIsolatedTestStore(t)
	gc := &git.Client{GitPath: gitPath, GhPath: "/usr/local/bin/gh"}
	cfg, _ := config.NewIsolatedTestConfig(t, "")
	_, err = cfg.Authentication().Login("github.com", "alice", "gho_alice", "ssh", false)
	require.NoError(t, err)
	_, err = cfg.Authentication().Login("github.com", "bob", "gho_bob", "ssh", false)
	require.NoError(t, err)
	require.NoError(t, cfg.Authentication().SwitchUser("github.com", "alice"))

	_, err = store.CreateIdentity(ctx, Identity{Name: "work-ssh", Host: "github.com", Account: "bob", SSHHost: "github-work"})
	require.NoError(t, err)
	_, err = store.CreateIdentity(ctx, Identity{Name: "https-only", Host: "github.com", Account: "alice"})
	require.NoError(t, err)

	workDir := filepath.Join(root, "work")
	sshRepo := filepath.Join(workDir, "ssh-app")
	nestedHTTPS := filepath.Join(workDir, "nested-https")
	ownerSSHRepo := filepath.Join(root, "owner-ssh-app")
	for _, d := range []string{workDir, sshRepo, nestedHTTPS, ownerSSHRepo} {
		require.NoError(t, os.MkdirAll(d, 0o755))
	}
	for _, r := range []string{sshRepo, nestedHTTPS, ownerSSHRepo} {
		runGit(t, gitPath, r, "init", "-q")
	}
	runGit(t, gitPath, sshRepo, "remote", "add", "origin", "git@github.com:octo/app.git")
	runGit(t, gitPath, nestedHTTPS, "remote", "add", "origin", "git@github.com:octo/nested.git")
	runGit(t, gitPath, ownerSSHRepo, "remote", "add", "origin", "git@github.com:acme/service.git")

	require.NoError(t, store.SetBinding(ctx, Binding{Identity: "work-ssh", Host: "github.com", Kind: ScopeDirectory, Path: workDir}))
	require.NoError(t, store.SetBinding(ctx, Binding{Identity: "https-only", Host: "github.com", Kind: ScopeRepository, Path: filepath.Join(nestedHTTPS, ".git")}))
	require.NoError(t, store.SetBinding(ctx, Binding{Identity: "work-ssh", Host: "github.com", Kind: ScopeOwner, Path: "acme"}))

	makeOpts := func(dir string, env map[string]string) ExplainOptions {
		return ExplainOptions{
			Store:      store,
			AuthConfig: cfg.Authentication(),
			GitClient:  gc,
			Cwd:        func() (string, error) { return dir, nil },
			EnvLookup: func(k string) (string, bool) {
				v, ok := env[k]
				return v, ok
			},
			RepoRemoteHosts: func(ctx context.Context, client *git.Client, d string) ([]string, error) {
				return RepoRemoteHosts(ctx, client, d, mapSSHTranslator{})
			},
			DetectSSHRemotes: func(ctx context.Context, client *git.Client, d, h string) ([]SSHRemote, error) {
				return DetectSSHRemotes(ctx, client, d, h, mapSSHTranslator{})
			},
		}
	}

	t.Run("SSH-enabled binding reports SSHHost, managed SSHCommand, and zero refusal warnings", func(t *testing.T) {
		report, err := Explain(ctx, makeOpts(sshRepo, nil))
		require.NoError(t, err)
		assert.Equal(t, "github-work", report.Effective.SSHHost)
		require.NotNil(t, report.Git.SSHCommand)
		assert.Equal(t, "gh auth git-ssh", report.Git.SSHCommand.Value)
		assert.True(t, report.Git.SSHCommand.IsGH)
		require.NotNil(t, report.Git.SSHVariant)
		assert.Equal(t, "ssh", report.Git.SSHVariant.Value)
		require.Len(t, report.Git.SSHRemotes, 1)
		assert.Empty(t, report.Git.BlockingConflicts)
		assert.Empty(t, report.Warnings)
	})

	t.Run("SSH-only repo matches SSH-enabled owner binding", func(t *testing.T) {
		report, err := Explain(ctx, makeOpts(ownerSSHRepo, nil))
		require.NoError(t, err)
		assert.Equal(t, ExplainLevelOwnerBinding, report.Effective.Source)
		assert.Equal(t, "work-ssh", report.Effective.Identity)
		assert.Equal(t, "github-work", report.Effective.SSHHost)
		require.NotNil(t, report.Git.SSHCommand)
		assert.True(t, report.Git.SSHCommand.IsGH)
		assert.Empty(t, report.Warnings)
	})

	t.Run("nested HTTPS-only repo inside SSH-enabled directory warns that SSH remotes fail closed", func(t *testing.T) {
		report, err := Explain(ctx, makeOpts(nestedHTTPS, nil))
		require.NoError(t, err)
		assert.Equal(t, "https-only", report.Effective.Identity)
		assert.Empty(t, report.Effective.SSHHost)
		require.NotNil(t, report.Git.SSHCommand)
		assert.True(t, report.Git.SSHCommand.IsGH)
		assert.Contains(t, strings.Join(report.Warnings, "\n"), "SSH operations will fail closed")
	})

	t.Run("local core.sshCommand and GIT_SSH_COMMAND env override warn without leaking raw args", func(t *testing.T) {
		runGit(t, gitPath, sshRepo, "config", "--local", "core.sshCommand", "ssh -i /secret/local_key")
		t.Cleanup(func() {
			_ = exec.Command(gitPath, "-C", sshRepo, "config", "--local", "--unset", "core.sshCommand").Run()
		})
		report, err := Explain(ctx, makeOpts(sshRepo, map[string]string{
			"GIT_SSH_COMMAND": "ssh -i /secret/env_key",
		}))
		require.NoError(t, err)
		require.NotEmpty(t, report.Git.BlockingConflicts)
		joinedWarn := strings.Join(report.Warnings, "\n")
		assert.Contains(t, joinedWarn, "GIT_SSH_COMMAND")
		assert.NotContains(t, joinedWarn, "/secret/local_key")
		assert.NotContains(t, joinedWarn, "/secret/env_key")
		for _, c := range report.Git.BlockingConflicts {
			assert.NotContains(t, c.Value, "/secret/local_key")
		}
		// Overridden SSH remotes must never be labeled as routed.
		for _, r := range report.Git.SSHRemotes {
			assert.Empty(t, r.RoutedVia)
		}
	})

	t.Run("per-remote RoutedVia distinguishes bound owner remote from unbound fork and gist remotes", func(t *testing.T) {
		forkSSH := filepath.Join(root, "owner-ssh-fork")
		require.NoError(t, os.MkdirAll(forkSSH, 0o755))
		runGit(t, gitPath, forkSSH, "init", "-q")
		runGit(t, gitPath, forkSSH, "remote", "add", "origin", "git@github.com:acme/app.git")
		runGit(t, gitPath, forkSSH, "remote", "add", "upstream", "git@github.com:other-org/app.git")
		runGit(t, gitPath, forkSSH, "remote", "add", "gist", "git@gist.github.com:123456.git")

		report, err := Explain(ctx, makeOpts(forkSSH, nil))
		require.NoError(t, err)
		byName := map[string]ExplainSSHRemote{}
		for _, r := range report.Git.SSHRemotes {
			byName[r.Name] = r
		}
		assert.Equal(t, "github-work", byName["origin"].RoutedVia)
		assert.Empty(t, byName["upstream"].RoutedVia)
		assert.Empty(t, byName["gist"].RoutedVia)
		assert.Contains(t, strings.Join(report.Warnings, "\n"), "separate host")
	})

	t.Run("multi-owner attribution warning covers SSH-enabled owner bindings", func(t *testing.T) {
		sshAttrStore, sshAttrRoot, _ := newIsolatedTestStore(t)
		_, err := sshAttrStore.CreateIdentity(ctx, Identity{
			Name:     "acme-ssh-attr",
			Host:     "github.com",
			Account:  "bob",
			SSHHost:  "github-acme",
			GitName:  "Bob SSH",
			GitEmail: "bob@ssh.example",
		})
		require.NoError(t, err)
		_, err = sshAttrStore.CreateIdentity(ctx, Identity{
			Name:     "beta-ssh-attr",
			Host:     "github.com",
			Account:  "alice",
			SSHHost:  "github-beta",
			GitName:  "Alice SSH",
			GitEmail: "alice@ssh.example",
		})
		require.NoError(t, err)
		require.NoError(t, sshAttrStore.SetBinding(ctx, Binding{Identity: "acme-ssh-attr", Host: "github.com", Kind: ScopeOwner, Path: "acme"}))
		require.NoError(t, sshAttrStore.SetBinding(ctx, Binding{Identity: "beta-ssh-attr", Host: "github.com", Kind: ScopeOwner, Path: "beta"}))

		twoSSHRepo := filepath.Join(sshAttrRoot, "two-ssh-owners")
		require.NoError(t, os.MkdirAll(twoSSHRepo, 0o755))
		runGit(t, gitPath, twoSSHRepo, "init", "-q")
		runGit(t, gitPath, twoSSHRepo, "remote", "add", "origin", "git@github.com:acme/app.git")
		runGit(t, gitPath, twoSSHRepo, "remote", "add", "upstream", "git@github.com:beta/app.git")

		assert.Equal(t, "Alice SSH", strings.TrimSpace(runGit(t, gitPath, twoSSHRepo, "config", "--get", "user.name")))
		assert.Equal(t, "alice@ssh.example", strings.TrimSpace(runGit(t, gitPath, twoSSHRepo, "config", "--get", "user.email")))

		o := makeOpts(twoSSHRepo, nil)
		o.Store = sshAttrStore
		report, err := Explain(ctx, o)
		require.NoError(t, err)
		joined := strings.Join(report.Warnings, "\n")
		assert.Contains(t, joined, "multiple owner bindings contribute Git commit attribution")
		assert.Contains(t, joined, "acme (acme-ssh-attr)")
		assert.Contains(t, joined, "beta (beta-ssh-attr)")
	})
}
