package auth

import (
	"testing"

	"github.com/cli/cli/v2/internal/telemetry"
	"github.com/cli/cli/v2/pkg/cmdutil"
	"github.com/cli/cli/v2/pkg/iostreams"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNewCmdAuthMultiAccountSubcommands(t *testing.T) {
	t.Run("registers identity and use subcommands and disables telemetry", func(t *testing.T) {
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
