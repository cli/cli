package cmdutil

import (
	"strings"

	"github.com/cli/cli/v2/internal/authresolve"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

// accountFlag returns the persistent or inherited --account override flag for
// cmd, ignoring any non-persistent local --account flag defined by a command
// (such as `gh auth identity create --account`).
func accountFlag(cmd *cobra.Command) *pflag.Flag {
	if flag := cmd.InheritedFlags().Lookup("account"); flag != nil {
		return flag
	}
	return cmd.PersistentFlags().Lookup("account")
}

// EffectiveFlagCount returns cmd.Flags().NFlag() excluding the account-override
// --account flag when set. Commands that enter interactive mode or require at
// least one command-specific flag should use this.
func EffectiveFlagCount(cmd *cobra.Command) int {
	n := cmd.Flags().NFlag()
	if n == 0 {
		return 0
	}
	if flag := accountFlag(cmd); flag != nil && flag.Changed {
		n--
	}
	return n
}

// ApplyAccountSelection configures f.AccountResolver with the account override
// for cmd from --account or GH_ACCOUNT. Commands that do not register the
// persistent --account flag clear any selection.
func ApplyAccountSelection(cmd *cobra.Command, f *Factory) error {
	var sel authresolve.Selection
	if flag := accountFlag(cmd); flag != nil {
		if flag.Changed {
			sel = authresolve.Selection{
				Account: strings.TrimSpace(flag.Value.String()),
				Source:  authresolve.SourceFlag,
			}
			if sel.Account == "" {
				return FlagErrorf("`--account` requires an account login")
			}
		} else {
			sel = authresolve.SelectionFromEnv()
		}
	}
	f.AccountResolver.SetSelection(sel)
	return nil
}

// AccountEnv returns invocation-local environment overrides (GH_ACCOUNT=<login>)
// for subprocesses spawned by commands using f.
func AccountEnv(f *Factory) []string {
	sel := f.AccountResolver.Selection()
	if sel.Account == "" {
		return nil
	}
	return []string{authresolve.AccountEnvVar + "=" + sel.Account}
}
