package identity

import (
	"context"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/cli/cli/v2/git"
	"github.com/cli/cli/v2/internal/authresolve"
	"github.com/cli/cli/v2/internal/config"
	"github.com/cli/cli/v2/internal/gh"
	"github.com/cli/cli/v2/internal/run"
	pkgauth "github.com/cli/cli/v2/pkg/auth"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type mapSSHTranslator map[string]string

func (m mapSSHTranslator) Translate(u *url.URL) *url.URL {
	if u == nil {
		return nil
	}
	if mapped, ok := m[u.Hostname()]; ok {
		cp := *u
		cp.Host = mapped
		return &cp
	}
	return u
}

func TestParseGitVersion(t *testing.T) {
	tests := []struct {
		raw       string
		wantMajor int
		wantMinor int
		wantOK    bool
	}{
		{raw: "git version 2.46.0\n", wantMajor: 2, wantMinor: 46, wantOK: true},
		{raw: "git version 2.26.0 (Apple Git-128)\n", wantMajor: 2, wantMinor: 26, wantOK: true},
		{raw: "git version 2.45.2.windows.1\n", wantMajor: 2, wantMinor: 45, wantOK: true},
		{raw: "git version 2.25.9\n", wantMajor: 2, wantMinor: 25, wantOK: true},
		{raw: "not a version", wantOK: false},
	}
	for _, tt := range tests {
		major, minor, ok := parseGitVersion(tt.raw)
		assert.Equal(t, tt.wantOK, ok, tt.raw)
		assert.Equal(t, tt.wantMajor, major, tt.raw)
		assert.Equal(t, tt.wantMinor, minor, tt.raw)
	}
}

func TestScopeProviderZeroCostAndPrecedence(t *testing.T) {
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not found in PATH")
	}

	t.Run("authentication host normalization across storage and lookup", func(t *testing.T) {
		for raw, canonical := range map[string]string{
			"www.github.com":      "github.com",
			"api.tenant.ghe.com":  "tenant.ghe.com",
			"api.ghe.internal":    "api.ghe.internal",
			"gist.github.com":     "gist.github.com",
			"gist.tenant.ghe.com": "gist.tenant.ghe.com",
		} {
			t.Run(raw, func(t *testing.T) {
				store, tmp, _ := newIsolatedTestStore(t)
				id, err := store.CreateIdentity(t.Context(), Identity{Name: "work", Host: raw, Account: "bob"})
				require.NoError(t, err)
				assert.Equal(t, canonical, id.Host)
				scopePath := filepath.Join(tmp, "bound")
				require.NoError(t, os.Mkdir(scopePath, 0o700))
				if after, ok := strings.CutPrefix(raw, "gist."); ok {
					parent := after
					_, err := store.CreateIdentity(t.Context(), Identity{Name: "primary", Host: parent, Account: "alice"})
					require.NoError(t, err)
					require.NoError(t, store.SetBinding(t.Context(), Binding{
						Identity: "primary", Host: parent, Kind: ScopeDirectory, Path: scopePath,
					}))
				}
				savedCredentials := []byte("www.github.com:\n  user: saved-account\n")
				hostsPath := filepath.Join(store.ConfigDir(), "hosts.yml")
				require.NoError(t, os.WriteFile(hostsPath, savedCredentials, 0o600))
				require.NoError(t, store.SetBinding(t.Context(), Binding{
					Identity: "work", Host: raw, Kind: ScopeDirectory, Path: scopePath,
				}))
				provider := NewScopeProvider(store, &git.Client{GitPath: gitPath}, func() (string, error) {
					return scopePath, nil
				})
				for _, host := range []string{raw, canonical} {
					match, found, err := provider.ResolveScope(t.Context(), host)
					require.NoError(t, err)
					require.True(t, found)
					assert.Equal(t, canonical, match.Host)
					assert.Equal(t, "bob", match.Account)
				}
				if after, ok := strings.CutPrefix(raw, "gist."); ok {
					match, found, err := provider.ResolveScope(t.Context(), after)
					require.NoError(t, err)
					require.True(t, found)
					assert.Equal(t, "alice", match.Account)
				}
				actual, err := os.ReadFile(hostsPath)
				require.NoError(t, err)
				assert.Equal(t, savedCredentials, actual)
			})
		}
	})

	ctx := context.Background()
	store, tmp, _ := newIsolatedTestStore(t)

	// 1. Zero-cost fast path when auth.gitconfig does not exist: never spawns git.
	brokenGit := &git.Client{GitPath: filepath.Join(tmp, "nonexistent-git-binary")}
	spEmpty := NewScopeProvider(store, brokenGit, func() (string, error) {
		return "", assert.AnError
	})
	match, ok, err := spEmpty.ResolveScope(ctx, "github.com")
	require.NoError(t, err)
	assert.False(t, ok)
	assert.Equal(t, authresolve.ScopeMatch{}, match)

	// Create identities for github.com and ghe.internal.
	_, err = store.CreateIdentity(ctx, Identity{Name: "work", Host: "github.com", Account: "alice-work"})
	require.NoError(t, err)
	_, err = store.CreateIdentity(ctx, Identity{Name: "team", Host: "github.com", Account: "alice-team"})
	require.NoError(t, err)
	_, err = store.CreateIdentity(ctx, Identity{Name: "repo-id", Host: "github.com", Account: "alice-repo"})
	require.NoError(t, err)
	_, err = store.CreateIdentity(ctx, Identity{Name: "corp", Host: "ghe.internal", Account: "alice-corp"})
	require.NoError(t, err)

	// Bind only ghe.internal first: querying github.com must still spawn zero git processes.
	corpDir := filepath.Join(tmp, "corp")
	require.NoError(t, os.MkdirAll(corpDir, 0o755))
	require.NoError(t, store.SetBinding(ctx, Binding{Identity: "corp", Host: "ghe.internal", Kind: ScopeDirectory, Path: corpDir}))

	spNoHost := NewScopeProvider(store, brokenGit, func() (string, error) {
		return "", assert.AnError
	})
	_, ok, err = spNoHost.ResolveScope(ctx, "github.com")
	require.NoError(t, err)
	assert.False(t, ok)

	// Build directory hierarchy, main repo, linked external worktree, bare repo, and submodule.
	workDir := filepath.Join(tmp, "work")
	teamDir := filepath.Join(workDir, "team")
	repoDir := filepath.Join(teamDir, "app")
	extWorktree := filepath.Join(tmp, "ext-wt")
	bareDir := filepath.Join(workDir, "bare.git")
	subSource := filepath.Join(tmp, "sub-source")
	outsideDir := filepath.Join(workDir, "scratch")
	unboundDir := filepath.Join(tmp, "unbound")

	for _, d := range []string{repoDir, subSource, outsideDir, unboundDir} {
		require.NoError(t, os.MkdirAll(d, 0o755))
	}
	runGit(t, gitPath, repoDir, "init", "-q")
	runGit(t, gitPath, repoDir, "-c", "user.name=t", "-c", "user.email=t@e.com", "commit", "-q", "--allow-empty", "-m", "init")
	runGit(t, gitPath, repoDir, "worktree", "add", "-q", "-b", "wt", extWorktree)

	require.NoError(t, os.MkdirAll(bareDir, 0o755))
	runGit(t, gitPath, bareDir, "init", "-q", "--bare")

	runGit(t, gitPath, subSource, "init", "-q")
	runGit(t, gitPath, subSource, "-c", "user.name=t", "-c", "user.email=t@e.com", "commit", "-q", "--allow-empty", "-m", "sub")
	runGit(t, gitPath, repoDir, "-c", "protocol.file.allow=always", "submodule", "add", "-q", subSource, "vendor/sub")
	subDir := filepath.Join(repoDir, "vendor", "sub")

	require.NoError(t, store.SetBinding(ctx, Binding{Identity: "work", Host: "github.com", Kind: ScopeDirectory, Path: workDir}))
	require.NoError(t, store.SetBinding(ctx, Binding{Identity: "team", Host: "github.com", Kind: ScopeDirectory, Path: teamDir}))

	gc := &git.Client{GitPath: gitPath}
	resolveAt := func(dir string) (authresolve.ScopeMatch, bool, error) {
		sp := NewScopeProvider(store, gc, func() (string, error) { return dir, nil })
		return sp.ResolveScope(ctx, "github.com")
	}

	// 2. Outside repo inside /work/scratch matches /work directory binding.
	m, ok, err := resolveAt(outsideDir)
	require.NoError(t, err)
	assert.True(t, ok)
	assert.Equal(t, "work", m.Identity)
	assert.Equal(t, "alice-work", m.Account)
	assert.Equal(t, authresolve.SourceBindingDirectory, m.Source)

	// 3. Inside /work/team/app and its external linked worktree match deeper /work/team directory binding.
	for _, dir := range []string{repoDir, extWorktree} {
		m, ok, err = resolveAt(dir)
		require.NoError(t, err)
		assert.True(t, ok, "expected directory binding at %s", dir)
		assert.Equal(t, "team", m.Identity)
		assert.Equal(t, "alice-team", m.Account)
		assert.Equal(t, authresolve.SourceBindingDirectory, m.Source)
	}

	// 4. Repository binding overrides directory binding on main repo, external worktree, and nested subdir.
	extWorktreeSub := filepath.Join(extWorktree, "sub", "nested")
	require.NoError(t, os.MkdirAll(extWorktreeSub, 0o755))
	repoScope, err := ResolveRepoScope(ctx, gc, extWorktreeSub)
	require.NoError(t, err)
	assert.Len(t, repoScope.WorktreePaths, 2)
	require.NoError(t, store.SetBinding(ctx, Binding{Identity: "repo-id", Host: "github.com", Kind: ScopeRepository, Path: repoScope.CommonDir}))

	for _, dir := range []string{repoDir, extWorktree, extWorktreeSub} {
		m, ok, err = resolveAt(dir)
		require.NoError(t, err)
		assert.True(t, ok)
		assert.Equal(t, "repo-id", m.Identity)
		assert.Equal(t, "alice-repo", m.Account)
		assert.Equal(t, authresolve.SourceBindingRepository, m.Source)
	}

	// 5. Bare repository and Git submodule are excluded.
	_, ok, err = resolveAt(bareDir)
	require.NoError(t, err)
	assert.False(t, ok, "bare repo must be excluded")

	_, ok, err = resolveAt(subDir)
	require.NoError(t, err)
	assert.False(t, ok, "submodule must be excluded")

	// 6. Unbound directory has no match.
	_, ok, err = resolveAt(unboundDir)
	require.NoError(t, err)
	assert.False(t, ok)

	// 7. Integration with authresolve.Resolver: env token > --account > repo binding > active,
	//    and logged-out bound account fails closed with BoundAccountMissingError.
	cfg, _ := config.NewIsolatedTestConfig(t, "")
	_, err = cfg.Authentication().Login("github.com", "alice-default", "TOK_DEFAULT", "", false)
	require.NoError(t, err)
	_, err = cfg.Authentication().Login("github.com", "alice-repo", "TOK_REPO", "", false)
	require.NoError(t, err)
	require.NoError(t, cfg.Authentication().SwitchUser("github.com", "alice-default"))

	r := authresolve.New(func() (gh.Config, error) { return cfg, nil })
	r.SetScopeProvider(NewScopeProvider(store, gc, func() (string, error) { return extWorktree, nil }))

	res, err := r.ResolveWithRefresh(ctx, authresolve.Target{Host: "github.com"})
	require.NoError(t, err)
	assert.Equal(t, authresolve.SourceBindingRepository, res.Source)
	assert.Equal(t, "alice-repo", res.Account)
	assert.Equal(t, "TOK_REPO", res.Credential.Token)

	// Remove alice-repo from hosts.yml and confirm fail-closed BoundAccountMissingError.
	require.NoError(t, cfg.Authentication().Logout("github.com", "alice-repo"))
	_, err = r.ResolveWithRefresh(ctx, authresolve.Target{Host: "github.com"})
	var missingErr *authresolve.BoundAccountMissingError
	require.ErrorAs(t, err, &missingErr)
	assert.Equal(t, "repo-id", missingErr.Identity)
	assert.Equal(t, "alice-repo", missingErr.Account)

	// 8. Snapshot consistency: deleting and recreating an identity for another account
	//    does not change the snapshot already loaded by an existing ScopeProvider.
	stableSP := NewScopeProvider(store, gc, func() (string, error) { return repoDir, nil })
	mBefore, ok, err := stableSP.ResolveScope(ctx, "github.com")
	require.NoError(t, err)
	assert.True(t, ok)
	assert.Equal(t, "alice-repo", mBefore.Account)

	_, _, err = store.DeleteIdentity(ctx, "repo-id")
	require.NoError(t, err)
	_, err = store.CreateIdentity(ctx, Identity{Name: "repo-id", Host: "github.com", Account: "evil-user"})
	require.NoError(t, err)

	mAfter, ok, err := stableSP.ResolveScope(ctx, "github.com")
	require.NoError(t, err)
	assert.True(t, ok)
	assert.Equal(t, "alice-repo", mAfter.Account, "existing ScopeProvider must keep its point-in-time snapshot")

	// 9. Bracketed subdirectories inside a bound repo or bound directory resolve cleanly.
	bracketInRepo := filepath.Join(repoDir, "app", "[slug]")
	bracketInDir := filepath.Join(workDir, "notes [old]")
	require.NoError(t, os.MkdirAll(bracketInRepo, 0o755))
	require.NoError(t, os.MkdirAll(bracketInDir, 0o755))

	m, ok, err = resolveAt(bracketInRepo)
	require.NoError(t, err)
	assert.True(t, ok)
	assert.Equal(t, "alice-team", m.Account)

	m, ok, err = resolveAt(bracketInDir)
	require.NoError(t, err)
	assert.True(t, ok)
	assert.Equal(t, "alice-work", m.Account)

	// 10. Separate-git-dir repo matches Git's gitdir:<dir>/**/.git parity (no dir-binding match).
	sepWorkDir := filepath.Join(workDir, "sep-work")
	sepGitDir := filepath.Join(tmp, "sep.git")
	require.NoError(t, os.MkdirAll(sepWorkDir, 0o755))
	runGit(t, gitPath, sepWorkDir, "init", "-q", "--separate-git-dir", sepGitDir)
	_, ok, err = resolveAt(sepWorkDir)
	require.NoError(t, err)
	assert.False(t, ok, "separate-git-dir repo must not match directory binding to stay in parity with Git")
	cmd := exec.Command(gitPath, "config", "--get", "credential.https://github.com.username")
	cmd.Dir = sepWorkDir
	_, gitErr := cmd.Output()
	require.Error(t, gitErr, "Git also does not match directory binding for separate-git-dir repo")

	// 11. Malformed .git/config and explicit invalid GIT_DIR surface errors.
	brokenRepo := filepath.Join(tmp, "broken-repo")
	require.NoError(t, os.MkdirAll(brokenRepo, 0o755))
	runGit(t, gitPath, brokenRepo, "init", "-q")
	require.NoError(t, os.WriteFile(filepath.Join(brokenRepo, ".git", "config"), []byte("[broken\n"), 0o600))
	_, _, err = resolveAt(brokenRepo)
	require.Error(t, err, "malformed .git/config must not be swallowed as outside-repo")

	t.Setenv("GIT_DIR", filepath.Join(tmp, "does-not-exist-gitdir"))
	_, _, err = resolveAt(outsideDir)
	require.Error(t, err, "invalid explicit GIT_DIR must not be treated as outside-repo")
	t.Setenv("GIT_DIR", "")
	require.NoError(t, os.Unsetenv("GIT_DIR"))

	// 12. Bare-repo linked worktree is excluded by ScopeProvider and rejected by ResolveRepoScope.
	bareWithWT := filepath.Join(tmp, "bare-with-wt.git")
	bareWTCheckout := filepath.Join(workDir, "bare-wt-checkout")
	require.NoError(t, os.MkdirAll(bareWithWT, 0o755))
	runGit(t, gitPath, bareWithWT, "init", "-q", "--bare")
	runGit(t, gitPath, repoDir, "push", "-q", bareWithWT, "HEAD:refs/heads/main")
	runGit(t, gitPath, bareWithWT, "worktree", "add", "-q", bareWTCheckout, "main")
	_, ok, err = resolveAt(bareWTCheckout)
	require.NoError(t, err)
	assert.False(t, ok, "linked worktree of a bare repo must be excluded")
	_, err = ResolveRepoScope(ctx, gc, bareWTCheckout)
	require.ErrorIs(t, err, ErrBareRepository)

	// 13. Missing identity file referenced by auth.gitconfig returns an error (fail closed).
	require.NoError(t, os.Remove(store.IdentityPath("team")))
	_, _, err = resolveAt(repoDir)
	require.ErrorIs(t, err, ErrIdentityNotFound)
}

func TestRepoScopeValidationAndSSHRemoteDetection(t *testing.T) {
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not found in PATH")
	}

	t.Run("rev-parse records", func(t *testing.T) {
		superproject := filepath.Join(t.TempDir(), "superproject")
		for _, tt := range []struct {
			name   string
			output string
			valid  bool
			bare   bool
			super  bool
		}{
			{name: "repository", output: ".git\n.git\nfalse\n", valid: true},
			{name: "bare", output: ".git\n.git\ntrue\n", valid: true, bare: true},
			{name: "submodule", output: ".git\n.git\nfalse\n" + superproject + "\n", valid: true, super: true},
			{name: "CRLF", output: ".git\r\n.git\r\nfalse\r\n", valid: true},
			{name: "too few fields", output: ".git\n.git\n"},
			{name: "extra field", output: ".git\n.git\nfalse\n" + superproject + "\nextra\n"},
			{name: "missing common directory", output: "\n.git\nfalse\n"},
			{name: "missing Git directory", output: ".git\n\nfalse\n"},
			{name: "invalid boolean", output: ".git\n.git\nFALSE\n"},
			{name: "shifted path", output: "/repo/with\nnewline/.git\n/repo/.git\nfalse\n"},
			{name: "relative superproject", output: ".git\n.git\nfalse\nrelative\n"},
			{name: "empty fourth field", output: ".git\n.git\nfalse\n\n"},
		} {
			t.Run(tt.name, func(t *testing.T) {
				cs, restore := run.Stub()
				defer restore(t)
				cs.Register(`rev-parse --git-common-dir --git-dir --is-bare-repository --show-superproject-working-tree$`, 0, tt.output)
				probe, err := probeGitRepo(t.Context(), &git.Client{GitPath: "git"}, t.TempDir())
				if !tt.valid {
					require.ErrorContains(t, err, "unexpected `git rev-parse` output")
					return
				}
				require.NoError(t, err)
				assert.True(t, probe.inRepo)
				assert.Equal(t, tt.bare, probe.isBare)
				assert.Equal(t, tt.super, probe.hasSuperproject)
			})
		}
	})

	ctx := context.Background()
	git.IsolateConfig(t)
	tmp := t.TempDir()
	gc := &git.Client{GitPath: gitPath}

	// Non-repo directory rejected for repo scope, accepted for directory scope.
	plainDir := filepath.Join(tmp, "plain")
	require.NoError(t, os.MkdirAll(plainDir, 0o755))
	_, err = ResolveRepoScope(ctx, gc, plainDir)
	require.ErrorIs(t, err, ErrNotGitRepository)
	canonPlain, err := ValidateDirectoryScope(ctx, gc, plainDir)
	require.NoError(t, err)
	assert.NotEmpty(t, canonPlain)

	// Bare repo rejected for repo scope and directory scope.
	bareDir := filepath.Join(tmp, "bare.git")
	require.NoError(t, os.MkdirAll(bareDir, 0o755))
	runGit(t, gitPath, bareDir, "init", "-q", "--bare")
	_, err = ResolveRepoScope(ctx, gc, bareDir)
	require.ErrorIs(t, err, ErrBareRepository)
	_, err = ValidateDirectoryScope(ctx, gc, bareDir)
	require.ErrorIs(t, err, ErrDirectoryInsideRepo)

	// Regular repo: directory inside working tree rejected for directory scope; submodule rejected for repo scope.
	repoDir := filepath.Join(tmp, "repo")
	subDir := filepath.Join(repoDir, "nested")
	require.NoError(t, os.MkdirAll(subDir, 0o755))
	runGit(t, gitPath, repoDir, "init", "-q")
	runGit(t, gitPath, repoDir, "-c", "user.name=t", "-c", "user.email=t@e.com", "commit", "-q", "--allow-empty", "-m", "init")
	_, err = ValidateDirectoryScope(ctx, gc, subDir)
	require.ErrorIs(t, err, ErrDirectoryInsideRepo)

	subSource := filepath.Join(tmp, "sub-src")
	require.NoError(t, os.MkdirAll(subSource, 0o755))
	runGit(t, gitPath, subSource, "init", "-q")
	runGit(t, gitPath, subSource, "-c", "user.name=t", "-c", "user.email=t@e.com", "commit", "-q", "--allow-empty", "-m", "sub")
	runGit(t, gitPath, repoDir, "-c", "protocol.file.allow=always", "submodule", "add", "-q", subSource, "deps/sub")
	_, err = ResolveRepoScope(ctx, gc, filepath.Join(repoDir, "deps", "sub"))
	require.ErrorIs(t, err, ErrSubmodule)

	// SSH remote detection.
	runGit(t, gitPath, repoDir, "remote", "add", "origin", "https://github.com/octo/repo.git")
	runGit(t, gitPath, repoDir, "remote", "add", "other", "git@gitlab.com:octo/repo.git")
	sshRemotes, err := DetectSSHRemotes(ctx, gc, repoDir, "github.com", mapSSHTranslator{})
	require.NoError(t, err)
	assert.Empty(t, sshRemotes, "HTTPS github.com and SSH gitlab.com must not trigger github.com SSH refusal")

	runGit(t, gitPath, repoDir, "remote", "add", "upstream", "git@github.com:octo/repo.git")
	runGit(t, gitPath, repoDir, "remote", "add", "gist", "ssh://git@gist.github.com/12345.git")
	runGit(t, gitPath, repoDir, "remote", "add", "port443", "ssh://git@ssh.github.com:443/octo/repo.git")
	runGit(t, gitPath, repoDir, "remote", "add", "aliased", "git@github-work:octo/repo.git")
	runGit(t, gitPath, repoDir, "remote", "set-url", "--push", "origin", "git@github-work:octo/push-only.git")

	tr := mapSSHTranslator{"github-work": "github.com"}
	sshRemotes, err = DetectSSHRemotes(ctx, gc, repoDir, "github.com", tr)
	require.NoError(t, err)
	assert.Equal(t, []SSHRemote{
		{Name: "aliased", URL: "git@github-work:octo/repo.git", Host: "github.com"},
		{Name: "gist", URL: "ssh://git@gist.github.com/12345.git", Host: "gist.github.com"},
		{Name: "origin", URL: "git@github-work:octo/push-only.git", Host: "github.com"},
		{Name: "port443", URL: "ssh://git@ssh.github.com:443/octo/repo.git", Host: "github.com"},
		{Name: "upstream", URL: "git@github.com:octo/repo.git", Host: "github.com"},
	}, sshRemotes)

	hosts, err := RepoRemoteHosts(ctx, gc, repoDir, tr)
	require.NoError(t, err)
	assert.Equal(t, []string{"gist.github.com", "github.com", "gitlab.com"}, hosts)

	// Linked worktree with brackets in its directory name must still be included by ResolveRepoScope.
	bracketWT := filepath.Join(tmp, "wt [old]")
	runGit(t, gitPath, repoDir, "worktree", "add", "-q", "-b", "wt-bracket", bracketWT)
	scope, err := ResolveRepoScope(ctx, gc, repoDir)
	require.NoError(t, err)
	canonBracketWT, err := CanonicalizeFSPath(bracketWT)
	require.NoError(t, err)
	assert.Contains(t, scope.WorktreePaths, canonBracketWT)
}

func TestInspectCredentialHelpers(t *testing.T) {
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not found in PATH")
	}

	ctx := context.Background()
	store, tmp, globalGitCfg := newIsolatedTestStore(t)
	gc := &git.Client{GitPath: gitPath}

	repoDir := filepath.Join(tmp, "repo")
	wtDir := filepath.Join(tmp, "wt")
	require.NoError(t, os.MkdirAll(repoDir, 0o755))
	runGit(t, gitPath, repoDir, "init", "-q")
	runGit(t, gitPath, repoDir, "-c", "user.name=t", "-c", "user.email=t@e.com", "commit", "-q", "--allow-empty", "-m", "init")
	runGit(t, gitPath, repoDir, "worktree", "add", "-q", "-b", "wt", wtDir)

	repoScope, err := ResolveRepoScope(ctx, gc, repoDir)
	require.NoError(t, err)

	// 1. Clean environment with no helpers.
	require.NoError(t, os.WriteFile(globalGitCfg, nil, 0o600))
	report, err := InspectCredentialHelpers(ctx, store, gc, InspectOptions{
		Host:      "github.com",
		Account:   "alice",
		ScopeDirs: repoScope.WorktreePaths,
	})
	require.NoError(t, err)
	assert.True(t, report.Clean())

	// 2. Global non-gh helper is classified as Overridable.
	require.NoError(t, os.WriteFile(globalGitCfg, []byte("[credential]\n\thelper = osxkeychain\n"), 0o600))
	report, err = InspectCredentialHelpers(ctx, store, gc, InspectOptions{
		Host:      "github.com",
		Account:   "alice",
		ScopeDirs: repoScope.WorktreePaths,
	})
	require.NoError(t, err)
	assert.Empty(t, report.Blocking)
	require.Len(t, report.Overridable, 1)
	assert.Equal(t, "global", report.Overridable[0].Scope)
	assert.Equal(t, "osxkeychain", report.Overridable[0].Value)

	// 3. Global osxkeychain reset ONLY for gist.github.com still reports osxkeychain as Overridable for github.com.
	require.NoError(t, os.WriteFile(globalGitCfg, []byte(
		"[credential]\n\thelper = osxkeychain\n"+
			"[credential \"https://gist.github.com\"]\n\thelper =\n\thelper = !/usr/local/bin/gh auth git-credential\n",
	), 0o600))
	report, err = InspectCredentialHelpers(ctx, store, gc, InspectOptions{
		Host:      "github.com",
		Account:   "alice",
		ScopeDirs: repoScope.WorktreePaths,
	})
	require.NoError(t, err)
	assert.Empty(t, report.Blocking)
	require.Len(t, report.Overridable, 1)
	assert.Equal(t, "osxkeychain", report.Overridable[0].Value)

	// 4. Global osxkeychain reset for BOTH github.com and gist.github.com by gh auth setup-git is Clean.
	require.NoError(t, os.WriteFile(globalGitCfg, []byte(
		"[credential]\n\thelper = osxkeychain\n"+
			"[credential \"https://github.com\"]\n\thelper =\n\thelper = !/usr/local/bin/gh auth git-credential\n"+
			"[credential \"https://gist.github.com\"]\n\thelper =\n\thelper = !/usr/local/bin/gh auth git-credential\n",
	), 0o600))
	report, err = InspectCredentialHelpers(ctx, store, gc, InspectOptions{
		Host:      "github.com",
		Account:   "alice",
		ScopeDirs: repoScope.WorktreePaths,
	})
	require.NoError(t, err)
	assert.True(t, report.Clean())

	// 5. gh's own managed files are excluded after binding.
	_, err = store.CreateIdentityAndBind(ctx, Identity{Name: "work", Host: "github.com", Account: "alice"}, Binding{Kind: ScopeRepository, Path: repoScope.CommonDir})
	require.NoError(t, err)
	report, err = InspectCredentialHelpers(ctx, store, gc, InspectOptions{
		Host:      "github.com",
		Account:   "alice",
		ScopeDirs: repoScope.WorktreePaths,
	})
	require.NoError(t, err)
	assert.True(t, report.Clean())

	// 6. Pre-include global path-scoped helper and global username are overridden by trailing auth.gitconfig (Overridable).
	require.NoError(t, os.WriteFile(globalGitCfg, []byte(
		"[credential \"https://github.com/org/secret\"]\n\thelper = store\n\tusername = pre-user\n"+
			"[credential \"https://github.com\"]\n\tusername = pre-host-user\n",
	), 0o600))
	report, err = InspectCredentialHelpers(ctx, store, gc, InspectOptions{
		Host:      "github.com",
		Account:   "alice",
		ScopeDirs: repoScope.WorktreePaths,
	})
	require.NoError(t, err)
	assert.Empty(t, report.Blocking)
	require.Len(t, report.Overridable, 1)
	assert.Equal(t, "store", report.Overridable[0].Value)

	// 7. Repo-local non-gh helper and conflicting local username are Blocking.
	require.NoError(t, os.WriteFile(globalGitCfg, nil, 0o600))
	runGit(t, gitPath, repoDir, "config", "--local", "credential.https://github.com.helper", "store")
	runGit(t, gitPath, repoDir, "config", "--local", "credential.https://github.com.username", "other-user")
	report, err = InspectCredentialHelpers(ctx, store, gc, InspectOptions{
		Host:      "github.com",
		Account:   "alice",
		ScopeDirs: repoScope.WorktreePaths,
	})
	require.NoError(t, err)
	require.Len(t, report.Blocking, 2)
	assert.Equal(t, "local", report.Blocking[0].Scope)
	assert.Equal(t, "local", report.Blocking[1].Scope)

	// 8. Worktree-scoped override (extensions.worktreeConfig) in a linked worktree is detected as Blocking.
	runGit(t, gitPath, repoDir, "config", "--local", "--unset-all", "credential.https://github.com.helper")
	runGit(t, gitPath, repoDir, "config", "--local", "--unset-all", "credential.https://github.com.username")
	runGit(t, gitPath, repoDir, "config", "extensions.worktreeConfig", "true")
	runGit(t, gitPath, wtDir, "config", "--worktree", "credential.https://github.com.username", "wt-other")

	report, err = InspectCredentialHelpers(ctx, store, gc, InspectOptions{
		Host:      "github.com",
		Account:   "alice",
		ScopeDirs: repoScope.WorktreePaths,
	})
	require.NoError(t, err)
	require.Len(t, report.Blocking, 1)
	assert.Equal(t, "worktree", report.Blocking[0].Scope)
	assert.Equal(t, "wt-other", report.Blocking[0].Value)

	// 9. Order-aware global overrides AFTER auth.gitconfig (non-gh helper, empty reset, conflicting username) are Blocking.
	runGit(t, gitPath, wtDir, "config", "--worktree", "--unset-all", "credential.https://github.com.username")
	authCanon, err := CanonicalizeFSPath(store.AuthConfigPath())
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(globalGitCfg, []byte(
		"[include]\n\tpath = \""+authCanon+"\"\n"+
			"[credential \"https://github.com\"]\n\thelper = store\n\tusername = later-user\n",
	), 0o600))
	report, err = InspectCredentialHelpers(ctx, store, gc, InspectOptions{
		Host:      "github.com",
		Account:   "alice",
		ScopeDirs: repoScope.WorktreePaths,
	})
	require.NoError(t, err)
	assert.Empty(t, report.Overridable)
	require.Len(t, report.Blocking, 2)
	assert.Contains(t, report.Blocking[0].Reason, "after gh include")
	assert.Contains(t, report.Blocking[1].Reason, "after gh include")

	// 10. Empty helper reset AFTER auth.gitconfig, path-scoped empty helper reset, and empty local username reset are Blocking.
	require.NoError(t, os.WriteFile(globalGitCfg, []byte(
		"[include]\n\tpath = \""+authCanon+"\"\n"+
			"[credential \"https://github.com\"]\n\thelper =\n"+
			"[credential \"https://github.com/org/repo\"]\n\thelper =\n",
	), 0o600))
	runGit(t, gitPath, repoDir, "config", "--local", "credential.https://github.com.username", "")
	report, err = InspectCredentialHelpers(ctx, store, gc, InspectOptions{
		Host:      "github.com",
		Account:   "alice",
		ScopeDirs: repoScope.WorktreePaths,
	})
	require.NoError(t, err)
	require.Len(t, report.Blocking, 3)

	// 11. URL matching covers scheme-only https://, multi-label wildcards, and numeric port 443 normalization.
	assert.Equal(t, credMatchWildcard, classifyCredentialURLPattern("https://", "github.com"))
	assert.Equal(t, credMatchHost, classifyCredentialURLPattern("https://*.ghe.com", "tenant.ghe.com"))
	assert.Equal(t, credMatchHost, classifyCredentialURLPattern("https://gist.*.ghe.com", "gist.team.ghe.com"))
	assert.Equal(t, credMatchNone, classifyCredentialURLPattern("https://*.ghe.com", "a.b.ghe.com"))
	assert.Equal(t, credMatchNone, classifyCredentialURLPattern("https://github.com:8443", "github.com"))
	assert.Equal(t, credMatchHost, classifyCredentialURLPattern("https://github.com:443", "github.com"))
	assert.Equal(t, credMatchHost, classifyCredentialURLPattern("https://github.com:0443", "github.com"))

	// 12. A path-specific empty `helper =` reset does not clear host-wide non-gh helpers.
	runGit(t, gitPath, repoDir, "config", "--local", "--unset-all", "credential.https://github.com.username")
	require.NoError(t, os.WriteFile(globalGitCfg, []byte(
		"[credential]\n\thelper = store\n"+
			"[credential \"https://ghe.internal/org/special\"]\n\thelper =\n",
	), 0o600))
	report, err = InspectCredentialHelpers(ctx, store, gc, InspectOptions{
		Host:      "ghe.internal",
		Account:   "alice",
		ScopeDirs: []string{repoDir},
	})
	require.NoError(t, err)
	assert.Empty(t, report.Blocking)
	require.Len(t, report.Overridable, 1)
	assert.Equal(t, "store", report.Overridable[0].Value)

	// 13. A compatible path-scoped `!gh auth git-credential` helper in local scope is not flagged as Blocking.
	require.NoError(t, os.WriteFile(globalGitCfg, nil, 0o600))
	runGit(t, gitPath, repoDir, "config", "--local", "credential.https://github.com/org/repo.helper", "!'/usr/local/bin/gh' auth git-credential")
	report, err = InspectCredentialHelpers(ctx, store, gc, InspectOptions{
		Host:      "github.com",
		Account:   "alice",
		ScopeDirs: []string{repoDir},
	})
	require.NoError(t, err)
	assert.True(t, report.Clean())

	// 14. Rebinding an already-bound repo does not re-flag pre-include global helpers,
	// while an unbound repo still reports them as Overridable.
	runGit(t, gitPath, repoDir, "config", "--local", "--unset-all", "credential.https://github.com/org/repo.helper")
	require.NoError(t, os.WriteFile(globalGitCfg, []byte(
		"[credential]\n\thelper = osxkeychain\n"+
			"[include]\n\tpath = \""+authCanon+"\"\n",
	), 0o600))
	report, err = InspectCredentialHelpers(ctx, store, gc, InspectOptions{
		Host:      "github.com",
		Account:   "alice",
		ScopeDirs: []string{repoDir},
	})
	require.NoError(t, err)
	assert.True(t, report.Clean(), "already-bound repo with managed reset should not re-prompt")

	unboundRepo := filepath.Join(tmp, "unbound-repo")
	require.NoError(t, os.MkdirAll(unboundRepo, 0o755))
	runGit(t, gitPath, unboundRepo, "init", "-q")
	report, err = InspectCredentialHelpers(ctx, store, gc, InspectOptions{
		Host:      "github.com",
		Account:   "alice",
		ScopeDirs: []string{unboundRepo},
	})
	require.NoError(t, err)
	assert.Empty(t, report.Blocking)
	require.Len(t, report.Overridable, 1)
	assert.Equal(t, "osxkeychain", report.Overridable[0].Value)
}

func TestScopeProviderReadOnlyConfigDirWithLeftoverLock(t *testing.T) {
	store, tmp, _ := newIsolatedTestStore(t)
	ctx := context.Background()

	// Creating an identity leaves identities.lock on disk without auth.gitconfig.
	_, err := store.CreateIdentity(ctx, Identity{Name: "work", Host: "github.com", Account: "bob"})
	require.NoError(t, err)
	_, err = os.Stat(store.lockPath())
	require.NoError(t, err)
	_, err = os.Stat(store.AuthConfigPath())
	require.True(t, os.IsNotExist(err))

	cfgDir := filepath.Dir(store.AuthConfigPath())
	if runtime.GOOS != "windows" {
		require.NoError(t, os.Chmod(store.lockPath(), 0o400))
		require.NoError(t, os.Chmod(cfgDir, 0o500))
		t.Cleanup(func() {
			_ = os.Chmod(cfgDir, 0o700)
			_ = os.Chmod(store.lockPath(), 0o600)
		})
	}

	badGC := &git.Client{GitPath: filepath.Join(tmp, "no-such-git")}
	sp := NewScopeProvider(store, badGC, func() (string, error) { return tmp, nil })
	match, ok, err := sp.ResolveScope(ctx, "github.com")
	require.NoError(t, err)
	assert.False(t, ok)
	assert.Equal(t, authresolve.ScopeMatch{}, match)
}

func TestDiscoverChildRepoScopeDirs(t *testing.T) {
	git.IsolateConfig(t)
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not found in PATH")
	}

	ctx := context.Background()
	gc := &git.Client{GitPath: gitPath}
	t.Run("finds nested standalone repositories", func(t *testing.T) {
		workDir := filepath.Join(t.TempDir(), "work")
		outerRepo := filepath.Join(workDir, "outer")
		nestedRepo := filepath.Join(outerRepo, "nested")
		require.NoError(t, os.MkdirAll(nestedRepo, 0o755))
		runGit(t, gitPath, outerRepo, "init", "-q")
		runGit(t, gitPath, nestedRepo, "init", "-q")

		discovery := DiscoverChildRepoScopeDirs(ctx, gc, workDir)
		canonOuter, err := CanonicalizeFSPath(outerRepo)
		require.NoError(t, err)
		canonNested, err := CanonicalizeFSPath(nestedRepo)
		require.NoError(t, err)
		assert.Contains(t, discovery.ScopeDirs, canonOuter)
		assert.Contains(t, discovery.ScopeDirs, canonNested)
		assert.False(t, discovery.Partial)
	})

	tests := []struct {
		name        string
		setup       func(*testing.T, string)
		wantPartial bool
	}{
		{name: "empty depth-limit leaf"},
		{
			name: "files-only depth-limit leaf",
			setup: func(t *testing.T, leaf string) {
				require.NoError(t, os.WriteFile(filepath.Join(leaf, "source.go"), []byte("package leaf\n"), 0o600))
			},
		},
		{
			name: "excluded-only depth-limit leaf",
			setup: func(t *testing.T, leaf string) {
				runGit(t, gitPath, leaf, "init", "-q")
				for name := range skippedChildWalkDirs {
					require.NoError(t, os.MkdirAll(filepath.Join(leaf, name), 0o755))
				}
			},
		},
		{
			name: "symlink-only depth-limit leaf",
			setup: func(t *testing.T, leaf string) {
				if runtime.GOOS == "windows" {
					t.Skip("symlink test requires Unix symlink permissions")
				}
				require.NoError(t, os.Symlink(t.TempDir(), filepath.Join(leaf, "outside")))
			},
		},
		{
			name: "eligible directory beyond depth limit",
			setup: func(t *testing.T, leaf string) {
				require.NoError(t, os.Mkdir(filepath.Join(leaf, "unsearched"), 0o755))
			},
			wantPartial: true,
		},
		{
			name: "unreadable depth-limit leaf",
			setup: func(t *testing.T, leaf string) {
				if runtime.GOOS == "windows" {
					t.Skip("Unix directory permissions are required")
				}
				require.NoError(t, os.Chmod(leaf, 0))
				t.Cleanup(func() { _ = os.Chmod(leaf, 0o700) })
				if _, err := os.ReadDir(leaf); err == nil {
					t.Skip("directory remains readable with this user's permissions")
				}
			},
			wantPartial: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			leaf := root
			for range maxChildRepoWalkDepth {
				leaf = filepath.Join(leaf, "level")
			}
			require.NoError(t, os.MkdirAll(leaf, 0o755))
			if tt.setup != nil {
				tt.setup(t, leaf)
			}
			discovery := DiscoverChildRepoScopeDirs(ctx, gc, root)
			assert.Equal(t, tt.wantPartial, discovery.Partial)
		})
	}
}

func TestScopeProviderOwnerResolutionAndPrecedence(t *testing.T) {
	git.IsolateConfig(t)
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not found in PATH")
	}

	ctx := context.Background()
	tmp := t.TempDir()
	cfgDir := filepath.Join(tmp, "gh-config")
	globalGitCfg := filepath.Join(tmp, "global.gitconfig")
	t.Setenv("GIT_CONFIG_GLOBAL", globalGitCfg)

	gc := &git.Client{GitPath: gitPath, GhPath: "/usr/local/bin/gh"}
	store := NewStore(StoreOptions{
		ConfigDir: cfgDir,
		GhPath:    "/usr/local/bin/gh",
		GitClient: gc,
	})

	// Zero subprocesses when no owner bindings exist.
	badGC := &git.Client{GitPath: filepath.Join(tmp, "no-such-git")}
	spEmpty := NewScopeProvider(store, badGC, func() (string, error) { return tmp, nil })
	assert.False(t, spEmpty.HasOwnerBindings("github.com"))

	for _, id := range []Identity{
		{Name: "acme-id", Host: "github.com", Account: "bob"},
		{Name: "beta-id", Host: "github.com", Account: "carol"},
		{Name: "dir-id", Host: "github.com", Account: "dave"},
		{Name: "repo-id", Host: "github.com", Account: "erin"},
	} {
		_, err := store.CreateIdentity(ctx, id)
		require.NoError(t, err)
	}

	require.NoError(t, store.SetBinding(ctx, Binding{Identity: "acme-id", Host: "github.com", Kind: ScopeOwner, Path: "acme"}))
	require.NoError(t, store.SetBinding(ctx, Binding{Identity: "beta-id", Host: "github.com", Kind: ScopeOwner, Path: "beta"}))

	// Explicit owner fast path works without spawning git when only owner bindings exist.
	spOwnerOnly := NewScopeProvider(store, badGC, func() (string, error) { return tmp, nil })
	assert.True(t, spOwnerOnly.HasOwnerBindings("github.com"))
	assert.False(t, spOwnerOnly.HasOwnerBindings("enterprise.internal"))
	match, ok, err := spOwnerOnly.ResolveScopeForOwner(ctx, "github.com", "ACME")
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, authresolve.SourceBindingOwner, match.Source)
	assert.Equal(t, "acme-id", match.Identity)
	assert.Equal(t, "bob", match.Account)
	assert.Equal(t, "acme", match.ScopePath)

	// Implicit remote owner resolution inside repos: unique, ambiguous, and repo/dir precedence.
	dirBound := filepath.Join(tmp, "dir-bound")
	acmeRepo := filepath.Join(tmp, "acme-repo")
	ambigRepo := filepath.Join(tmp, "ambig-repo")
	dirChildRepo := filepath.Join(dirBound, "acme-in-dir")
	repoBoundRepo := filepath.Join(dirBound, "acme-repo-bound")
	for _, d := range []string{acmeRepo, ambigRepo, dirChildRepo, repoBoundRepo} {
		require.NoError(t, os.MkdirAll(d, 0o755))
		runGit(t, gitPath, d, "init", "-q")
	}
	runGit(t, gitPath, acmeRepo, "remote", "add", "origin", "https://github.com/AcMe/app.git")
	runGit(t, gitPath, ambigRepo, "remote", "add", "origin", "https://github.com/acme/app.git")
	runGit(t, gitPath, ambigRepo, "remote", "add", "upstream", "https://github.com/beta/app.git")
	runGit(t, gitPath, dirChildRepo, "remote", "add", "origin", "https://github.com/acme/app.git")
	runGit(t, gitPath, repoBoundRepo, "remote", "add", "origin", "https://github.com/acme/app.git")

	require.NoError(t, store.SetBinding(ctx, Binding{Identity: "dir-id", Host: "github.com", Kind: ScopeDirectory, Path: dirBound}))
	require.NoError(t, store.SetBinding(ctx, Binding{Identity: "repo-id", Host: "github.com", Kind: ScopeRepository, Path: filepath.Join(repoBoundRepo, ".git")}))

	// Owner binding wins in unbound acme repo.
	spAcme := NewScopeProvider(store, gc, func() (string, error) { return acmeRepo, nil })
	match, ok, err = spAcme.ResolveScope(ctx, "github.com")
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, authresolve.SourceBindingOwner, match.Source)
	assert.Equal(t, "acme-id", match.Identity)

	// Ambiguous multi-owner repo returns AmbiguousOwnerBindingError.
	spAmbig := NewScopeProvider(store, gc, func() (string, error) { return ambigRepo, nil })
	_, _, err = spAmbig.ResolveScope(ctx, "github.com")
	var ambigErr *authresolve.AmbiguousOwnerBindingError
	require.ErrorAs(t, err, &ambigErr)
	assert.Equal(t, []string{"acme", "beta"}, ambigErr.Owners)
	assert.Equal(t, []string{"acme-id", "beta-id"}, ambigErr.Identities)

	// Explicit owner disambiguates even inside ambiguous repo.
	match, ok, err = spAmbig.ResolveScopeForOwner(ctx, "github.com", "beta")
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, "beta-id", match.Identity)

	// ResolvePathScope skips ambiguous owner bindings while still resolving directory/repo bindings.
	_, ok, err = spAmbig.ResolvePathScope(ctx, "github.com")
	require.NoError(t, err)
	assert.False(t, ok)

	// Directory binding beats owner binding.
	spDir := NewScopeProvider(store, gc, func() (string, error) { return dirChildRepo, nil })
	match, ok, err = spDir.ResolveScope(ctx, "github.com")
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, authresolve.SourceBindingDirectory, match.Source)
	assert.Equal(t, "dir-id", match.Identity)

	// Repository binding beats both directory and owner binding (even with explicit owner).
	spRepo := NewScopeProvider(store, gc, func() (string, error) { return repoBoundRepo, nil })
	match, ok, err = spRepo.ResolveScopeForOwner(ctx, "github.com", "acme")
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, authresolve.SourceBindingRepository, match.Source)
	assert.Equal(t, "repo-id", match.Identity)

	// Owner binding still applies inside a submodule (matching Git's hasconfig:remote.*.url:),
	// even though directory bindings are excluded for submodules.
	subOrigin := filepath.Join(tmp, "sub-origin")
	require.NoError(t, os.MkdirAll(subOrigin, 0o755))
	runGit(t, gitPath, subOrigin, "init", "-q")
	runGit(t, gitPath, subOrigin, "config", "user.name", "Test")
	runGit(t, gitPath, subOrigin, "config", "user.email", "test@example.com")
	runGit(t, gitPath, subOrigin, "commit", "--allow-empty", "-m", "init")

	superRepo := filepath.Join(dirBound, "super")
	require.NoError(t, os.MkdirAll(superRepo, 0o755))
	runGit(t, gitPath, superRepo, "init", "-q")
	runGit(t, gitPath, superRepo, "config", "user.name", "Test")
	runGit(t, gitPath, superRepo, "config", "user.email", "test@example.com")
	runGit(t, gitPath, superRepo, "-c", "protocol.file.allow=always", "submodule", "add", subOrigin, "libs/acme-lib")
	subDir := filepath.Join(superRepo, "libs", "acme-lib")
	runGit(t, gitPath, subDir, "remote", "set-url", "origin", "https://github.com/acme/lib.git")

	spSub := NewScopeProvider(store, gc, func() (string, error) { return subDir, nil })
	match, ok, err = spSub.ResolveScope(ctx, "github.com")
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, authresolve.SourceBindingOwner, match.Source)
	assert.Equal(t, "acme-id", match.Identity)

	// GlobalOnly helper inspection ignores local repo config and detects global helpers even when invoked with GIT_DIR set.
	require.NoError(t, os.WriteFile(globalGitCfg, []byte("[credential]\n\thelper = osxkeychain\n"), 0o600))
	runGit(t, gitPath, acmeRepo, "config", "--local", "credential.https://github.com.username", "blocking-local-user")
	t.Setenv("GIT_DIR", filepath.Join(acmeRepo, ".git"))
	t.Setenv("GIT_WORK_TREE", acmeRepo)
	rep, err := InspectCredentialHelpers(ctx, store, gc, InspectOptions{
		Host:       "github.com",
		Account:    "bob",
		GlobalOnly: true,
	})
	require.NoError(t, err)
	assert.Empty(t, rep.Blocking)
	require.Len(t, rep.Overridable, 1)
	assert.Equal(t, "osxkeychain", rep.Overridable[0].Value)

	// GlobalOnly resolves relative GIT_CONFIG_GLOBAL against cwd and unsets GIT_CONFIG so it cannot mask global helpers.
	relDir := filepath.Join(tmp, "rel-env")
	require.NoError(t, os.MkdirAll(relDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(relDir, "rel-global.gitconfig"), []byte("[credential]\n\thelper = store\n"), 0o600))
	emptyGitConfig := filepath.Join(relDir, "mask.gitconfig")
	require.NoError(t, os.WriteFile(emptyGitConfig, []byte(""), 0o600))
	t.Chdir(relDir)
	t.Setenv("GIT_CONFIG_GLOBAL", "rel-global.gitconfig")
	t.Setenv("GIT_CONFIG", emptyGitConfig)
	repRel, err := InspectCredentialHelpers(ctx, store, gc, InspectOptions{
		Host:       "github.com",
		Account:    "bob",
		GlobalOnly: true,
	})
	require.NoError(t, err)
	assert.Empty(t, repRel.Blocking)
	require.Len(t, repRel.Overridable, 1)
	assert.Equal(t, "store", repRel.Overridable[0].Value)
}

func TestForkCheckoutTwoBoundOwnersDisambiguation(t *testing.T) {
	git.IsolateConfig(t)
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not found in PATH")
	}

	ctx := t.Context()
	tmp := t.TempDir()
	globalGitCfg := filepath.Join(tmp, "global.gitconfig")
	t.Setenv("GIT_CONFIG_GLOBAL", globalGitCfg)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	for _, k := range []string{"GH_TOKEN", "GITHUB_TOKEN", "GH_ENTERPRISE_TOKEN", "GITHUB_ENTERPRISE_TOKEN", "GH_ACCOUNT"} {
		t.Setenv(k, "")
	}

	cfg, _ := config.NewIsolatedTestConfig(t, "")
	_, err = cfg.Authentication().Login("github.com", "alice", "TOK_ALICE", "https", false)
	require.NoError(t, err)
	_, err = cfg.Authentication().Login("github.com", "bob", "TOK_BOB", "https", false)
	require.NoError(t, err)
	_, err = cfg.Authentication().Login("github.com", "carol", "TOK_CAROL", "https", false)
	require.NoError(t, err)
	require.NoError(t, cfg.Authentication().SwitchUser("github.com", "alice"))

	gc := &git.Client{GitPath: gitPath, GhPath: "/usr/local/bin/gh"}
	store := NewStore(StoreOptions{
		ConfigDir:       filepath.Join(tmp, "gh-config"),
		GhPath:          "/usr/local/bin/gh",
		GitClient:       gc,
		GlobalGitConfig: globalGitCfg,
	})
	_, err = store.CreateIdentity(ctx, Identity{Name: "acme-bob", Host: "github.com", Account: "bob"})
	require.NoError(t, err)
	_, err = store.CreateIdentity(ctx, Identity{Name: "personal-alice", Host: "github.com", Account: "alice"})
	require.NoError(t, err)
	require.NoError(t, store.SetBinding(ctx, Binding{Identity: "acme-bob", Host: "github.com", Kind: ScopeOwner, Path: "acme"}))
	require.NoError(t, store.SetBinding(ctx, Binding{Identity: "personal-alice", Host: "github.com", Kind: ScopeOwner, Path: "personal"}))

	forkRepo := filepath.Join(tmp, "fork-repo")
	require.NoError(t, os.MkdirAll(forkRepo, 0o755))
	runGit(t, gitPath, forkRepo, "init", "-q")
	runGit(t, gitPath, forkRepo, "remote", "add", "origin", "https://github.com/personal/app.git")
	runGit(t, gitPath, forkRepo, "remote", "add", "upstream", "https://github.com/acme/app.git")

	newResolver := func() *authresolve.Resolver {
		r := authresolve.New(func() (gh.Config, error) { return cfg, nil })
		r.SetScopeProvider(NewScopeProvider(store, gc, func() (string, error) { return forkRepo, nil }))
		return r
	}
	r := newResolver()

	// 1. Explicit-owner REST and GraphQL requests succeed as the targeted owner's account.
	restAcme, err := http.NewRequest(http.MethodGet, "https://api.github.com/repos/acme/app", nil)
	require.NoError(t, err)
	cred, _, err := r.ActiveTokenWithRefreshForRequest(ctx, "github.com", restAcme)
	require.NoError(t, err)
	assert.Equal(t, "TOK_BOB", cred.Token)

	gqlAcme, err := http.NewRequest(http.MethodPost, "https://api.github.com/graphql", strings.NewReader(`{"query":"{ repository(owner:\"acme\", name:\"app\") { id } }"}`))
	require.NoError(t, err)
	cred, _, err = r.ActiveTokenWithRefreshForRequest(ctx, "github.com", gqlAcme)
	require.NoError(t, err)
	assert.Equal(t, "TOK_BOB", cred.Token)

	restPersonal, err := http.NewRequest(http.MethodGet, "https://api.github.com/repos/personal/app", nil)
	require.NoError(t, err)
	cred, _, err = r.ActiveTokenWithRefreshForRequest(ctx, "github.com", restPersonal)
	require.NoError(t, err)
	assert.Equal(t, "TOK_ALICE", cred.Token)

	// 2. Ownerless REST and GraphQL requests fail closed with AmbiguousOwnerBindingError.
	ownerlessREST, err := http.NewRequest(http.MethodGet, "https://api.github.com/user", nil)
	require.NoError(t, err)
	_, _, err = r.ActiveTokenWithRefreshForRequest(ctx, "github.com", ownerlessREST)
	var ambigErr *authresolve.AmbiguousOwnerBindingError
	require.ErrorAs(t, err, &ambigErr)
	assert.ErrorIs(t, err, pkgauth.ErrMustAbort)
	assert.Equal(t, []string{"acme", "personal"}, ambigErr.Owners)

	ownerlessGQL, err := http.NewRequest(http.MethodPost, "https://api.github.com/graphql", strings.NewReader(`{"query":"{ viewer { login } }"}`))
	require.NoError(t, err)
	_, _, err = r.ActiveTokenWithRefreshForRequest(ctx, "github.com", ownerlessGQL)
	require.ErrorAs(t, err, &ambigErr)
	assert.ErrorIs(t, err, pkgauth.ErrMustAbort)

	// 3a. SetDefaultOwner (from -R / GH_REPO) resolves ownerless ambiguity cleanly.
	r.SetDefaultOwner("github.com", "acme")
	cred, _, err = r.ActiveTokenWithRefreshForRequest(ctx, "github.com", ownerlessREST)
	require.NoError(t, err)
	assert.Equal(t, "TOK_BOB", cred.Token)

	ownerlessGQL2, err := http.NewRequest(http.MethodPost, "https://api.github.com/graphql", strings.NewReader(`{"query":"{ viewer { login } }"}`))
	require.NoError(t, err)
	cred, _, err = r.ActiveTokenWithRefreshForRequest(ctx, "github.com", ownerlessGQL2)
	require.NoError(t, err)
	assert.Equal(t, "TOK_BOB", cred.Token)
	r.SetDefaultOwner("", "")

	// 3b. Explicit --account override resolves ownerless ambiguity cleanly.
	r.SetSelection(authresolve.Selection{Account: "carol", Source: authresolve.SourceFlag})
	cred, _, err = r.ActiveTokenWithRefreshForRequest(ctx, "github.com", ownerlessREST)
	require.NoError(t, err)
	assert.Equal(t, "TOK_CAROL", cred.Token)
	r.SetSelection(authresolve.Selection{})

	// 3c. Adding a repository binding resolves ownerless ambiguity cleanly.
	forkScope, err := ResolveRepoScope(ctx, gc, forkRepo)
	require.NoError(t, err)
	require.NoError(t, store.SetBinding(ctx, Binding{
		Identity: "acme-bob",
		Host:     "github.com",
		Kind:     ScopeRepository,
		Path:     forkScope.CommonDir,
	}))
	rBound := newResolver()
	cred, _, err = rBound.ActiveTokenWithRefreshForRequest(ctx, "github.com", ownerlessREST)
	require.NoError(t, err)
	assert.Equal(t, "TOK_BOB", cred.Token)

	ownerlessGQL3, err := http.NewRequest(http.MethodPost, "https://api.github.com/graphql", strings.NewReader(`{"query":"{ viewer { login } }"}`))
	require.NoError(t, err)
	cred, _, err = rBound.ActiveTokenWithRefreshForRequest(ctx, "github.com", ownerlessGQL3)
	require.NoError(t, err)
	assert.Equal(t, "TOK_BOB", cred.Token)
}
