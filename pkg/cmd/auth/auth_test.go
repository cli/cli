package auth

import (
	"testing"

	"github.com/cli/cli/v2/internal/telemetry"
	"github.com/cli/cli/v2/pkg/cmdutil"
	"github.com/cli/cli/v2/pkg/iostreams"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNewCmdAuthIdentityFeatureGate(t *testing.T) {
	t.Run("omits identity and use subcommands when feature gate is disabled", func(t *testing.T) {
		for _, val := range []string{"", "0", "false"} {
			t.Setenv(cmdutil.EnvExperimentalMultiAccount, val)
			ios, _, _, _ := iostreams.Test()
			cmd := NewCmdAuth(&cmdutil.Factory{IOStreams: ios}, &telemetry.NoOpService{})

			var foundIdentity, foundUse *cobra.Command
			for _, sub := range cmd.Commands() {
				switch sub.Name() {
				case "identity":
					foundIdentity = sub
				case "use":
					foundUse = sub
				}
			}
			assert.Nil(t, foundIdentity, "expected identity subcommand to be omitted for %q", val)
			assert.Nil(t, foundUse, "expected use subcommand to be omitted for %q", val)
		}
	})

	t.Run("registers identity and use subcommands and disables telemetry when feature gate is enabled", func(t *testing.T) {
		t.Setenv(cmdutil.EnvExperimentalMultiAccount, "1")
		ios, _, _, _ := iostreams.Test()
		cmd := NewCmdAuth(&cmdutil.Factory{IOStreams: ios}, &telemetry.NoOpService{})

		identityCmd, _, err := cmd.Find([]string{"identity"})
		require.NoError(t, err)
		require.Equal(t, "identity", identityCmd.Name())
		assert.Equal(t, "disabled", identityCmd.Annotations["telemetry"])

		subNames := make([]string, 0, len(identityCmd.Commands()))
		for _, sub := range identityCmd.Commands() {
			subNames = append(subNames, sub.Name())
			assert.Equal(t, "disabled", sub.Annotations["telemetry"], "expected telemetry disabled on %s", sub.CommandPath())
		}
		assert.ElementsMatch(t, []string{"create", "list", "view", "delete"}, subNames)
		assert.NotContains(t, subNames, "edit")

		useCmd, _, err := cmd.Find([]string{"use"})
		require.NoError(t, err)
		require.Equal(t, "use", useCmd.Name())
		assert.Equal(t, "disabled", useCmd.Annotations["telemetry"])
	})
}
