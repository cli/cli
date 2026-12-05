package cmdutil

import (
	"testing"

	"github.com/cli/cli/v2/internal/authresolve"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestIsAccountOverrideEnabled(t *testing.T) {
	assert.False(t, IsAccountOverrideEnabled(nil))
	DisableAccountOverride(nil)

	root := &cobra.Command{Use: "gh"}
	auth := &cobra.Command{Use: "auth"}
	status := &cobra.Command{Use: "status"}
	pr := &cobra.Command{Use: "pr"}
	help := &cobra.Command{Use: "help"}
	DisableAccountOverride(auth)
	auth.AddCommand(status)
	root.AddCommand(auth, pr, help)

	assert.True(t, IsAccountOverrideEnabled(root))
	assert.True(t, IsAccountOverrideEnabled(pr))
	assert.False(t, IsAccountOverrideEnabled(auth))
	assert.False(t, IsAccountOverrideEnabled(status))
	assert.False(t, IsAccountOverrideEnabled(help))
}

func TestApplyAccountSelection(t *testing.T) {
	tests := []struct {
		name        string
		args        []string
		envAccount  string
		wantAccount string
		wantSource  authresolve.Source
		wantErr     string
	}{
		{
			name:        "flag overrides env",
			args:        []string{"run", "--account", "bob"},
			envAccount:  "alice",
			wantAccount: "bob",
			wantSource:  authresolve.SourceFlag,
		},
		{
			name:        "env applies when flag omitted",
			args:        []string{"run"},
			envAccount:  "alice",
			wantAccount: "alice",
			wantSource:  authresolve.SourceEnvAccount,
		},
		{
			name:        "whitespace-only env treated as unset",
			args:        []string{"run"},
			envAccount:  "   ",
			wantAccount: "",
		},
		{
			name:    "empty flag returns flag error",
			args:    []string{"run", "--account", ""},
			wantErr: "`--account` requires an account login",
		},
		{
			name:    "whitespace flag returns flag error",
			args:    []string{"run", "--account", "   "},
			wantErr: "`--account` requires an account login",
		},
		{
			name:    "flag rejected on disabled command",
			args:    []string{"auth", "status", "--account", "bob"},
			wantErr: "`--account` is not supported for `gh auth status`",
		},
		{
			name:        "env ignored on disabled command",
			args:        []string{"auth", "status"},
			envAccount:  "alice",
			wantAccount: "",
		},
		{
			name:        "local account flag on disabled command is allowed",
			args:        []string{"auth", "create", "--account", "bob"},
			wantAccount: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("GH_ACCOUNT", tt.envAccount)

			resolver := authresolve.NewWithAuth(nil)
			resolver.SetSelection(authresolve.Selection{Account: "stale", Source: authresolve.SourceFlag})
			f := &Factory{AccountResolver: resolver}

			root := &cobra.Command{Use: "gh"}
			root.PersistentFlags().String("account", "", "GitHub account login")

			runCmd := &cobra.Command{
				Use: "run",
				RunE: func(cmd *cobra.Command, _ []string) error {
					return ApplyAccountSelection(cmd, f)
				},
			}
			authCmd := &cobra.Command{Use: "auth"}
			DisableAccountOverride(authCmd)
			statusCmd := &cobra.Command{
				Use: "status",
				RunE: func(cmd *cobra.Command, _ []string) error {
					return ApplyAccountSelection(cmd, f)
				},
			}
			createCmd := &cobra.Command{
				Use: "create",
				RunE: func(cmd *cobra.Command, _ []string) error {
					return ApplyAccountSelection(cmd, f)
				},
			}
			createCmd.Flags().String("account", "", "Local account flag")
			authCmd.AddCommand(statusCmd, createCmd)
			root.AddCommand(runCmd, authCmd)

			root.SetArgs(tt.args)
			err := root.Execute()
			if tt.wantErr != "" {
				require.EqualError(t, err, tt.wantErr)
				assert.Equal(t, authresolve.Selection{}, resolver.Selection())
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.wantAccount, resolver.Selection().Account)
			assert.Equal(t, tt.wantSource, resolver.Selection().Source)
		})
	}
}

func TestPrepareAccountArgs(t *testing.T) {
	newRoot := func() *cobra.Command {
		root := &cobra.Command{Use: "gh"}
		root.PersistentFlags().String("account", "", "account")
		root.PersistentFlags().Bool("help", false, "help")
		root.Flags().Bool("version", false, "version")

		ext := &cobra.Command{Use: "my-ext", DisableFlagParsing: true}
		normal := &cobra.Command{Use: "pr"}
		auth := &cobra.Command{Use: "auth"}
		DisableAccountOverride(auth)
		authAlias := &cobra.Command{Use: "my-auth-alias", DisableFlagParsing: true}
		auth.AddCommand(authAlias)
		root.AddCommand(ext, normal, auth)
		return root
	}

	tests := []struct {
		name         string
		args         []string
		wantArgs     []string
		wantOverride string
		wantHas      bool
		wantErr      string
	}{
		{
			name:     "post-command --account on DisableFlagParsing command is untouched",
			args:     []string{"my-ext", "--account", "prod"},
			wantArgs: []string{"my-ext", "--account", "prod"},
			wantHas:  false,
		},
		{
			name:         "pre-command --account stripped while post-command --account is preserved",
			args:         []string{"--account", "bob", "my-ext", "--account", "staging"},
			wantArgs:     []string{"my-ext", "--account", "staging"},
			wantOverride: "bob",
			wantHas:      true,
		},
		{
			name:         "pre-command --account=val stripped for DisableFlagParsing command",
			args:         []string{"--account=bob", "my-ext", "--", "--other"},
			wantArgs:     []string{"my-ext", "--", "--other"},
			wantOverride: "bob",
			wantHas:      true,
		},
		{
			name:     "normal command keeps original args for Cobra flag parsing",
			args:     []string{"--account", "bob", "pr", "--help"},
			wantArgs: []string{"--account", "bob", "pr", "--help"},
			wantHas:  false,
		},
		{
			name:     "completion request args are untouched",
			args:     []string{cobra.ShellCompRequestCmd, "--account", "bob", "pr", "--"},
			wantArgs: []string{cobra.ShellCompRequestCmd, "--account", "bob", "pr", "--"},
			wantHas:  false,
		},
		{
			name:    "empty leading --account for DisableFlagParsing command errors",
			args:    []string{"--account", "", "my-ext"},
			wantErr: "`--account` requires an account login",
		},
		{
			name:    "missing value for leading --account errors",
			args:    []string{"--account"},
			wantErr: "flag needs an argument: --account",
		},
		{
			name:    "leading --account for disabled DisableFlagParsing command errors",
			args:    []string{"--account", "bob", "auth", "my-auth-alias"},
			wantErr: "`--account` is not supported for `gh auth my-auth-alias`",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := newRoot()
			gotArgs, _, err := PrepareAccountArgs(root, &Factory{}, tt.args)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.wantArgs, gotArgs)
			acc, has := LeadingAccountOverride(root)
			assert.Equal(t, tt.wantHas, has)
			assert.Equal(t, tt.wantOverride, acc)
		})
	}
}

func TestMergeEnvAndAccountEnv(t *testing.T) {
	merged := MergeEnv([]string{"PATH=/bin", "GH_ACCOUNT=alice"}, []string{"GH_ACCOUNT=bob"})
	assert.Equal(t, []string{"PATH=/bin", "GH_ACCOUNT=bob"}, merged)

	resolver := authresolve.NewWithAuth(nil)
	resolver.SetSelection(authresolve.Selection{Account: "bob", Source: authresolve.SourceFlag})
	f := &Factory{AccountResolver: resolver}
	assert.Equal(t, []string{"GH_ACCOUNT=bob"}, AccountEnv(f))

	resolver.SetSelection(authresolve.Selection{})
	assert.Nil(t, AccountEnv(f))
}

func TestEffectiveFlagCount(t *testing.T) {
	assert.Equal(t, 0, EffectiveFlagCount(nil))

	tests := []struct {
		name      string
		args      []string
		localFlag bool
		wantCount int
	}{
		{name: "no flags", args: []string{"sub"}, wantCount: 0},
		{name: "only root --account flag is excluded", args: []string{"--account", "bob", "sub"}, wantCount: 0},
		{name: "root --account plus command flag counts only command flag", args: []string{"--account", "bob", "sub", "--public"}, wantCount: 1},
		{name: "only command flag is counted", args: []string{"sub", "--public"}, wantCount: 1},
		{name: "local non-persistent --account shadow flag is counted", args: []string{"sub", "--account", "bob"}, localFlag: true, wantCount: 1},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := &cobra.Command{Use: "gh"}
			root.PersistentFlags().String("account", "", "account")
			var got int
			sub := &cobra.Command{
				Use: "sub",
				RunE: func(cmd *cobra.Command, _ []string) error {
					got = EffectiveFlagCount(cmd)
					return nil
				},
			}
			sub.Flags().Bool("public", false, "public")
			if tt.localFlag {
				sub.Flags().String("account", "", "local account")
			}
			root.AddCommand(sub)
			root.SetArgs(tt.args)
			require.NoError(t, root.Execute())
			assert.Equal(t, tt.wantCount, got)
		})
	}
}
