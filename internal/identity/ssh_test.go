package identity

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/cli/cli/v2/git"
	"github.com/cli/cli/v2/internal/authresolve"
	"github.com/cli/cli/v2/internal/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseSSHInvocationAndRemoteOwner(t *testing.T) {
	t.Run("parses OpenSSH flags taking arguments, bundled flags, -- terminator, and URI destinations", func(t *testing.T) {
		tests := []struct {
			name      string
			args      []string
			wantFound bool
			wantIdx   int
			wantHost  string
			wantUser  string
			wantOwner string
			rewritten string
		}{
			{
				name:      "standard git ssh invocation with -o",
				args:      []string{"-o", "SendEnv=GIT_PROTOCOL", "git@github.com", "git-upload-pack 'AcMe/app.git'"},
				wantFound: true,
				wantIdx:   2,
				wantHost:  "github.com",
				wantUser:  "git",
				wantOwner: "acme",
				rewritten: "git@github-work",
			},
			{
				name:      "attached option args and bundled boolean flags",
				args:      []string{"-4Tv", "-p443", "-oSendEnv=GIT_PROTOCOL", "-i", "/key", "git@ssh.github.com", "git-receive-pack '/My-Org/repo.git'"},
				wantFound: true,
				wantIdx:   5,
				wantHost:  "ssh.github.com",
				wantUser:  "git",
				wantOwner: "my-org",
				rewritten: "git@github-work",
			},
			{
				name:      "git-lfs-authenticate single string extracts owner",
				args:      []string{"git@github.com", "git-lfs-authenticate 'AcMe/app.git' download"},
				wantFound: true,
				wantIdx:   0,
				wantHost:  "github.com",
				wantUser:  "git",
				wantOwner: "acme",
				rewritten: "git@github-work",
			},
			{
				name:      "git-lfs-transfer split args extracts owner",
				args:      []string{"git@github.com", "git-lfs-transfer", "acme/app.git", "upload"},
				wantFound: true,
				wantIdx:   0,
				wantHost:  "github.com",
				wantUser:  "git",
				wantOwner: "acme",
				rewritten: "git@github-work",
			},
			{
				name:      "double dash terminator before bare host",
				args:      []string{"-v", "--", "github.com", "git-upload-pack", "'acme/repo.git'"},
				wantFound: true,
				wantIdx:   2,
				wantHost:  "github.com",
				wantUser:  "",
				wantOwner: "acme",
				rewritten: "github-work",
			},
			{
				name:      "ssh:// URI destination preserves non-443 port and username",
				args:      []string{"ssh://git@github.com:2222", "git-upload-pack 'acme/app.git'"},
				wantFound: true,
				wantIdx:   0,
				wantHost:  "github.com",
				wantUser:  "git",
				wantOwner: "acme",
				rewritten: "ssh://git@github-work:2222",
			},
			{
				name:      "ssh://ssh.github.com:443 strips port 443 on alias rewrite",
				args:      []string{"ssh://git@ssh.github.com:443", "git-upload-pack 'acme/app.git'"},
				wantFound: true,
				wantIdx:   0,
				wantHost:  "ssh.github.com",
				wantUser:  "git",
				wantOwner: "acme",
				rewritten: "ssh://git@github-work",
			},
			{
				name:      "version flag only has no destination",
				args:      []string{"-V"},
				wantFound: false,
			},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				got := parseSSHInvocation(tt.args)
				assert.Equal(t, tt.wantFound, got.found)
				if !tt.wantFound {
					return
				}
				assert.Equal(t, tt.wantIdx, got.destIdx)
				assert.Equal(t, tt.wantHost, got.host)
				assert.Equal(t, tt.wantUser, got.user)
				assert.Equal(t, tt.wantOwner, extractSSHRemoteOwner(got.remoteArgs))
				strip443 := isSSH443Host(got.host)
				assert.Equal(t, tt.rewritten, rewriteSSHDestination(got, "github-work", strip443))
			})
		}
	})

	t.Run("rewriteSSHArgs strips -p 443 and -p443 when rewriting ssh.github.com or ssh.<tenant>.ghe.com", func(t *testing.T) {
		p1 := parseSSHInvocation([]string{"-p", "443", "-o", "SendEnv=GIT_PROTOCOL", "git@ssh.github.com", "git-upload-pack 'acme/app.git'"})
		assert.Equal(t, []string{"-o", "SendEnv=GIT_PROTOCOL", "git@github-work", "git-upload-pack 'acme/app.git'"}, rewriteSSHArgs([]string{"-p", "443", "-o", "SendEnv=GIT_PROTOCOL", "git@ssh.github.com", "git-upload-pack 'acme/app.git'"}, p1, "github-work"))

		p2 := parseSSHInvocation([]string{"-4p443", "git@ssh.corp.ghe.com", "git-upload-pack 'acme/app.git'"})
		assert.Equal(t, []string{"-4", "git@ghe-work", "git-upload-pack 'acme/app.git'"}, rewriteSSHArgs([]string{"-4p443", "git@ssh.corp.ghe.com", "git-upload-pack 'acme/app.git'"}, p2, "ghe-work"))

		// Non-443 port is preserved.
		p3 := parseSSHInvocation([]string{"-p", "2222", "git@ssh.github.com", "git-upload-pack 'acme/app.git'"})
		assert.Equal(t, []string{"-p", "2222", "git@github-work", "git-upload-pack 'acme/app.git'"}, rewriteSSHArgs([]string{"-p", "2222", "git@ssh.github.com", "git-upload-pack 'acme/app.git'"}, p3, "github-work"))
	})
}

func TestRouteSSHInvocationIsolationAndPrecedence(t *testing.T) {
	git.IsolateConfig(t)
	gitPath, err := exec.LookPath("git")
	require.NoError(t, err)
	ctx := t.Context()

	store, tmp, globalGitCfg := newIsolatedTestStore(t)
	gc := &git.Client{GitPath: gitPath, GhPath: "/usr/local/bin/gh"}
	cfg, _ := config.NewIsolatedTestConfig(t, "")
	_, err = cfg.Authentication().Login("github.com", "alice", "ALICE_TOK", "ssh", false)
	require.NoError(t, err)
	_, err = cfg.Authentication().Login("github.com", "bob", "BOB_TOK", "ssh", false)
	require.NoError(t, err)

	// Identities:
	// - work-ssh (bob, SSHHost: github-work)
	// - https-only (alice, no SSHHost)
	_, err = store.CreateIdentity(ctx, Identity{Name: "work-ssh", Host: "github.com", Account: "bob", SSHHost: "github-work"})
	require.NoError(t, err)
	_, err = store.CreateIdentity(ctx, Identity{Name: "https-only", Host: "github.com", Account: "alice"})
	require.NoError(t, err)

	workDir := filepath.Join(tmp, "work")
	nestedHTTPSRepo := filepath.Join(workDir, "https-repo")
	workRepo := filepath.Join(workDir, "ssh-repo")
	ownerForkRepo := filepath.Join(tmp, "owner-fork")
	for _, d := range []string{workDir, nestedHTTPSRepo, workRepo, ownerForkRepo} {
		require.NoError(t, os.MkdirAll(d, 0o755))
	}
	for _, r := range []string{nestedHTTPSRepo, workRepo, ownerForkRepo} {
		runGit(t, gitPath, r, "init", "-q")
	}

	// Bind workDir -> work-ssh, nestedHTTPSRepo -> https-only, owner acme -> work-ssh.
	require.NoError(t, store.SetBinding(ctx, Binding{Identity: "work-ssh", Host: "github.com", Kind: ScopeDirectory, Path: workDir}))
	require.NoError(t, store.SetBinding(ctx, Binding{Identity: "https-only", Host: "github.com", Kind: ScopeRepository, Path: filepath.Join(nestedHTTPSRepo, ".git")}))
	require.NoError(t, store.SetBinding(ctx, Binding{Identity: "work-ssh", Host: "github.com", Kind: ScopeOwner, Path: "acme"}))

	noEnv := func(string) (string, bool) { return "", false }
	makeOpts := func(dir string, args []string, env map[string]string) SSHRouteOptions {
		lookup := noEnv
		if env != nil {
			lookup = func(k string) (string, bool) {
				v, ok := env[k]
				return v, ok
			}
		}
		return SSHRouteOptions{
			Args:          args,
			Store:         store,
			ScopeProvider: NewScopeProvider(store, gc, func() (string, error) { return dir, nil }),
			AuthConfig:    cfg.Authentication(),
			GitClient:     gc,
			Cwd:           func() (string, error) { return dir, nil },
			EnvLookup:     lookup,
			Translator:    mapSSHTranslator{"custom-alias": "github.com"},
		}
	}

	t.Run("rewrites bound directory repo destination host and preserves flags", func(t *testing.T) {
		res, err := RouteSSHInvocation(ctx, makeOpts(workRepo, []string{"-o", "SendEnv=GIT_PROTOCOL", "git@github.com", "git-upload-pack 'any/app.git'"}, nil))
		require.NoError(t, err)
		assert.True(t, res.Rewritten)
		assert.Equal(t, []string{"ssh"}, res.Command)
		assert.Equal(t, []string{"-o", "SendEnv=GIT_PROTOCOL", "git@github-work", "git-upload-pack 'any/app.git'"}, res.Args)
	})

	t.Run("passes unbound non-GitHub host through unchanged even when an unused identity file is malformed", func(t *testing.T) {
		corruptPath := store.IdentityPath("corrupt-unused")
		require.NoError(t, os.WriteFile(corruptPath, []byte("[broken\n"), 0o600))
		t.Cleanup(func() { _ = os.Remove(corruptPath) })

		args := []string{"-o", "SendEnv=GIT_PROTOCOL", "git@gitlab.com", "git-upload-pack 'team/repo.git'"}
		res, err := RouteSSHInvocation(ctx, makeOpts(workRepo, args, nil))
		require.NoError(t, err)
		assert.False(t, res.Rewritten)
		assert.Equal(t, args, res.Args)

		// Also passes through unchanged when GH_ACCOUNT is set for an unrelated host.
		resWithAcc, err := RouteSSHInvocation(ctx, makeOpts(workRepo, args, map[string]string{"GH_ACCOUNT": "bob"}))
		require.NoError(t, err)
		assert.False(t, resWithAcc.Rewritten)
		assert.Equal(t, args, resWithAcc.Args)
	})

	t.Run("owner binding routes matching owner remote and passes unbound fork remote through unchanged", func(t *testing.T) {
		runGit(t, gitPath, ownerForkRepo, "remote", "add", "origin", "git@github.com:acme/app.git")
		runGit(t, gitPath, ownerForkRepo, "remote", "add", "upstream", "git@github.com:other-org/app.git")

		resBound, err := RouteSSHInvocation(ctx, makeOpts(ownerForkRepo, []string{"git@github.com", "git-upload-pack 'AcMe/app.git'"}, nil))
		require.NoError(t, err)
		assert.True(t, resBound.Rewritten)
		assert.Equal(t, []string{"git@github-work", "git-upload-pack 'AcMe/app.git'"}, resBound.Args)

		resUnbound, err := RouteSSHInvocation(ctx, makeOpts(ownerForkRepo, []string{"git@github.com", "git-upload-pack 'other-org/app.git'"}, nil))
		require.NoError(t, err)
		assert.False(t, resUnbound.Rewritten)
		assert.Equal(t, []string{"git@github.com", "git-upload-pack 'other-org/app.git'"}, resUnbound.Args)
	})

	t.Run("nested HTTPS-only repo inside SSH-enabled directory fails closed", func(t *testing.T) {
		_, err := RouteSSHInvocation(ctx, makeOpts(nestedHTTPSRepo, []string{"git@github.com", "git-upload-pack 'acme/app.git'"}, nil))
		require.Error(t, err)
		assert.Contains(t, err.Error(), `identity "https-only" has no SSH host alias`)
		assert.Contains(t, err.Error(), `gh auth identity edit https-only --ssh-host <alias>`)
	})

	t.Run("env token fails closed on bound scope or GH_ACCOUNT, passes unbound hosts through unchanged", func(t *testing.T) {
		t.Setenv("GH_TOKEN", "ENV_TOK")
		// Bound repo -> fails closed with actionable message.
		_, err := RouteSSHInvocation(ctx, makeOpts(workRepo, []string{"git@github.com", "git-upload-pack 'acme/app.git'"}, map[string]string{"GH_TOKEN": "ENV_TOK"}))
		require.ErrorContains(t, err, "cannot be applied to SSH")

		// GH_ACCOUNT on github.com -> fails closed.
		_, err = RouteSSHInvocation(ctx, makeOpts(tmp, []string{"git@github.com", "git-upload-pack 'other/app.git'"}, map[string]string{"GH_TOKEN": "ENV_TOK", "GH_ACCOUNT": "bob"}))
		require.ErrorContains(t, err, "cannot be applied to SSH")

		// Unbound remote in multi-remote fork -> passes through unchanged.
		unboundArgs := []string{"git@github.com", "git-upload-pack 'other-org/app.git'"}
		resUnbound, err := RouteSSHInvocation(ctx, makeOpts(ownerForkRepo, unboundArgs, map[string]string{"GH_TOKEN": "ENV_TOK"}))
		require.NoError(t, err)
		assert.False(t, resUnbound.Rewritten)
		assert.Equal(t, unboundArgs, resUnbound.Args)
	})

	t.Run("OpenSSH -G probe without remote command passes through unchanged", func(t *testing.T) {
		probeArgs := []string{"-G", "git@github.com"}
		res, err := RouteSSHInvocation(ctx, makeOpts(ownerForkRepo, probeArgs, nil))
		require.NoError(t, err)
		assert.False(t, res.Rewritten)
		assert.Equal(t, probeArgs, res.Args)
	})

	t.Run("fails closed when bound or GH_ACCOUNT account is logged out", func(t *testing.T) {
		loggedOutCfg, _ := config.NewIsolatedTestConfig(t, "")
		_, err := loggedOutCfg.Authentication().Login("github.com", "alice", "ALICE_TOK", "ssh", false)
		require.NoError(t, err)

		// Binding path: bob is logged out -> BoundAccountMissingError.
		optsBound := makeOpts(workRepo, []string{"git@github.com", "git-upload-pack 'acme/app.git'"}, nil)
		optsBound.AuthConfig = loggedOutCfg.Authentication()
		_, err = RouteSSHInvocation(ctx, optsBound)
		var missingErr *authresolve.BoundAccountMissingError
		require.ErrorAs(t, err, &missingErr)
		assert.Equal(t, "bob", missingErr.Account)

		// GH_ACCOUNT path: bob is logged out -> AccountNotFoundError.
		optsOverride := makeOpts(tmp, []string{"git@github.com", "git-upload-pack 'acme/app.git'"}, map[string]string{"GH_ACCOUNT": "bob"})
		optsOverride.AuthConfig = loggedOutCfg.Authentication()
		_, err = RouteSSHInvocation(ctx, optsOverride)
		var notFoundErr *authresolve.AccountNotFoundError
		require.ErrorAs(t, err, &notFoundErr)
		assert.Equal(t, "bob", notFoundErr.Account)
	})

	t.Run("treats *.ghe.com tenancy hosts as known hosts", func(t *testing.T) {
		optsTenancy := makeOpts(tmp, []string{"git@tenant.ghe.com", "git-upload-pack 'acme/app.git'"}, map[string]string{"GH_ACCOUNT": "bob"})
		_, err := RouteSSHInvocation(ctx, optsTenancy)
		var notFoundErr *authresolve.AccountNotFoundError
		require.ErrorAs(t, err, &notFoundErr)
		assert.Equal(t, "tenant.ghe.com", notFoundErr.Host)
		assert.Equal(t, "bob", notFoundErr.Account)
	})

	t.Run("gist.<host> SSH remote fails closed inside <host>-bound directory and owner scopes", func(t *testing.T) {
		_, err := RouteSSHInvocation(ctx, makeOpts(workRepo, []string{"git@gist.github.com", "git-upload-pack '123456.git'"}, nil))
		require.ErrorContains(t, err, "does not route gist.github.com SSH remotes")

		_, err = RouteSSHInvocation(ctx, makeOpts(ownerForkRepo, []string{"git@gist.github.com", "git-upload-pack '123456.git'"}, nil))
		require.ErrorContains(t, err, "does not route gist.github.com SSH remotes")
	})

	t.Run("GH_IDENTITY_SSH_IDENTITY routes matching host and ignores unrelated hosts", func(t *testing.T) {
		resMatch, err := RouteSSHInvocation(ctx, makeOpts(tmp, []string{"git@github.com", "git-upload-pack 'any/app.git'"}, map[string]string{
			EnvIdentitySSHIdentity: "work-ssh",
		}))
		require.NoError(t, err)
		assert.True(t, resMatch.Rewritten)
		assert.Equal(t, []string{"git@github-work", "git-upload-pack 'any/app.git'"}, resMatch.Args)

		resOther, err := RouteSSHInvocation(ctx, makeOpts(tmp, []string{"git@gitlab.com", "git-upload-pack 'team/app.git'"}, map[string]string{
			EnvIdentitySSHIdentity: "work-ssh",
		}))
		require.NoError(t, err)
		assert.False(t, resOther.Rewritten)
	})

	t.Run("GH_ACCOUNT selects matching SSHHost identity, fails closed when missing, and ignores unrelated hosts", func(t *testing.T) {
		resBob, err := RouteSSHInvocation(ctx, makeOpts(tmp, []string{"git@github.com", "git-upload-pack 'any/app.git'"}, map[string]string{"GH_ACCOUNT": "bob"}))
		require.NoError(t, err)
		assert.True(t, resBob.Rewritten)
		assert.Equal(t, []string{"git@github-work", "git-upload-pack 'any/app.git'"}, resBob.Args)

		// alice has no --ssh-host -> fail closed on github.com.
		_, err = RouteSSHInvocation(ctx, makeOpts(tmp, []string{"git@github.com", "git-upload-pack 'any/app.git'"}, map[string]string{"GH_ACCOUNT": "alice"}))
		require.Error(t, err)
		assert.Contains(t, err.Error(), `no identity with `+"`--ssh-host`"+` found for github.com account "alice"`)

		// Unrelated gitlab.com passes through unchanged even with GH_ACCOUNT set.
		resGitLab, err := RouteSSHInvocation(ctx, makeOpts(tmp, []string{"git@gitlab.com", "git-upload-pack 'team/repo.git'"}, map[string]string{"GH_ACCOUNT": "alice"}))
		require.NoError(t, err)
		assert.False(t, resGitLab.Rewritten)
	})

	t.Run("chains compatible underlying SSH command and blocks recursion, shell chars, and unsupported ssh.variant", func(t *testing.T) {
		// GH_IDENTITY_SSH_COMMAND takes precedence over GIT_SSH_COMMAND and core.sshCommand.
		res, err := RouteSSHInvocation(ctx, makeOpts(workRepo, []string{"git@github.com", "git-upload-pack 'acme/app.git'"}, map[string]string{
			EnvIdentitySSHCommand: "ssh -o BatchMode=yes",
			"GIT_SSH_COMMAND":     "'/usr/local/bin/gh' auth git-ssh",
		}))
		require.NoError(t, err)
		assert.Equal(t, []string{"ssh", "-o", "BatchMode=yes"}, res.Command)

		// Recursion guard env fails closed.
		_, err = RouteSSHInvocation(ctx, makeOpts(workRepo, []string{"git@github.com"}, map[string]string{
			EnvGitSSHActive: "1",
		}))
		require.ErrorContains(t, err, "recursive")

		// Shell operators in GH_IDENTITY_SSH_COMMAND fail closed.
		_, err = RouteSSHInvocation(ctx, makeOpts(workRepo, []string{"git@github.com"}, map[string]string{
			EnvIdentitySSHCommand: "ssh -i key; evil",
		}))
		require.ErrorContains(t, err, "shell operators")

		// Unsupported GIT_SSH_VARIANT fails closed.
		_, err = RouteSSHInvocation(ctx, makeOpts(workRepo, []string{"git@github.com"}, map[string]string{
			"GIT_SSH_VARIANT": "plink",
		}))
		require.ErrorContains(t, err, "unsupported GIT_SSH_VARIANT")

		// Plink executables are rejected via both GIT_SSH and core.sshCommand / GH_IDENTITY_SSH_COMMAND.
		_, err = RouteSSHInvocation(ctx, makeOpts(workRepo, []string{"git@github.com"}, map[string]string{
			"GIT_SSH": "plink.exe",
		}))
		require.ErrorContains(t, err, "unsupported")
		_, err = RouteSSHInvocation(ctx, makeOpts(workRepo, []string{"git@github.com"}, map[string]string{
			EnvIdentitySSHCommand: "plink",
		}))
		require.ErrorContains(t, err, "unsupported")

		// Compatible pre-include global core.sshCommand is chained when no env command is set.
		prevGlobal, readErr := os.ReadFile(globalGitCfg)
		require.NoError(t, readErr)
		t.Cleanup(func() { _ = os.WriteFile(globalGitCfg, prevGlobal, 0o600) })
		require.NoError(t, os.WriteFile(globalGitCfg, append([]byte("[core]\n\tsshCommand = ssh -o ServerAliveInterval=30\n"), prevGlobal...), 0o600))
		resChained, err := RouteSSHInvocation(ctx, makeOpts(workRepo, []string{"git@github.com", "git-upload-pack 'acme/app.git'"}, nil))
		require.NoError(t, err)
		assert.Equal(t, []string{"ssh", "-o", "ServerAliveInterval=30"}, resChained.Command)
	})

	t.Run("fails closed on conflicting SSHHost alias collision across different accounts", func(t *testing.T) {
		_, err := store.CreateIdentity(ctx, Identity{Name: "alice-conflict", Host: "github.com", Account: "alice", SSHHost: "GitHub-Work"})
		require.NoError(t, err)
		t.Cleanup(func() { _, _, _ = store.DeleteIdentity(ctx, "alice-conflict") })

		_, err = RouteSSHInvocation(ctx, makeOpts(workRepo, []string{"git@github.com", "git-upload-pack 'acme/app.git'"}, nil))
		require.ErrorContains(t, err, "conflicts with identity")
	})

	t.Run("pathless owner binding fails closed instead of guessing from cwd remotes", func(t *testing.T) {
		opts := makeOpts(ownerForkRepo, []string{"git@github.com"}, nil)
		opts.ScopeProvider = &stubFixedOwnerScopeProvider{
			match: authresolve.ScopeMatch{
				Identity:  "work-ssh",
				Host:      "github.com",
				Account:   "bob",
				Source:    authresolve.SourceBindingOwner,
				ScopePath: "acme",
			},
		}
		_, err := RouteSSHInvocation(ctx, opts)
		require.ErrorContains(t, err, "requires a remote repository path")
	})

	t.Run("ssh:// alias translation maps custom ~/.ssh/config alias back to canonical host", func(t *testing.T) {
		res, err := RouteSSHInvocation(ctx, makeOpts(workRepo, []string{"git@custom-alias", "git-upload-pack 'acme/app.git'"}, nil))
		require.NoError(t, err)
		assert.True(t, res.Rewritten)
		assert.Equal(t, "github.com", res.CanonicalHost)
		assert.Equal(t, []string{"git@github-work", "git-upload-pack 'acme/app.git'"}, res.Args)
	})

	t.Run("FormatGitSSHCommand and credentials/ssh/config.gitconfig normalize dot-dot paths identically", func(t *testing.T) {
		git.IsolateConfig(t)
		normTmp := t.TempDir()
		var resolvedTmp string
		var err error
		if isWindowsPlatform {
			resolvedTmp, err = filepath.Abs(normTmp)
		} else {
			resolvedTmp, err = filepath.EvalSymlinks(normTmp)
		}
		require.NoError(t, err)

		repoA := filepath.Join(normTmp, "repos", "repo-a")
		binDir := filepath.Join(normTmp, "gh-multi-account", "bin")
		require.NoError(t, os.MkdirAll(repoA, 0o755))
		require.NoError(t, os.MkdirAll(binDir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(binDir, "gh"), []byte("#!/bin/sh\n"), 0o755))

		sep := string(filepath.Separator)
		relDotDotGh := repoA + sep + ".." + sep + ".." + sep + "gh-multi-account" + sep + "bin" + sep + "gh"
		wantGh := filepath.Join(resolvedTmp, "gh-multi-account", "bin", "gh")
		wantSSHCmd := FormatGitSSHCommand(wantGh)

		assert.Equal(t, wantSSHCmd, FormatGitSSHCommand(relDotDotGh))
		assert.NotContains(t, FormatGitSSHCommand(relDotDotGh), "..")

		normGlobal := filepath.Join(normTmp, "global.gitconfig")
		t.Setenv("GIT_CONFIG_GLOBAL", normGlobal)
		t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
		normStore := NewStore(StoreOptions{
			ConfigDir:       filepath.Join(normTmp, "gh-config"),
			GhPath:          relDotDotGh,
			GitClient:       &git.Client{GitPath: gitPath, GhPath: relDotDotGh},
			GlobalGitConfig: normGlobal,
		})
		normStore.globalIncludeUpdater = func(context.Context, string, bool) error { return nil }

		_, err = normStore.CreateIdentityAndBind(ctx,
			Identity{Name: "ssh-norm", Host: "github.com", Account: "bob", SSHHost: "github-work"},
			Binding{Identity: "ssh-norm", Host: "github.com", Kind: ScopeOwner, Path: "acme"},
		)
		require.NoError(t, err)

		sshCfgBytes, err := os.ReadFile(normStore.SSHConfigPath())
		require.NoError(t, err)
		sshCfgText := string(sshCfgBytes)
		assert.NotContains(t, sshCfgText, "..")
		assert.Contains(t, sshCfgText, escapeGitConfigValue(wantSSHCmd))

		ownerCredBytes, err := os.ReadFile(normStore.CredentialOwnerPath("github.com"))
		require.NoError(t, err)
		ownerCredText := string(ownerCredBytes)
		assert.NotContains(t, ownerCredText, "..")
		assert.Contains(t, ownerCredText, filepath.ToSlash(wantGh))
	})
}

type stubFixedOwnerScopeProvider struct {
	match authresolve.ScopeMatch
}

func (s *stubFixedOwnerScopeProvider) ResolveScope(_ context.Context, _ string) (authresolve.ScopeMatch, bool, error) {
	return s.match, true, nil
}

func (s *stubFixedOwnerScopeProvider) ResolvePathScope(_ context.Context, _ string) (authresolve.ScopeMatch, bool, error) {
	return authresolve.ScopeMatch{}, false, nil
}

func (s *stubFixedOwnerScopeProvider) HasOwnerBindings(string) bool { return true }

func (s *stubFixedOwnerScopeProvider) ResolveScopeForOwner(ctx context.Context, host, _ string) (authresolve.ScopeMatch, bool, error) {
	return s.ResolveScope(ctx, host)
}

var _ SSHTranslator = mapSSHTranslator{}
