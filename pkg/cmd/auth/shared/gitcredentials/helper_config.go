package gitcredentials

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/cli/cli/v2/git"
	"github.com/cli/cli/v2/internal/ghinstance"
	"github.com/google/shlex"
)

// A HelperConfig is used to configure and inspect the state of git credential helpers.
type HelperConfig struct {
	SelfExecutablePath string
	GitClient          *git.Client
}

// ConfigureOurs sets up the git credential helper chain to use the GitHub CLI credential helper for git repositories
// including gists.
func (hc *HelperConfig) ConfigureOurs(hostname string) error {
	ctx := context.TODO()

	credHelperKeys := []string{
		keyFor(hostname),
	}

	gistHost := strings.TrimSuffix(ghinstance.GistHost(hostname), "/")
	if strings.HasPrefix(gistHost, "gist.") {
		credHelperKeys = append(credHelperKeys, keyFor(gistHost))
	}

	var configErr error

	for _, credHelperKey := range credHelperKeys {
		if configErr != nil {
			break
		}
		// first use a blank value to indicate to git we want to sever the chain of credential helpers
		preConfigureCmd, err := hc.GitClient.Command(ctx, "config", "--global", "--replace-all", credHelperKey, "")
		if err != nil {
			configErr = err
			break
		}
		if _, err = preConfigureCmd.Output(); err != nil {
			configErr = err
			break
		}

		// second configure the actual helper for this host
		configureCmd, err := hc.GitClient.Command(ctx,
			"config", "--global", "--add",
			credHelperKey,
			fmt.Sprintf("!%s auth git-credential", shellQuote(hc.SelfExecutablePath)),
		)
		if err != nil {
			configErr = err
		} else {
			_, configErr = configureCmd.Output()
		}
	}

	return configErr
}

// A Helper represents a git credential helper configuration.
type Helper struct {
	Cmd string
}

// IsConfigured returns true if the helper has a non-empty command, i.e. the git config had an entry
func (h Helper) IsConfigured() bool {
	return h.Cmd != ""
}

// IsOurs returns true if the helper command is the GitHub CLI credential helper
func (h Helper) IsOurs() bool {
	// Git runs a helper value as a shell command if it starts with "!" or is an absolute path. Otherwise, it runs
	// git-credential-<value>, which cannot be us.
	cmdLine := h.Cmd
	if strings.HasPrefix(cmdLine, "!") {
		cmdLine = cmdLine[1:]
	} else if !isGitAbsolutePath(cmdLine) {
		return false
	}

	args, err := shlex.Split(cmdLine)
	if err != nil || len(args) == 0 {
		return false
	}

	return strings.TrimSuffix(filepath.Base(args[0]), ".exe") == "gh"
}

// isGitAbsolutePath reports whether p is in a common absolute path form that git runs as a command line.
//
// When gh configures the helper itself, the value always starts with "!" followed by the path to the gh executable,
// so it never gets here. This is for users who configured gh as their helper by hand, possibly in a form we would not
// write ourselves. Git still runs gh for them, so we should treat it as ours rather than ask them to replace a working
// setup.
func isGitAbsolutePath(p string) bool {
	// On Windows, filepath.IsAbs rejects paths without a drive or UNC volume, but git accepts them. Git for Windows
	// runs helpers through its MSYS shell, so a leading "/", as in "/c/Users/...", is the only such form that works
	// there. We deliberately skip the rarer forms git also accepts, such as "C:gh.exe" or a leading "\", which the
	// shell would mangle anyway.
	return filepath.IsAbs(p) || strings.HasPrefix(p, "/")
}

// ConfiguredHelper returns the configured git credential helper for a given hostname.
func (hc *HelperConfig) ConfiguredHelper(hostname string) (Helper, error) {
	ctx := context.TODO()

	hostHelperCmd, err := hc.GitClient.Config(ctx, keyFor(hostname))
	if hostHelperCmd != "" {
		// TODO: This is a direct refactoring removing named and naked returns
		// but we should probably look closer at the error handling here
		return Helper{
			Cmd: hostHelperCmd,
		}, err
	}

	globalHelperCmd, err := hc.GitClient.Config(ctx, "credential.helper")
	if globalHelperCmd != "" {
		return Helper{
			Cmd: globalHelperCmd,
		}, err
	}

	return Helper{}, nil
}

func keyFor(hostname string) string {
	host := strings.TrimSuffix(ghinstance.HostPrefix(hostname), "/")
	return fmt.Sprintf("credential.%s.helper", host)
}

func shellQuote(s string) string {
	if strings.ContainsAny(s, " $\\") {
		return "'" + s + "'"
	}
	return s
}
