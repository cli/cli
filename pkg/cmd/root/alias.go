package root

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"strings"

	"github.com/cli/cli/v2/internal/run"
	"github.com/cli/cli/v2/internal/text"
	"github.com/cli/cli/v2/pkg/cmdutil"
	"github.com/cli/cli/v2/pkg/findsh"
	"github.com/cli/cli/v2/pkg/iostreams"
	"github.com/google/shlex"
	"github.com/spf13/cobra"
)

func NewCmdShellAlias(io *iostreams.IOStreams, aliasName, aliasValue string) *cobra.Command {
	return newCmdShellAlias(nil, io, aliasName, aliasValue)
}

func newCmdShellAlias(f *cmdutil.Factory, io *iostreams.IOStreams, aliasName, aliasValue string) *cobra.Command {
	cmd := &cobra.Command{
		Use:   aliasName,
		Short: fmt.Sprintf("Shell alias for %q", text.Truncate(80, aliasValue)),
		RunE: func(c *cobra.Command, args []string) error {
			expandedArgs, err := expandShellAlias(aliasValue, args, nil)
			if err != nil {
				return err
			}
			externalCmd := exec.Command(expandedArgs[0], expandedArgs[1:]...)
			externalCmd.Stderr = io.ErrOut
			externalCmd.Stdout = io.Out
			externalCmd.Stdin = io.In
			if extraEnv := cmdutil.AccountEnv(f); len(extraEnv) > 0 {
				externalCmd.Env = cmdutil.MergeEnv(os.Environ(), extraEnv)
			}
			preparedCmd := run.PrepareCmd(externalCmd)
			if err = preparedCmd.Run(); err != nil {
				if execError, ok := errors.AsType[*exec.ExitError](err); ok {
					return &ExternalCommandExitError{execError}
				}
				return fmt.Errorf("failed to run external command: %w\n", err)
			}
			return nil
		},
		GroupID:            "alias",
		DisableFlagParsing: true,
	}
	cmdutil.DisableAuthCheck(cmd)
	// Aliases are user-defined names and must not be reported as telemetry
	// dimensions, since the name itself may be sensitive (e.g. project or
	// organization names).
	cmdutil.DisableTelemetry(cmd)
	return cmd
}

func NewCmdAlias(io *iostreams.IOStreams, aliasName, aliasValue string) *cobra.Command {
	return newCmdAlias(nil, io, aliasName, aliasValue)
}

func newCmdAlias(f *cmdutil.Factory, io *iostreams.IOStreams, aliasName, aliasValue string) *cobra.Command {
	cmd := &cobra.Command{
		Use:   aliasName,
		Short: fmt.Sprintf("Alias for %q", text.Truncate(80, aliasValue)),
		RunE: func(c *cobra.Command, args []string) error {
			leadingAccount, hasAccount := cmdutil.LeadingAccountOverride(c)
			cmdutil.ClearLeadingAccountOverride(c)

			expandedArgs, err := expandAlias(aliasValue, args)
			if err != nil {
				return err
			}
			if hasAccount {
				expandedArgs = append([]string{"--account", leadingAccount}, expandedArgs...)
			}
			root := c.Root()
			preparedArgs, _, err := cmdutil.PrepareAccountArgs(root, f, expandedArgs)
			if err != nil {
				return err
			}
			root.SetArgs(preparedArgs)
			return root.Execute()
		},
		GroupID:            "alias",
		DisableFlagParsing: true,
		Annotations: map[string]string{
			aliasExpansionAnnotation: aliasValue,
		},
	}
	cmdutil.DisableAuthCheck(cmd)
	// Aliases are user-defined names and must not be reported as telemetry
	// dimensions, since the name itself may be sensitive (e.g. project or
	// organization names).
	cmdutil.DisableTelemetry(cmd)
	return cmd
}

// ExpandAlias processes argv to see if it should be rewritten according to a user's aliases.
func expandAlias(expansion string, args []string) ([]string, error) {
	extraArgs := []string{}
	for i, a := range args {
		if !strings.Contains(expansion, "$") {
			extraArgs = append(extraArgs, a)
		} else {
			expansion = strings.ReplaceAll(expansion, fmt.Sprintf("$%d", i+1), a)
		}
	}

	lingeringRE := regexp.MustCompile(`\$\d`)
	if lingeringRE.MatchString(expansion) {
		return nil, fmt.Errorf("not enough arguments for alias: %s", expansion)
	}

	newArgs, err := shlex.Split(expansion)
	if err != nil {
		return nil, err
	}

	expanded := append(newArgs, extraArgs...)

	return expanded, nil
}

// ExpandShellAlias processes argv to see if it should be rewritten according to a user's aliases.
func expandShellAlias(expansion string, args []string, findShFunc func() (string, error)) ([]string, error) {
	if findShFunc == nil {
		findShFunc = findSh
	}

	shPath, shErr := findShFunc()
	if shErr != nil {
		return nil, shErr
	}

	expanded := []string{shPath, "-c", expansion[1:]}

	if len(args) > 0 {
		expanded = append(expanded, "--")
		expanded = append(expanded, args...)
	}

	return expanded, nil
}

func findSh() (string, error) {
	shPath, err := findsh.Find()
	if err != nil {
		if errors.Is(err, exec.ErrNotFound) {
			if runtime.GOOS == "windows" {
				return "", errors.New("unable to locate sh to execute the shell alias with. The sh.exe interpreter is typically distributed with Git for Windows.")
			}
			return "", errors.New("unable to locate sh to execute shell alias with")
		}
		return "", err
	}
	return shPath, nil
}
