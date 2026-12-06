package gitssh

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/cli/cli/v2/git"
	"github.com/cli/cli/v2/internal/authresolve"
	"github.com/cli/cli/v2/internal/gh"
	"github.com/cli/cli/v2/internal/identity"
	"github.com/cli/cli/v2/pkg/cmdutil"
	"github.com/cli/cli/v2/pkg/iostreams"
	"github.com/cli/safeexec"
	"github.com/spf13/cobra"
)

// GitSSHOptions holds dependencies and arguments for hidden `gh auth git-ssh`.
type GitSSHOptions struct {
	IO            *iostreams.IOStreams
	Config        func() (gh.Config, error)
	GitClient     *git.Client
	Store         func() *identity.Store
	ScopeProvider func(*identity.Store) authresolve.ScopeProvider
	Cwd           func() (string, error)
	EnvLookup     func(string) (string, bool)
	Environ       func() []string
	Translator    identity.SSHTranslator
	ExecCommand   func(ctx context.Context, name string, args []string, env []string, io *iostreams.IOStreams) error
	Context       context.Context

	Args []string
}

// NewCmdGitSSH returns the hidden `gh auth git-ssh` SSH dispatcher invoked by
// Git's scoped `core.sshCommand` (`credentials/ssh/config.gitconfig`) or `gh repo clone`.
func NewCmdGitSSH(f *cmdutil.Factory, runF func(*GitSSHOptions) error) *cobra.Command {
	opts := &GitSSHOptions{
		IO:        f.IOStreams,
		Config:    f.Config,
		GitClient: f.GitClient,
		Store: func() *identity.Store {
			return identity.NewStore(identity.StoreOptions{
				GhPath:    f.ExecutablePath,
				GitClient: f.GitClient,
			})
		},
		ScopeProvider: func(store *identity.Store) authresolve.ScopeProvider {
			if f.AccountResolver != nil && f.AccountResolver.ScopeProvider() != nil {
				return f.AccountResolver.ScopeProvider()
			}
			return identity.NewScopeProvider(store, f.GitClient, os.Getwd)
		},
		Cwd:         os.Getwd,
		EnvLookup:   os.LookupEnv,
		Environ:     os.Environ,
		ExecCommand: runSSHProcess,
	}

	cmd := &cobra.Command{
		Use:                "git-ssh [ssh-args...]",
		Short:              "Implements scoped SSH host routing for git",
		Hidden:             true,
		DisableFlagParsing: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			opts.Context = cmd.Context()
			opts.Args = args

			if runF != nil {
				return runF(opts)
			}
			return gitSSHRun(opts)
		},
	}

	cmdutil.DisableAuthCheck(cmd)
	cmdutil.DisableAccountOverride(cmd)

	return cmd
}

func gitSSHRun(opts *GitSSHOptions) error {
	ctx := opts.Context
	if ctx == nil {
		ctx = context.Background()
	}

	var authCfg gh.AuthConfig
	if opts.Config != nil {
		if cfg, err := opts.Config(); err == nil && cfg != nil {
			authCfg = cfg.Authentication()
		}
	}

	var store *identity.Store
	if opts.Store != nil {
		store = opts.Store()
	}
	var sp authresolve.ScopeProvider
	if opts.ScopeProvider != nil {
		sp = opts.ScopeProvider(store)
	}

	res, err := identity.RouteSSHInvocation(ctx, identity.SSHRouteOptions{
		Args:          opts.Args,
		Store:         store,
		ScopeProvider: sp,
		AuthConfig:    authCfg,
		GitClient:     opts.GitClient,
		Cwd:           opts.Cwd,
		EnvLookup:     opts.EnvLookup,
		Translator:    opts.Translator,
	})
	if err != nil {
		fmt.Fprintf(opts.IO.ErrOut, "gh auth git-ssh: %s\n", err)
		return cmdutil.SilentError
	}

	execFn := opts.ExecCommand
	if execFn == nil {
		execFn = runSSHProcess
	}
	environFn := opts.Environ
	if environFn == nil {
		environFn = os.Environ
	}

	env := withEnvOverride(environFn(), "GH_AUTH_GIT_SSH_ACTIVE", "1")
	execArgs := make([]string, 0, len(res.Command)-1+len(res.Args))
	execArgs = append(execArgs, res.Command[1:]...)
	execArgs = append(execArgs, res.Args...)

	if err := execFn(ctx, res.Command[0], execArgs, env, opts.IO); err != nil {
		if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
			return &cmdutil.SilentExitError{Code: exitErr.ExitCode()}
		}
		fmt.Fprintf(opts.IO.ErrOut, "gh auth git-ssh: could not start %s: %s\n",
			identity.FormatSSHCommandDisplay(res.Command[0]), sanitizeProcessStartError(err))
		return cmdutil.SilentError
	}
	return nil
}

var errUnsupportedWindowsBatchSSH = errors.New("Windows batch scripts (.bat/.cmd) are not supported as SSH executables")

func runSSHProcess(ctx context.Context, name string, args []string, env []string, io *iostreams.IOStreams) error {
	exePath, err := safeexec.LookPath(name)
	if err != nil {
		return err
	}
	if err := validateResolvedSSHExecutable(runtime.GOOS == "windows", exePath); err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, exePath, args...)
	cmd.Stdin = io.In
	cmd.Stdout = io.Out
	cmd.Stderr = io.ErrOut
	cmd.Env = env
	return cmd.Run()
}

func validateResolvedSSHExecutable(isWindows bool, exePath string) error {
	if !isWindows {
		return nil
	}
	ext := strings.ToLower(filepath.Ext(exePath))
	if ext == ".bat" || ext == ".cmd" {
		return errUnsupportedWindowsBatchSSH
	}
	return nil
}

func sanitizeProcessStartError(err error) string {
	if errors.Is(err, errUnsupportedWindowsBatchSSH) {
		return errUnsupportedWindowsBatchSSH.Error()
	}
	if errors.Is(err, exec.ErrNotFound) || errors.Is(err, os.ErrNotExist) {
		return "executable not found"
	}
	if errors.Is(err, os.ErrPermission) {
		return "permission denied"
	}
	return "process failed to start"
}

func withEnvOverride(base []string, key, value string) []string {
	out := make([]string, 0, len(base)+1)
	for _, entry := range base {
		k, _, ok := strings.Cut(entry, "=")
		if ok && strings.EqualFold(k, key) {
			continue
		}
		out = append(out, entry)
	}
	return append(out, key+"="+value)
}
