package cmdutil

import (
	"testing"

	"github.com/cli/cli/v2/internal/authresolve"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestIsMultiAccountEnabled(t *testing.T) {
	tests := []struct {
		name string
		val  string
		set  bool
		want bool
	}{
		{name: "unset defaults to false", set: false, want: false},
		{name: "empty string is false", val: "", set: true, want: false},
		{name: "0 is false", val: "0", set: true, want: false},
		{name: "false is false", val: "false", set: true, want: false},
		{name: "FALSE is false", val: "FALSE", set: true, want: false},
		{name: "no is false", val: "no", set: true, want: false},
		{name: "1 is true", val: "1", set: true, want: true},
		{name: "true is true", val: "true", set: true, want: true},
		{name: "yes is true", val: "yes", set: true, want: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv(EnvExperimentalMultiAccount, "")
			if tt.set {
				t.Setenv(EnvExperimentalMultiAccount, tt.val)
			}
			assert.Equal(t, tt.want, IsMultiAccountEnabled(&Factory{}))
		})
	}
}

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
		name           string
		args           []string
		envAccount     string
		featureEnabled string
		wantAccount    string
		wantSource     authresolve.Source
		wantErr        string
	}{
		{
			name:           "flag overrides env",
			args:           []string{"run", "--account", "bob"},
			envAccount:     "alice",
			featureEnabled: "1",
			wantAccount:    "bob",
			wantSource:     authresolve.SourceFlag,
		},
		{
			name:           "env applies when flag omitted",
			args:           []string{"run"},
			envAccount:     "alice",
			featureEnabled: "1",
			wantAccount:    "alice",
			wantSource:     authresolve.SourceEnvAccount,
		},
		{
			name:           "whitespace-only env treated as unset",
			args:           []string{"run"},
			envAccount:     "   ",
			featureEnabled: "1",
			wantAccount:    "",
		},
		{
			name:           "empty flag returns flag error",
			args:           []string{"run", "--account", ""},
			featureEnabled: "1",
			wantErr:        "`--account` requires an account login",
		},
		{
			name:           "whitespace flag returns flag error",
			args:           []string{"run", "--account", "   "},
			featureEnabled: "1",
			wantErr:        "`--account` requires an account login",
		},
		{
			name:           "flag rejected on disabled command",
			args:           []string{"auth", "status", "--account", "bob"},
			featureEnabled: "1",
			wantErr:        "`--account` is not supported for `gh auth status`",
		},
		{
			name:           "env ignored on disabled command",
			args:           []string{"auth", "status"},
			envAccount:     "alice",
			featureEnabled: "1",
			wantAccount:    "",
		},
		{
			name:           "local account flag on disabled command is allowed",
			args:           []string{"auth", "create", "--account", "bob"},
			featureEnabled: "1",
			wantAccount:    "",
		},
		{
			name:           "feature gate disabled clears selection",
			args:           []string{"run"},
			envAccount:     "alice",
			featureEnabled: "0",
			wantAccount:    "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("GH_ACCOUNT", tt.envAccount)
			t.Setenv(EnvExperimentalMultiAccount, tt.featureEnabled)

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
		status := &cobra.Command{Use: "status"}
		status.Flags().StringSlice("json", nil, "json fields")
		status.Flags().StringP("template", "t", "", "template")
		identity := &cobra.Command{Use: "identity"}
		create := &cobra.Command{Use: "create"}
		create.Flags().String("account", "", "local account")
		create.Flags().StringP("hostname", "h", "", "hostname")
		identity.AddCommand(create)
		auth.AddCommand(authAlias, status, identity)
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
		{
			name:    "leading --account before auth identity create errors",
			args:    []string{"--account", "alice", "auth", "identity", "create", "work"},
			wantErr: "`--account` is not supported for `gh auth identity create`",
		},
		{
			name:    "leading --account=val before auth identity create errors",
			args:    []string{"--account=alice", "auth", "identity", "create", "work"},
			wantErr: "`--account` is not supported for `gh auth identity create`",
		},
		{
			name:    "leading --account with local --account on auth identity create errors",
			args:    []string{"--account", "alice", "auth", "identity", "create", "work", "--account", "bob"},
			wantErr: "`--account` is not supported for `gh auth identity create`",
		},
		{
			name:    "intermediate --account on auth before identity create errors",
			args:    []string{"auth", "--account", "alice", "identity", "create", "work"},
			wantErr: "`--account` is not supported for `gh auth identity create`",
		},
		{
			name:    "intermediate --account on auth identity before create errors",
			args:    []string{"auth", "identity", "--account", "alice", "create", "work"},
			wantErr: "`--account` is not supported for `gh auth identity create`",
		},
		{
			name:    "leading --hostname=val followed by --account=val before auth identity create errors",
			args:    []string{"--hostname=github.com", "--account=alice", "auth", "identity", "create", "work"},
			wantErr: "`--account` is not supported for `gh auth identity create`",
		},
		{
			name:    "leading -h val followed by --account before auth identity create errors",
			args:    []string{"-h", "github.com", "--account", "alice", "auth", "identity", "create", "work"},
			wantErr: "`--account` is not supported for `gh auth identity create`",
		},
		{
			name:    "intermediate -h val followed by --account on auth before identity create errors",
			args:    []string{"auth", "-h", "github.com", "--account", "alice", "identity", "create", "work"},
			wantErr: "`--account` is not supported for `gh auth identity create`",
		},
		{
			name:    "intermediate -h val followed by --account on auth identity before create errors",
			args:    []string{"auth", "identity", "-h", "github.com", "--account", "alice", "create", "work"},
			wantErr: "`--account` is not supported for `gh auth identity create`",
		},
		{
			name:    "intermediate -hgithub.com attached value followed by --account before create errors",
			args:    []string{"auth", "identity", "-hgithub.com", "--account", "alice", "create", "work"},
			wantErr: "`--account` is not supported for `gh auth identity create`",
		},
		{
			name:    "intermediate --hostname val followed by --account on auth identity before create errors",
			args:    []string{"auth", "identity", "--hostname", "github.com", "--account", "alice", "create", "work"},
			wantErr: "`--account` is not supported for `gh auth identity create`",
		},
		{
			name:     "value looking like --account=foo passed to --hostname before create is not rejected as unsupported flag",
			args:     []string{"auth", "identity", "--hostname", "--account=foo", "create", "work"},
			wantArgs: []string{"auth", "identity", "--hostname", "--account=foo", "create", "work"},
			wantHas:  false,
		},
		{
			name:     "template value looking like --account=demo before auth status is untouched",
			args:     []string{"auth", "--template", "--account=demo", "status", "--json", "hosts"},
			wantArgs: []string{"auth", "--template", "--account=demo", "status", "--json", "hosts"},
			wantHas:  false,
		},
		{
			name:     "local --account directly after create before positional arg is allowed",
			args:     []string{"auth", "identity", "create", "--account", "bob", "work"},
			wantArgs: []string{"auth", "identity", "create", "--account", "bob", "work"},
			wantHas:  false,
		},
		{
			name:     "local --account after create and positional arg is allowed",
			args:     []string{"auth", "identity", "create", "work", "--account", "bob"},
			wantArgs: []string{"auth", "identity", "create", "work", "--account", "bob"},
			wantHas:  false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv(EnvExperimentalMultiAccount, "1")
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

	t.Setenv(EnvExperimentalMultiAccount, "1")
	resolver := authresolve.NewWithAuth(nil)
	resolver.SetSelection(authresolve.Selection{Account: "bob", Source: authresolve.SourceFlag})
	f := &Factory{AccountResolver: resolver}
	assert.Equal(t, []string{"GH_ACCOUNT=bob"}, AccountEnv(f))

	t.Setenv(EnvExperimentalMultiAccount, "")
	assert.Nil(t, AccountEnv(f))
}
