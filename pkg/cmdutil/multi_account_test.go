package cmdutil

import (
	"testing"

	"github.com/cli/cli/v2/internal/authresolve"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEffectiveFlagCount(t *testing.T) {
	t.Run("excludes inherited --account when set", func(t *testing.T) {
		parent := &cobra.Command{Use: "pr"}
		parent.PersistentFlags().String("account", "", "")
		child := &cobra.Command{Use: "edit"}
		child.Flags().String("title", "", "")
		parent.AddCommand(child)

		require.NoError(t, child.ParseFlags([]string{"--account", "bob"}))
		assert.Equal(t, 1, child.Flags().NFlag())
		assert.Equal(t, 0, EffectiveFlagCount(child))

		require.NoError(t, child.ParseFlags([]string{"--account", "bob", "--title", "hi"}))
		assert.Equal(t, 2, child.Flags().NFlag())
		assert.Equal(t, 1, EffectiveFlagCount(child))
	})

	t.Run("excludes persistent --account on standalone command", func(t *testing.T) {
		cmd := &cobra.Command{Use: "api"}
		cmd.PersistentFlags().String("account", "", "")
		require.NoError(t, cmd.ParseFlags([]string{"--account", "bob"}))
		assert.Equal(t, 0, EffectiveFlagCount(cmd))
	})

	t.Run("counts non-persistent local --account flag", func(t *testing.T) {
		cmd := &cobra.Command{Use: "create"}
		cmd.Flags().String("account", "", "")
		require.NoError(t, cmd.ParseFlags([]string{"--account", "bob"}))
		assert.Equal(t, 1, EffectiveFlagCount(cmd))
	})
}

func TestApplyAccountSelectionAndAccountEnv(t *testing.T) {
	t.Run("applies --account flag over GH_ACCOUNT", func(t *testing.T) {
		t.Setenv(authresolve.AccountEnvVar, "env-user")
		parent := &cobra.Command{Use: "pr"}
		parent.PersistentFlags().String("account", "", "")
		child := &cobra.Command{Use: "list"}
		parent.AddCommand(child)
		require.NoError(t, child.ParseFlags([]string{"--account", "flag-user"}))

		f := &Factory{AccountResolver: authresolve.New(nil)}
		require.NoError(t, ApplyAccountSelection(child, f))
		assert.Equal(t, authresolve.Selection{Account: "flag-user", Source: authresolve.SourceFlag}, f.AccountResolver.Selection())
		assert.Equal(t, []string{"GH_ACCOUNT=flag-user"}, AccountEnv(f))
	})

	t.Run("falls back to GH_ACCOUNT when --account is unchanged", func(t *testing.T) {
		t.Setenv(authresolve.AccountEnvVar, "env-user")
		parent := &cobra.Command{Use: "pr"}
		parent.PersistentFlags().String("account", "", "")
		child := &cobra.Command{Use: "list"}
		parent.AddCommand(child)
		require.NoError(t, child.ParseFlags(nil))

		f := &Factory{AccountResolver: authresolve.New(nil)}
		require.NoError(t, ApplyAccountSelection(child, f))
		assert.Equal(t, authresolve.Selection{Account: "env-user", Source: authresolve.SourceEnvAccount}, f.AccountResolver.Selection())
		assert.Equal(t, []string{"GH_ACCOUNT=env-user"}, AccountEnv(f))
	})

	t.Run("rejects empty --account value", func(t *testing.T) {
		parent := &cobra.Command{Use: "pr"}
		parent.PersistentFlags().String("account", "", "")
		child := &cobra.Command{Use: "list"}
		parent.AddCommand(child)
		require.NoError(t, child.ParseFlags([]string{"--account", "   "}))

		f := &Factory{AccountResolver: authresolve.New(nil)}
		err := ApplyAccountSelection(child, f)
		require.ErrorContains(t, err, "`--account` requires an account login")
	})

	t.Run("clears selection on commands without persistent --account", func(t *testing.T) {
		t.Setenv(authresolve.AccountEnvVar, "env-user")
		cmd := &cobra.Command{Use: "auth"}
		cmd.Flags().String("account", "", "")
		require.NoError(t, cmd.ParseFlags([]string{"--account", "local-user"}))

		f := &Factory{AccountResolver: authresolve.New(nil)}
		f.AccountResolver.SetSelection(authresolve.Selection{Account: "stale", Source: authresolve.SourceFlag})
		require.NoError(t, ApplyAccountSelection(cmd, f))
		assert.Equal(t, authresolve.Selection{}, f.AccountResolver.Selection())
		assert.Nil(t, AccountEnv(f))
	})
}
