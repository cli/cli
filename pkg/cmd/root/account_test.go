package root

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/cli/cli/v2/git"
	"github.com/cli/cli/v2/internal/authresolve"
	"github.com/cli/cli/v2/internal/browser"
	"github.com/cli/cli/v2/internal/config"
	"github.com/cli/cli/v2/internal/gh"
	"github.com/cli/cli/v2/internal/identity"
	"github.com/cli/cli/v2/internal/telemetry"
	"github.com/cli/cli/v2/pkg/cmdutil"
	"github.com/cli/cli/v2/pkg/extensions"
	"github.com/cli/cli/v2/pkg/iostreams"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newTestRootFactory(t *testing.T, cfg gh.Config) *cmdutil.Factory {
	t.Helper()
	ios, _, _, _ := iostreams.Test()
	if cfg == nil {
		mc := config.NewMockConfig()
		mc.Set("github.com", "oauth_token", "gho_TEST")
		cfg = mc
	}
	cfgFunc := func() (gh.Config, error) { return cfg, nil }
	gc := &git.Client{}
	return &cmdutil.Factory{
		IOStreams:       ios,
		Config:          cfgFunc,
		AccountResolver: authresolve.New(cfgFunc),
		GitClient:       gc,
		IdentityStore:   identity.NewStore(identity.StoreOptions{GitClient: gc}),
		Browser:         &browser.Stub{},
		ExtensionManager: &extensions.ExtensionManagerMock{
			ListFunc: func() []extensions.Extension { return nil },
		},
	}
}

func TestAccountFlagWiring(t *testing.T) {
	t.Run("registers --account only on built-in auth-enabled top-level commands", func(t *testing.T) {
		cfg := config.NewMockConfig()
		cfg.Set("github.com", "oauth_token", "gho_TEST")
		cfg.Aliases().Add("co", "pr checkout")
		cfg.Aliases().Add("sh-alias", "!echo hi")

		f := newTestRootFactory(t, cfg)
		f.ExtensionManager = &extensions.ExtensionManagerMock{
			ListFunc: func() []extensions.Extension {
				return []extensions.Extension{
					&extensions.ExtensionMock{NameFunc: func() string { return "myext" }},
				}
			},
		}

		rootCmd, err := NewCmdRoot(f, &telemetry.NoOpService{}, "1.0.0", "")
		require.NoError(t, err)

		// Root itself must NOT define --account.
		assert.Nil(t, rootCmd.PersistentFlags().Lookup("account"))
		assert.Nil(t, rootCmd.Flags().Lookup("account"))

		// Supported built-in top-level commands (without DisableFlagParsing descendants) register persistent --account.
		for _, name := range []string{"pr", "issue", "repo", "api", "gist", "status", "skills", "agent-task", "release", "search", "codespace", "project", "run", "workflow"} {
			sub, _, findErr := rootCmd.Find([]string{name})
			require.NoError(t, findErr, "expected command %q", name)
			assert.NotNil(t, sub.PersistentFlags().Lookup("account"), "expected %q to register persistent --account", name)
		}

		// `gh extension` has a DisableFlagParsing descendant (`extension exec`), so
		// `--account` is attached to its non-disabled subcommands instead of `extension`.
		extCmd, _, findErr := rootCmd.Find([]string{"extension"})
		require.NoError(t, findErr)
		assert.Nil(t, extCmd.PersistentFlags().Lookup("account"))
		assert.Nil(t, extCmd.Flags().Lookup("account"))

		extExecCmd, _, findErr := rootCmd.Find([]string{"extension", "exec"})
		require.NoError(t, findErr)
		assert.Nil(t, extExecCmd.Flag("account"))

		for _, subName := range []string{"install", "upgrade", "search", "browse"} {
			extSub, _, subErr := rootCmd.Find([]string{"extension", subName})
			require.NoError(t, subErr, "expected extension %q", subName)
			assert.NotNil(t, extSub.PersistentFlags().Lookup("account"), "expected extension %q to register persistent --account", subName)
		}

		// Unsupported commands, help topics, copilot, aliases, extensions, and stubs do NOT register --account.
		for _, name := range []string{"auth", "version", "completion", "config", "alias", "accessibility", "actions", "licenses", "preview", "send-telemetry", "copilot", "environment", "reference", "co", "sh-alias", "myext"} {
			sub, _, findErr := rootCmd.Find([]string{name})
			require.NoError(t, findErr, "expected command %q", name)
			assert.Nil(t, sub.PersistentFlags().Lookup("account"), "did not expect %q to register persistent --account", name)
			assert.Nil(t, sub.Flags().Lookup("account"), "did not expect %q to register local --account", name)
		}
	})

	t.Run("extension exec hides --account in help and completion while sibling extension subcommands parse --account", func(t *testing.T) {
		f := newTestRootFactory(t, nil)
		rootCmd, err := NewCmdRoot(f, &telemetry.NoOpService{}, "1.0.0", "")
		require.NoError(t, err)

		extExecCmd, _, err := rootCmd.Find([]string{"extension", "exec"})
		require.NoError(t, err)
		var execHelp bytes.Buffer
		WriteHelp(&execHelp, f.IOStreams.ColorScheme(), extExecCmd)
		assert.NotContains(t, execHelp.String(), "--account")

		var compOut, compErr bytes.Buffer
		rootCmd.SetOut(&compOut)
		rootCmd.SetErr(&compErr)
		rootCmd.SetArgs([]string{cobra.ShellCompRequestCmd, "extension", "exec", "--"})
		require.NoError(t, rootCmd.Execute())
		assert.NotContains(t, compOut.String(), "--account")

		for _, tc := range []struct {
			name string
			args []string
		}{
			{
				name: "leading --account before extension install",
				args: []string{"--account", "bob", "extension", "install", "owner/gh-demo"},
			},
			{
				name: "intermediate --account between extension and install",
				args: []string{"extension", "--account", "bob", "install", "owner/gh-demo"},
			},
			{
				name: "trailing --account after extension install",
				args: []string{"extension", "install", "owner/gh-demo", "--account", "bob"},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				f := newTestRootFactory(t, nil)
				rootCmd, err := NewCmdRoot(f, &telemetry.NoOpService{}, "1.0.0", "")
				require.NoError(t, err)

				installCmd, _, err := rootCmd.Find([]string{"extension", "install"})
				require.NoError(t, err)
				var gotSel authresolve.Selection
				var gotArgs []string
				installCmd.RunE = func(_ *cobra.Command, args []string) error {
					gotSel = f.AccountResolver.Selection()
					gotArgs = append([]string(nil), args...)
					return nil
				}

				rootCmd.SetArgs(tc.args)
				require.NoError(t, rootCmd.Execute())
				assert.Equal(t, authresolve.Selection{Account: "bob", Source: authresolve.SourceFlag}, gotSel)
				assert.Equal(t, []string{"owner/gh-demo"}, gotArgs)
			})
		}
	})

	t.Run("reserved --account flag is not redefined anywhere in the command tree", func(t *testing.T) {
		f := newTestRootFactory(t, nil)
		rootCmd, err := NewCmdRoot(f, &telemetry.NoOpService{}, "1.0.0", "")
		require.NoError(t, err)

		authCmd, _, err := rootCmd.Find([]string{"auth"})
		require.NoError(t, err)
		require.Equal(t, rootCmd, authCmd.Parent())

		helpTopicNames := map[string]bool{}
		for _, ht := range HelpTopics {
			helpTopicNames[ht.name] = true
		}

		isInAuthSubtree := func(cmd *cobra.Command) bool {
			for c := cmd; c != nil && c != rootCmd; c = c.Parent() {
				if c == authCmd {
					return true
				}
			}
			return false
		}

		var walk func(cmd *cobra.Command, inheritedOwner *pflag.Flag, inBuiltInAuth bool)
		walk = func(cmd *cobra.Command, inheritedOwner *pflag.Flag, inBuiltInAuth bool) {
			localFlag := cmd.LocalNonPersistentFlags().Lookup("account")
			persFlag := cmd.PersistentFlags().Lookup("account")
			owner := inheritedOwner

			if cmd != rootCmd {
				builtInAuth := inBuiltInAuth
				if cmd.Parent() == rootCmd {
					builtInAuth = !helpTopicNames[cmd.Name()] && cmdutil.IsAuthCheckEnabled(cmd)
				}

				switch {
				case builtInAuth && owner == nil && !cmd.DisableFlagParsing && !hasDisableFlagParsingDescendant(cmd):
					assert.NotNil(t, persFlag, "expected auth-enabled command %q to register persistent --account", cmd.CommandPath())
					assert.Nil(t, localFlag, "command %q should not also define local --account", cmd.CommandPath())
					owner = persFlag
				case isInAuthSubtree(cmd):
					// Scoped carve-out for the top-level `gh auth` subtree (for example `gh auth identity create --account`).
					assert.Nil(t, persFlag, "auth subtree command %q must not define persistent --account", cmd.CommandPath())
				default:
					assert.Nil(t, persFlag, "unexpected persistent --account flag on %q", cmd.CommandPath())
					assert.Nil(t, localFlag, "unexpected local --account flag on %q", cmd.CommandPath())
				}

				if cmd.DisableFlagParsing {
					assert.Nil(t, owner, "DisableFlagParsing command %q must not inherit --account", cmd.CommandPath())
					assert.Nil(t, persFlag, "DisableFlagParsing command %q must not define persistent --account", cmd.CommandPath())
					assert.Nil(t, localFlag, "DisableFlagParsing command %q must not define local --account", cmd.CommandPath())
					assert.Nil(t, cmd.Flag("account"), "DisableFlagParsing command %q must not expose --account", cmd.CommandPath())
				}

				if owner != nil {
					assert.Same(t, owner, cmd.Flag("account"), "command %q must resolve --account to its owning persistent flag", cmd.CommandPath())
				}

				inBuiltInAuth = builtInAuth
			}

			for _, child := range cmd.Commands() {
				walk(child, owner, inBuiltInAuth)
			}
		}
		walk(rootCmd, nil, false)
	})

	t.Run("Cobra natively parses --account before or after supported commands and subcommands", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			args    []string
			wantSel authresolve.Selection
		}{
			{
				name:    "before command with space",
				args:    []string{"--account", "bob", "pr", "list"},
				wantSel: authresolve.Selection{Account: "bob", Source: authresolve.SourceFlag},
			},
			{
				name:    "before command with equals",
				args:    []string{"--account=bob", "pr", "list"},
				wantSel: authresolve.Selection{Account: "bob", Source: authresolve.SourceFlag},
			},
			{
				name:    "between command and subcommand",
				args:    []string{"pr", "--account", "bob", "list"},
				wantSel: authresolve.Selection{Account: "bob", Source: authresolve.SourceFlag},
			},
			{
				name:    "after subcommand",
				args:    []string{"pr", "list", "--account", "bob"},
				wantSel: authresolve.Selection{Account: "bob", Source: authresolve.SourceFlag},
			},
			{
				name:    "standalone command before",
				args:    []string{"--account", "bob", "status"},
				wantSel: authresolve.Selection{Account: "bob", Source: authresolve.SourceFlag},
			},
			{
				name:    "standalone command after",
				args:    []string{"status", "--account=bob"},
				wantSel: authresolve.Selection{Account: "bob", Source: authresolve.SourceFlag},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Setenv(authresolve.AccountEnvVar, "env-alice")
				f := newTestRootFactory(t, nil)
				rootCmd, err := NewCmdRoot(f, &telemetry.NoOpService{}, "1.0.0", "")
				require.NoError(t, err)

				// Replace target leaf RunE with a no-op so we verify Cobra flag parsing + pre-run hook.
				target, _, err := rootCmd.Find([]string{"pr", "list"})
				require.NoError(t, err)
				var gotSel authresolve.Selection
				target.RunE = func(*cobra.Command, []string) error {
					gotSel = f.AccountResolver.Selection()
					return nil
				}
				statusCmd, _, err := rootCmd.Find([]string{"status"})
				require.NoError(t, err)
				statusCmd.RunE = func(*cobra.Command, []string) error {
					gotSel = f.AccountResolver.Selection()
					return nil
				}

				rootCmd.SetArgs(tc.args)
				require.NoError(t, rootCmd.Execute())
				assert.Equal(t, tc.wantSel, gotSel)
			})
		}
	})

	t.Run("unsupported commands reject --account with Cobra unknown flag error", func(t *testing.T) {
		for _, args := range [][]string{
			{"auth", "--account", "alice"},
			{"--account", "alice", "auth"},
			{"auth", "switch", "--account", "bob"},
			{"--account", "bob", "auth", "switch"},
			{"help", "--account", "bob"},
			{"--account", "bob", "help"},
			{"help", "environment", "--account", "bob"},
			{"environment", "--account", "bob"},
			{"version", "--account", "bob"},
			{"--account", "bob", "version"},
			{"config", "list", "--account", "bob"},
			{"alias", "list", "--account", "bob"},
		} {
			t.Run(strings.Join(args, " "), func(t *testing.T) {
				f := newTestRootFactory(t, nil)
				rootCmd, err := NewCmdRoot(f, &telemetry.NoOpService{}, "1.0.0", "")
				require.NoError(t, err)
				rootCmd.SetOut(io.Discard)
				rootCmd.SetErr(io.Discard)
				rootCmd.SetArgs(args)
				err = rootCmd.Execute()
				require.Error(t, err)
				assert.Contains(t, err.Error(), "unknown flag: --account")
			})
		}
	})

	t.Run("plain aliases support --account before or after alias and override alias-embedded --account", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			aliasVal string
			args     []string
			wantSel  authresolve.Selection
			wantArgs []string
		}{
			{
				name:     "leading --account before plain alias",
				aliasVal: "pr checkout",
				args:     []string{"--account", "bob", "co", "1"},
				wantSel:  authresolve.Selection{Account: "bob", Source: authresolve.SourceFlag},
				wantArgs: []string{"1"},
			},
			{
				name:     "trailing --account after plain alias",
				aliasVal: "pr checkout",
				args:     []string{"co", "--account", "bob", "1"},
				wantSel:  authresolve.Selection{Account: "bob", Source: authresolve.SourceFlag},
				wantArgs: []string{"1"},
			},
			{
				name:     "invocation --account overrides alias-embedded --account",
				aliasVal: "pr checkout --account alice",
				args:     []string{"--account", "bob", "co", "1"},
				wantSel:  authresolve.Selection{Account: "bob", Source: authresolve.SourceFlag},
				wantArgs: []string{"1"},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				cfg := config.NewMockConfig()
				cfg.Set("github.com", "oauth_token", "gho_TEST")
				cfg.Aliases().Add("co", tc.aliasVal)

				f := newTestRootFactory(t, cfg)
				rootCmd, err := NewCmdRoot(f, &telemetry.NoOpService{}, "1.0.0", "")
				require.NoError(t, err)

				checkoutCmd, _, err := rootCmd.Find([]string{"pr", "checkout"})
				require.NoError(t, err)
				var gotSel authresolve.Selection
				var gotArgs []string
				checkoutCmd.RunE = func(_ *cobra.Command, args []string) error {
					gotSel = f.AccountResolver.Selection()
					gotArgs = append([]string(nil), args...)
					return nil
				}

				rootCmd.SetArgs(tc.args)
				require.NoError(t, rootCmd.Execute())
				assert.Equal(t, tc.wantSel, gotSel)
				assert.Equal(t, tc.wantArgs, gotArgs)
			})
		}
	})

	t.Run("GH_ACCOUNT works for indexed and shell aliases", func(t *testing.T) {
		t.Run("indexed alias inherits GH_ACCOUNT", func(t *testing.T) {
			t.Setenv(authresolve.AccountEnvVar, "bob")
			cfg := config.NewMockConfig()
			cfg.Set("github.com", "oauth_token", "gho_TEST")
			cfg.Aliases().Add("pv", "pr view $1")

			f := newTestRootFactory(t, cfg)
			rootCmd, err := NewCmdRoot(f, &telemetry.NoOpService{}, "1.0.0", "")
			require.NoError(t, err)

			viewCmd, _, err := rootCmd.Find([]string{"pr", "view"})
			require.NoError(t, err)
			var gotSel authresolve.Selection
			var gotArgs []string
			viewCmd.RunE = func(_ *cobra.Command, args []string) error {
				gotSel = f.AccountResolver.Selection()
				gotArgs = append([]string(nil), args...)
				return nil
			}

			rootCmd.SetArgs([]string{"pv", "42"})
			require.NoError(t, rootCmd.Execute())
			assert.Equal(t, authresolve.Selection{Account: "bob", Source: authresolve.SourceEnvAccount}, gotSel)
			assert.Equal(t, []string{"42"}, gotArgs)
		})

		t.Run("shell alias inherits ambient GH_ACCOUNT", func(t *testing.T) {
			if runtime.GOOS == "windows" {
				t.Skip("shell test uses POSIX sh")
			}
			t.Setenv(authresolve.AccountEnvVar, "bob")
			outFile := filepath.Join(t.TempDir(), "out.txt")

			cfg := config.NewMockConfig()
			cfg.Set("github.com", "oauth_token", "gho_TEST")
			cfg.Aliases().Add("who", `!printf "%s" "$GH_ACCOUNT" > `+outFile)

			f := newTestRootFactory(t, cfg)
			rootCmd, err := NewCmdRoot(f, &telemetry.NoOpService{}, "1.0.0", "")
			require.NoError(t, err)

			rootCmd.SetArgs([]string{"who"})
			require.NoError(t, rootCmd.Execute())

			got, readErr := os.ReadFile(outFile)
			require.NoError(t, readErr)
			assert.Equal(t, "bob", string(got))
		})
	})

	t.Run("extensions receive --account untouched", func(t *testing.T) {
		var dispatchedArgs []string
		f := newTestRootFactory(t, nil)
		f.ExtensionManager = &extensions.ExtensionManagerMock{
			ListFunc: func() []extensions.Extension {
				return []extensions.Extension{
					&extensions.ExtensionMock{NameFunc: func() string { return "myext" }},
				}
			},
			DispatchFunc: func(args []string, _ io.Reader, _, _ io.Writer) (bool, error) {
				dispatchedArgs = append([]string(nil), args...)
				return true, nil
			},
		}

		rootCmd, err := NewCmdRoot(f, &telemetry.NoOpService{}, "1.0.0", "")
		require.NoError(t, err)

		rootCmd.SetArgs([]string{"--account", "bob", "myext", "--flag", "val"})
		require.NoError(t, rootCmd.Execute())
		assert.Equal(t, []string{"myext", "--account", "bob", "--flag", "val"}, dispatchedArgs)
	})

	t.Run("installAccountSelectionHook wraps non-E PersistentPreRun hooks too", func(t *testing.T) {
		f := newTestRootFactory(t, nil)
		parent := &cobra.Command{Use: "demo"}
		parent.PersistentFlags().String("account", "", "")

		var observedInPreRun authresolve.Selection
		parent.PersistentPreRun = func(*cobra.Command, []string) {
			observedInPreRun = f.AccountResolver.Selection()
		}

		var observedInRun authresolve.Selection
		child := &cobra.Command{
			Use: "sub",
			RunE: func(*cobra.Command, []string) error {
				observedInRun = f.AccountResolver.Selection()
				return nil
			},
		}
		parent.AddCommand(child)

		installAccountSelectionHook(parent, f)
		assert.Nil(t, parent.PersistentPreRun)
		assert.NotNil(t, parent.PersistentPreRunE)

		parent.SetArgs([]string{"sub", "--account", "bob"})
		require.NoError(t, parent.Execute())
		want := authresolve.Selection{Account: "bob", Source: authresolve.SourceFlag}
		assert.Equal(t, want, observedInPreRun)
		assert.Equal(t, want, observedInRun)
	})

	t.Run("help output includes --account on supported commands and omits it on root and auth", func(t *testing.T) {
		f := newTestRootFactory(t, nil)
		rootCmd, err := NewCmdRoot(f, &telemetry.NoOpService{}, "1.0.0", "")
		require.NoError(t, err)

		var rootHelp bytes.Buffer
		WriteHelp(&rootHelp, f.IOStreams.ColorScheme(), rootCmd)
		assert.NotContains(t, rootHelp.String(), "--account")

		prCmd, _, err := rootCmd.Find([]string{"pr", "list"})
		require.NoError(t, err)
		var prHelp bytes.Buffer
		WriteHelp(&prHelp, f.IOStreams.ColorScheme(), prCmd)
		assert.Contains(t, prHelp.String(), "--account")

		authSub, _, err := rootCmd.Find([]string{"auth", "switch"})
		require.NoError(t, err)
		var authHelp bytes.Buffer
		WriteHelp(&authHelp, f.IOStreams.ColorScheme(), authSub)
		assert.NotContains(t, authHelp.String(), "--account")
	})

	t.Run("auth identity create uses local --account while sibling subcommands reject --account", func(t *testing.T) {
		t.Run("create shows local --account in help and accepts local flag", func(t *testing.T) {
			for _, tc := range []struct {
				name    string
				args    []string
				idName  string
				wantAcc string
			}{
				{
					name:    "local --account after name",
					args:    []string{"auth", "identity", "create", "work", "--account", "bob"},
					idName:  "work",
					wantAcc: "bob",
				},
				{
					name:    "local --account before name",
					args:    []string{"auth", "identity", "create", "--account", "bob", "work"},
					idName:  "work",
					wantAcc: "bob",
				},
			} {
				t.Run(tc.name, func(t *testing.T) {
					cfg, _ := config.NewIsolatedTestConfig(t, "")
					_, err := cfg.Authentication().Login("github.com", "bob", "gho_BOB", "https", false)
					require.NoError(t, err)

					f := newTestRootFactory(t, cfg)
					rootCmd, err := NewCmdRoot(f, &telemetry.NoOpService{}, "1.0.0", "")
					require.NoError(t, err)

					createCmd, _, err := rootCmd.Find([]string{"auth", "identity", "create"})
					require.NoError(t, err)
					var helpBuf bytes.Buffer
					WriteHelp(&helpBuf, f.IOStreams.ColorScheme(), createCmd)
					assert.Contains(t, helpBuf.String(), "--account")

					rootCmd.SetArgs(tc.args)
					require.NoError(t, rootCmd.Execute())
					assert.Equal(t, authresolve.Selection{}, f.AccountResolver.Selection())

					data, readErr := os.ReadFile(filepath.Join(os.Getenv("GH_CONFIG_DIR"), "identities", tc.idName+".gitconfig"))
					require.NoError(t, readErr)
					assert.Contains(t, string(data), `account = "`+tc.wantAcc+`"`)
				})
			}

			cfg, _ := config.NewIsolatedTestConfig(t, "")
			f := newTestRootFactory(t, cfg)
			compRootCmd, err := NewCmdRoot(f, &telemetry.NoOpService{}, "1.0.0", "")
			require.NoError(t, err)
			var compOut, compErr bytes.Buffer
			compRootCmd.SetOut(&compOut)
			compRootCmd.SetErr(&compErr)
			compRootCmd.SetArgs([]string{cobra.ShellCompRequestCmd, "auth", "identity", "create", "--"})
			require.NoError(t, compRootCmd.Execute())
			assert.Contains(t, compOut.String(), "--account")
		})

		t.Run("edit, list, view, delete, reset, and use hide and reject --account", func(t *testing.T) {
			for _, tc := range []struct {
				path []string
				args []string
			}{
				{
					path: []string{"auth", "identity", "edit"},
					args: []string{"auth", "identity", "edit", "work", "--account", "bob"},
				},
				{
					path: []string{"auth", "identity", "list"},
					args: []string{"auth", "identity", "list", "--account", "bob"},
				},
				{
					path: []string{"auth", "identity", "view"},
					args: []string{"auth", "identity", "view", "work", "--account", "bob"},
				},
				{
					path: []string{"auth", "identity", "delete"},
					args: []string{"auth", "identity", "delete", "work", "--account", "bob"},
				},
				{
					path: []string{"auth", "identity", "reset"},
					args: []string{"auth", "identity", "reset", "--account", "bob"},
				},
				{
					path: []string{"auth", "use"},
					args: []string{"auth", "use", "work", "--account", "bob"},
				},
			} {
				f := newTestRootFactory(t, nil)
				rootCmd, err := NewCmdRoot(f, &telemetry.NoOpService{}, "1.0.0", "")
				require.NoError(t, err)

				subCmd, _, err := rootCmd.Find(tc.path)
				require.NoError(t, err)
				var helpBuf bytes.Buffer
				WriteHelp(&helpBuf, f.IOStreams.ColorScheme(), subCmd)
				assert.NotContains(t, helpBuf.String(), "--account")

				rootCmd.SetArgs(tc.args)
				err = rootCmd.Execute()
				require.ErrorContains(t, err, "unknown flag: --account")
			}

			for _, sub := range []string{"edit", "list", "reset"} {
				f := newTestRootFactory(t, nil)
				rootCmd, err := NewCmdRoot(f, &telemetry.NoOpService{}, "1.0.0", "")
				require.NoError(t, err)
				var compOut, compErr bytes.Buffer
				rootCmd.SetOut(&compOut)
				rootCmd.SetErr(&compErr)
				rootCmd.SetArgs([]string{cobra.ShellCompRequestCmd, "auth", "identity", sub, "--"})
				require.NoError(t, rootCmd.Execute())
				assert.NotContains(t, compOut.String(), "--account")
			}
		})
	})
}
