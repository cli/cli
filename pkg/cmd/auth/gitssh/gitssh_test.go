package gitssh

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/cli/cli/v2/git"
	"github.com/cli/cli/v2/internal/config"
	"github.com/cli/cli/v2/internal/gh"
	"github.com/cli/cli/v2/internal/identity"
	"github.com/cli/cli/v2/pkg/cmdutil"
	"github.com/cli/cli/v2/pkg/iostreams"
	ghssh "github.com/cli/go-gh/v2/pkg/ssh"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNewCmdGitSSH(t *testing.T) {
	tests := []struct {
		name     string
		args     []string
		wantArgs []string
	}{
		{
			name:     "passes OpenSSH flags and remote command through verbatim without flag parsing",
			args:     []string{"-o", "SendEnv=GIT_PROTOCOL", "-p", "443", "git@github.com", "git-upload-pack 'acme/app.git'"},
			wantArgs: []string{"-o", "SendEnv=GIT_PROTOCOL", "-p", "443", "git@github.com", "git-upload-pack 'acme/app.git'"},
		},
		{
			name:     "preserves --help and --account as raw SSH args",
			args:     []string{"--help", "--account", "alice", "git@github.com"},
			wantArgs: []string{"--help", "--account", "alice", "git@github.com"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ios, _, _, _ := iostreams.Test()
			f := &cmdutil.Factory{
				IOStreams: ios,
			}
			var gotOpts *GitSSHOptions
			cmd := NewCmdGitSSH(f, func(opts *GitSSHOptions) error {
				gotOpts = opts
				return nil
			})
			parent := &cobra.Command{Use: "auth"}
			parent.AddCommand(cmd)
			assert.True(t, cmd.Hidden)
			assert.True(t, cmd.DisableFlagParsing)
			assert.False(t, cmdutil.IsAuthCheckEnabled(cmd))
			assert.Nil(t, cmd.Flag("account"))

			parent.SetArgs(append([]string{"git-ssh"}, tt.args...))
			parent.SetIn(&bytes.Buffer{})
			parent.SetOut(&bytes.Buffer{})
			parent.SetErr(&bytes.Buffer{})

			_, err := parent.ExecuteC()
			require.NoError(t, err)
			require.NotNil(t, gotOpts)
			assert.Equal(t, tt.wantArgs, gotOpts.Args)
		})
	}
}

func TestGitSSHRun(t *testing.T) {
	git.IsolateConfig(t)
	gitPath, err := exec.LookPath("git")
	require.NoError(t, err)

	tmp := t.TempDir()
	cfgDir := filepath.Join(tmp, "gh-config")
	globalGitCfg := filepath.Join(tmp, "global.gitconfig")
	t.Setenv("GIT_CONFIG_GLOBAL", globalGitCfg)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")

	gc := &git.Client{GitPath: gitPath, GhPath: "/usr/local/bin/gh"}
	store := identity.NewStore(identity.StoreOptions{
		ConfigDir:       cfgDir,
		GhPath:          "/usr/local/bin/gh",
		GitClient:       gc,
		GlobalGitConfig: globalGitCfg,
	})

	boundRepo := filepath.Join(tmp, "bound-repo")
	httpsRepo := filepath.Join(tmp, "https-repo")
	require.NoError(t, os.MkdirAll(boundRepo, 0o755))
	require.NoError(t, os.MkdirAll(httpsRepo, 0o755))
	require.NoError(t, exec.Command(gitPath, "-C", boundRepo, "init", "-q").Run())
	require.NoError(t, exec.Command(gitPath, "-C", httpsRepo, "init", "-q").Run())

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
		Kind:     identity.ScopeRepository,
		Path:     filepath.Join(boundRepo, ".git"),
	}))
	require.NoError(t, store.SetBinding(t.Context(), identity.Binding{
		Identity: "https-only",
		Host:     "github.com",
		Kind:     identity.ScopeRepository,
		Path:     filepath.Join(httpsRepo, ".git"),
	}))

	cfg, _ := config.NewIsolatedTestConfig(t, "")
	_, err = cfg.Authentication().Login("github.com", "bob", "BOB_TOK", "ssh", false)
	require.NoError(t, err)

	customWrapper := filepath.ToSlash(filepath.Join(tmp, "secret", "custom wrapper's"))
	quotedCustomWrapper := "'" + strings.ReplaceAll(customWrapper, "'", `'\''`) + "'"

	tests := []struct {
		name         string
		cwd          string
		args         []string
		env          map[string]string
		execErr      error
		wantExe      string
		wantExecArgs []string
		wantErr      error
		wantExitCode int
		wantStderr   string
	}{
		{
			name:         "rewrites destination host for bound SSH identity and sets recursion guard env",
			cwd:          boundRepo,
			args:         []string{"-o", "SendEnv=GIT_PROTOCOL", "git@github.com", "git-upload-pack 'acme/app.git'"},
			wantExe:      "ssh",
			wantExecArgs: []string{"-o", "SendEnv=GIT_PROTOCOL", "git@github-work", "git-upload-pack 'acme/app.git'"},
		},
		{
			name:         "passes non-bound hosts through unchanged",
			cwd:          boundRepo,
			args:         []string{"git@gitlab.com", "git-upload-pack 'team/repo.git'"},
			wantExe:      "ssh",
			wantExecArgs: []string{"git@gitlab.com", "git-upload-pack 'team/repo.git'"},
		},
		{
			name:       "fails closed when bound identity has no SSHHost",
			cwd:        httpsRepo,
			args:       []string{"git@github.com", "git-upload-pack 'acme/app.git'"},
			wantErr:    cmdutil.SilentError,
			wantStderr: `identity "https-only" has no SSH host alias`,
		},
		{
			name:         "propagates exact exit code from underlying ssh process",
			cwd:          boundRepo,
			args:         []string{"git@github.com", "git-upload-pack 'acme/app.git'"},
			execErr:      runNonZeroExitError(t, 42),
			wantExe:      "ssh",
			wantExecArgs: []string{"git@github-work", "git-upload-pack 'acme/app.git'"},
			wantExitCode: 42,
		},
		{
			name:         "preserves quoted SSH executable paths and prefix arguments",
			cwd:          boundRepo,
			args:         []string{"git@github.com", "git-upload-pack 'acme/app.git'"},
			env:          map[string]string{identity.EnvIdentitySSHCommand: quotedCustomWrapper + " -F 'ssh config'"},
			wantExe:      customWrapper,
			wantExecArgs: []string{"-F", "ssh config", "git@github-work", "git-upload-pack 'acme/app.git'"},
		},
		{
			name:       "sanitizes unrecognized executable name in start error",
			cwd:        boundRepo,
			args:       []string{"git@github.com", "git-upload-pack 'acme/app.git'"},
			env:        map[string]string{identity.EnvIdentitySSHCommand: quotedCustomWrapper},
			execErr:    exec.ErrNotFound,
			wantExe:    customWrapper,
			wantErr:    cmdutil.SilentError,
			wantStderr: "could not start <configured command>: executable not found",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ios, _, _, stderr := iostreams.Test()
			var gotExe string
			var gotArgs []string
			var gotEnv []string
			opts := &GitSSHOptions{
				IO:            ios,
				Config:        func() (gh.Config, error) { return cfg, nil },
				GitClient:     gc,
				Store:         store,
				ScopeProvider: identity.NewScopeProvider(store, gc, func() (string, error) { return tt.cwd, nil }),
				Cwd:           func() (string, error) { return tt.cwd, nil },
				EnvLookup: func(k string) (string, bool) {
					v, ok := tt.env[k]
					return v, ok
				},
				Environ:    func() []string { return []string{"PATH=" + os.Getenv("PATH")} },
				Translator: ghssh.NewTranslator(),
				ExecCommand: func(_ context.Context, name string, args []string, env []string, _ *iostreams.IOStreams) error {
					gotExe = name
					gotArgs = args
					gotEnv = env
					return tt.execErr
				},
				Context: t.Context(),
				Args:    tt.args,
			}

			err := gitSSHRun(opts)
			if tt.wantExitCode != 0 {
				var extExit *cmdutil.ExternalCommandExitError
				require.ErrorAs(t, err, &extExit)
				assert.Equal(t, tt.wantExitCode, extExit.ExitCode())
				assert.Empty(t, stderr.String())
			} else if tt.wantErr != nil {
				require.ErrorIs(t, err, tt.wantErr)
				assert.Contains(t, stderr.String(), tt.wantStderr)
			} else {
				require.NoError(t, err)
				assert.Empty(t, stderr.String())
			}

			if tt.wantExe != "" {
				assert.Equal(t, tt.wantExe, gotExe)
				if tt.wantExecArgs != nil {
					assert.Equal(t, tt.wantExecArgs, gotArgs)
				}
				assert.Contains(t, gotEnv, "GH_AUTH_GIT_SSH_ACTIVE=1")
			}
		})
	}

	t.Run("fails closed when configuration cannot be loaded", func(t *testing.T) {
		ios, _, _, stderr := iostreams.Test()
		called := false
		opts := &GitSSHOptions{
			IO:        ios,
			Config:    func() (gh.Config, error) { return nil, errors.New("corrupt hosts.yml") },
			GitClient: gc,
			Store:     store,
			ScopeProvider: identity.NewScopeProvider(store, gc, func() (string, error) {
				return boundRepo, nil
			}),
			Cwd:       func() (string, error) { return boundRepo, nil },
			EnvLookup: func(string) (string, bool) { return "", false },
			Environ:   func() []string { return nil },
			ExecCommand: func(context.Context, string, []string, []string, *iostreams.IOStreams) error {
				called = true
				return nil
			},
			Context: t.Context(),
			Args:    []string{"git@github.com", "git-upload-pack 'acme/app.git'"},
		}
		err := gitSSHRun(opts)
		require.ErrorIs(t, err, cmdutil.SilentError)
		assert.False(t, called)
		assert.Contains(t, stderr.String(), "reading configuration: corrupt hosts.yml")
	})

	t.Run("validateResolvedSSHExecutable rejects Windows batch files and allows .exe", func(t *testing.T) {
		require.ErrorIs(t, validateResolvedSSHExecutable(true, `C:\tools\ssh.bat`), errUnsupportedWindowsBatchSSH)
		require.ErrorIs(t, validateResolvedSSHExecutable(true, `C:\tools\SSH.CMD`), errUnsupportedWindowsBatchSSH)
		require.NoError(t, validateResolvedSSHExecutable(true, `C:\Windows\System32\OpenSSH\ssh.exe`))
		require.NoError(t, validateResolvedSSHExecutable(false, `/usr/bin/ssh`))
	})
}

func runNonZeroExitError(t *testing.T, code int) error {
	t.Helper()
	var cmd *exec.Cmd
	if runtime.GOOS == "windows" {
		cmd = exec.Command("cmd", "/c", "exit", "42")
	} else {
		cmd = exec.Command("sh", "-c", "exit 42")
	}
	err := cmd.Run()
	var exitErr *exec.ExitError
	require.True(t, errors.As(err, &exitErr))
	require.Equal(t, code, exitErr.ExitCode())
	return err
}
