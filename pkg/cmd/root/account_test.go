package root

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/cli/cli/v2/internal/authresolve"
	"github.com/cli/cli/v2/internal/browser"
	"github.com/cli/cli/v2/internal/config"
	"github.com/cli/cli/v2/internal/gh"
	"github.com/cli/cli/v2/internal/telemetry"
	"github.com/cli/cli/v2/internal/update"
	"github.com/cli/cli/v2/pkg/cmdutil"
	"github.com/cli/cli/v2/pkg/extensions"
	"github.com/cli/cli/v2/pkg/iostreams"
	"github.com/spf13/cobra"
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
	return &cmdutil.Factory{
		IOStreams:       ios,
		Config:          cfgFunc,
		AccountResolver: authresolve.New(cfgFunc),
		Browser:         &browser.Stub{},
		ExtensionManager: &extensions.ExtensionManagerMock{
			ListFunc: func() []extensions.Extension { return nil },
		},
	}
}

func executeWithAccountArgs(rootCmd *cobra.Command, f *cmdutil.Factory, args []string) error {
	preparedArgs, _, err := cmdutil.PrepareAccountArgs(rootCmd, f, args)
	if err != nil {
		return err
	}
	rootCmd.SetArgs(preparedArgs)
	return rootCmd.Execute()
}

func TestAccountFlagWiring(t *testing.T) {
	t.Run("registers --account flag on root command", func(t *testing.T) {
		f := newTestRootFactory(t, nil)
		rootCmd, err := NewCmdRoot(f, &telemetry.NoOpService{}, "1.0.0", "")
		require.NoError(t, err)
		assert.NotNil(t, rootCmd.PersistentFlags().Lookup("account"))
	})

	t.Run("hides --account from auth help and shows it on normal commands", func(t *testing.T) {
		f := newTestRootFactory(t, nil)
		rootCmd, err := NewCmdRoot(f, &telemetry.NoOpService{}, "1.0.0", "")
		require.NoError(t, err)

		for _, path := range [][]string{{"auth", "status"}, {"auth", "switch"}, {"auth", "token"}} {
			cmd, _, err := rootCmd.Find(path)
			require.NoError(t, err)
			var buf bytes.Buffer
			WriteHelp(&buf, f.IOStreams.ColorScheme(), cmd)
			assert.NotContains(t, buf.String(), "--account", "help for %v should hide --account", path)
		}

		prList, _, err := rootCmd.Find([]string{"pr", "list"})
		require.NoError(t, err)
		var prBuf bytes.Buffer
		WriteHelp(&prBuf, f.IOStreams.ColorScheme(), prList)
		assert.Contains(t, prBuf.String(), "--account")
	})

	t.Run("rejects --account on auth group and subcommands, hides from completions, and accepts GH_ACCOUNT", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			args    []string
			wantErr string
		}{
			{
				name:    "bare auth group with trailing --account",
				args:    []string{"auth", "--account", "alice"},
				wantErr: "`--account` is not supported for `gh auth`",
			},
			{
				name:    "bare auth group with leading --account",
				args:    []string{"--account", "alice", "auth"},
				wantErr: "`--account` is not supported for `gh auth`",
			},
			{
				name:    "auth status",
				args:    []string{"auth", "status", "--account", "alice"},
				wantErr: "`--account` is not supported for `gh auth status`",
			},
			{
				name:    "auth switch",
				args:    []string{"auth", "switch", "--account", "alice"},
				wantErr: "`--account` is not supported for `gh auth switch`",
			},
			{
				name:    "auth logout",
				args:    []string{"auth", "logout", "--account", "alice"},
				wantErr: "`--account` is not supported for `gh auth logout`",
			},
			{
				name:    "auth token",
				args:    []string{"auth", "token", "--account", "alice"},
				wantErr: "`--account` is not supported for `gh auth token`",
			},
			{
				name:    "leading --account before auth switch",
				args:    []string{"--account", "alice", "auth", "switch"},
				wantErr: "`--account` is not supported for `gh auth switch`",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				f := newTestRootFactory(t, nil)
				rootCmd, err := NewCmdRoot(f, &telemetry.NoOpService{}, "1.0.0", "")
				require.NoError(t, err)

				rootCmd.SetArgs(tc.args)
				err = rootCmd.Execute()
				require.ErrorContains(t, err, tc.wantErr)
			})
		}

		t.Run("unknown auth subcommand keeps nested suggestion behavior", func(t *testing.T) {
			prevFailed := hasFailed
			t.Cleanup(func() { hasFailed = prevFailed })
			hasFailed = false

			ios, _, _, stderr := iostreams.Test()
			mc := config.NewMockConfig()
			mc.Set("github.com", "oauth_token", "gho_TEST")
			cfgFunc := func() (gh.Config, error) { return mc, nil }
			f := &cmdutil.Factory{
				IOStreams:       ios,
				Config:          cfgFunc,
				AccountResolver: authresolve.New(cfgFunc),
				Browser:         &browser.Stub{},
				ExtensionManager: &extensions.ExtensionManagerMock{
					ListFunc: func() []extensions.Extension { return nil },
				},
			}
			rootCmd, err := NewCmdRoot(f, &telemetry.NoOpService{}, "1.0.0", "")
			require.NoError(t, err)

			rootCmd.SetArgs([]string{"auth", "bogus"})
			require.NoError(t, rootCmd.Execute())
			assert.True(t, HasFailed())
			assert.Contains(t, stderr.String(), `unknown command "bogus" for "gh auth"`)
		})

		t.Run("shell completion hides --account on auth, shows it on pr list, and allows --account inside __complete", func(t *testing.T) {
			for _, tc := range []struct {
				name        string
				args        []string
				wantContain string
				wantAbsent  string
			}{
				{
					name:       "auth group omits --account",
					args:       []string{cobra.ShellCompRequestCmd, "auth", "--"},
					wantAbsent: "--account",
				},
				{
					name:       "auth switch omits --account",
					args:       []string{cobra.ShellCompRequestCmd, "auth", "switch", "--"},
					wantAbsent: "--account",
				},
				{
					name:        "pr list includes --account",
					args:        []string{cobra.ShellCompRequestCmd, "pr", "list", "--"},
					wantContain: "--account",
				},
				{
					name:        "__complete with leading --account completes target subcommand flags",
					args:        []string{cobra.ShellCompRequestCmd, "--account", "bob", "pr", "list", "--li"},
					wantContain: "--limit",
				},
			} {
				t.Run(tc.name, func(t *testing.T) {
					f := newTestRootFactory(t, nil)
					rootCmd, err := NewCmdRoot(f, &telemetry.NoOpService{}, "1.0.0", "")
					require.NoError(t, err)

					var outBuf, errBuf bytes.Buffer
					rootCmd.SetOut(&outBuf)
					rootCmd.SetErr(&errBuf)
					require.NoError(t, executeWithAccountArgs(rootCmd, f, tc.args))
					if tc.wantContain != "" {
						assert.Contains(t, outBuf.String(), tc.wantContain)
					}
					if tc.wantAbsent != "" {
						assert.NotContains(t, outBuf.String(), tc.wantAbsent)
					}
				})
			}
		})

		t.Run("GH_ACCOUNT is cleared on auth subcommands", func(t *testing.T) {
			t.Setenv("GH_ACCOUNT", "bob")
			f := newTestRootFactory(t, nil)
			rootCmd, err := NewCmdRoot(f, &telemetry.NoOpService{}, "1.0.0", "")
			require.NoError(t, err)

			authCmd, _, err := rootCmd.Find([]string{"auth"})
			require.NoError(t, err)
			probeRan := false
			authCmd.AddCommand(&cobra.Command{
				Use: "probe",
				RunE: func(_ *cobra.Command, _ []string) error {
					probeRan = true
					return nil
				},
			})

			f.AccountResolver.SetSelection(authresolve.Selection{Account: "stale", Source: authresolve.SourceFlag})
			rootCmd.SetArgs([]string{"auth", "probe"})
			require.NoError(t, rootCmd.Execute())
			assert.True(t, probeRan)
			assert.Equal(t, authresolve.Selection{}, f.AccountResolver.Selection())
		})
	})

	t.Run("applies --account on commands that shadow PersistentPreRunE (agent-task and skill)", func(t *testing.T) {

		t.Run("agent-task", func(t *testing.T) {
			cfg, _ := config.NewIsolatedTestConfig(t, "")
			_, err := cfg.Authentication().Login("github.com", "classic-active", "ghp_CLASSIC", "", false)
			require.NoError(t, err)
			_, err = cfg.Authentication().Login("github.com", "oauth-bob", "gho_BOB_OAUTH", "", false)
			require.NoError(t, err)
			require.NoError(t, cfg.Authentication().SwitchUser("github.com", "classic-active"))

			f := newTestRootFactory(t, cfg)
			rootCmd, err := NewCmdRoot(f, &telemetry.NoOpService{}, "1.0.0", "")
			require.NoError(t, err)

			// Without --account, classic-active (ghp_) fails agent-task's OAuth check;
			// with --account oauth-bob, ApplyAccountSelection runs before requireOAuthToken.
			rootCmd.SetArgs([]string{"agent-task", "--account", "oauth-bob"})
			require.NoError(t, rootCmd.Execute())
			assert.Equal(t, "oauth-bob", f.AccountResolver.Selection().Account)
			assert.Equal(t, authresolve.SourceFlag, f.AccountResolver.Selection().Source)
		})

		t.Run("skill", func(t *testing.T) {
			f := newTestRootFactory(t, nil)
			rootCmd, err := NewCmdRoot(f, &telemetry.NoOpService{}, "1.0.0", "")
			require.NoError(t, err)

			skillCmd, _, err := rootCmd.Find([]string{"skill"})
			require.NoError(t, err)
			var seen authresolve.Selection
			skillCmd.AddCommand(&cobra.Command{
				Use: "probe",
				RunE: func(_ *cobra.Command, _ []string) error {
					seen = f.AccountResolver.Selection()
					return nil
				},
			})

			rootCmd.SetArgs([]string{"skill", "probe", "--account", "bob"})
			require.NoError(t, rootCmd.Execute())
			assert.Equal(t, authresolve.Selection{Account: "bob", Source: authresolve.SourceFlag}, seen)
		})
	})

	t.Run("non-shell aliases propagate --account before or after alias name, preserve $1 args, and reject auth aliases", func(t *testing.T) {

		for _, tc := range []struct {
			name     string
			alias    string
			target   string
			args     []string
			wantAcc  string
			wantArgs []string
			wantErr  string
		}{
			{
				name:    "flag after alias",
				alias:   "go-probe",
				target:  "probe-target",
				args:    []string{"go-probe", "--account", "bob"},
				wantAcc: "bob",
			},
			{
				name:    "flag before alias",
				alias:   "go-probe",
				target:  "probe-target",
				args:    []string{"--account", "bob", "go-probe"},
				wantAcc: "bob",
			},
			{
				name:     "leading --account stripped before $1 placeholder substitution",
				alias:    "param-probe",
				target:   "probe-target $1 $2",
				args:     []string{"--account", "bob", "param-probe", "first", "second"},
				wantAcc:  "bob",
				wantArgs: []string{"first", "second"},
			},
			{
				name:     "leading --account=val stripped before $1 placeholder substitution",
				alias:    "param-probe",
				target:   "probe-target $1",
				args:     []string{"--account=bob", "param-probe", "only"},
				wantAcc:  "bob",
				wantArgs: []string{"only"},
			},
			{
				name:    "flag before auth alias is rejected",
				alias:   "my-auth",
				target:  "auth switch",
				args:    []string{"--account", "bob", "my-auth"},
				wantErr: "`--account` is not supported for `gh auth switch`",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				mc := config.NewMockConfig()
				mc.Set("github.com", "oauth_token", "gho_TEST")
				f := newTestRootFactory(t, mc)
				rootCmd, err := NewCmdRoot(f, &telemetry.NoOpService{}, "1.0.0", "")
				require.NoError(t, err)

				var seen authresolve.Selection
				var seenArgs []string
				rootCmd.AddCommand(&cobra.Command{
					Use: "probe-target",
					RunE: func(_ *cobra.Command, args []string) error {
						seen = f.AccountResolver.Selection()
						seenArgs = args
						return nil
					},
				})
				rootCmd.AddCommand(newCmdAlias(f, f.IOStreams, tc.alias, tc.target))

				err = executeWithAccountArgs(rootCmd, f, tc.args)
				if tc.wantErr != "" {
					require.ErrorContains(t, err, tc.wantErr)
					return
				}
				require.NoError(t, err)
				assert.Equal(t, tc.wantAcc, seen.Account)
				assert.Equal(t, authresolve.SourceFlag, seen.Source)
				if tc.wantArgs != nil {
					assert.Equal(t, tc.wantArgs, seenArgs)
				}
			})
		}
	})

	t.Run("shell aliases preserve post-command --account and propagate pre-command --account without mutating parent env", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("shell alias execution test requires POSIX sh")
		}
		t.Setenv("GH_ACCOUNT", "ambient-alice")

		for _, tc := range []struct {
			name    string
			args    []string
			wantOut string
		}{
			{
				name:    "pre-command --account sets GH_ACCOUNT and keeps post-command --account",
				args:    []string{"--account", "bob", "deploy", "--account", "prod"},
				wantOut: "bob:--account:prod",
			},
			{
				name:    "post-command --account is passed untouched without overriding GH_ACCOUNT",
				args:    []string{"deploy", "--account", "prod"},
				wantOut: "ambient-alice:--account:prod",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				ios, _, stdout, _ := iostreams.Test()
				mc := config.NewMockConfig()
				mc.Set("github.com", "oauth_token", "gho_TEST")
				cfgFunc := func() (gh.Config, error) { return mc, nil }
				f := &cmdutil.Factory{
					IOStreams:       ios,
					Config:          cfgFunc,
					AccountResolver: authresolve.New(cfgFunc),
					Browser:         &browser.Stub{},
					ExtensionManager: &extensions.ExtensionManagerMock{
						ListFunc: func() []extensions.Extension { return nil },
					},
				}
				rootCmd, err := NewCmdRoot(f, &telemetry.NoOpService{}, "1.0.0", "")
				require.NoError(t, err)
				rootCmd.AddCommand(newCmdShellAlias(f, ios, "deploy", `!printf '%s:%s:%s' "$GH_ACCOUNT" "$1" "$2"`))

				require.NoError(t, executeWithAccountArgs(rootCmd, f, tc.args))
				assert.Equal(t, tc.wantOut, stdout.String())
				assert.Equal(t, "ambient-alice", os.Getenv("GH_ACCOUNT"))
			})
		}
	})

	t.Run("extensions and extension exec separate pre-command --account from post-command --account", func(t *testing.T) {

		t.Run("gh --account bob my-ext --account staging sets bob before PreRun and preserves --account staging", func(t *testing.T) {
			var dispatchedArgs []string
			var preRunSelection authresolve.Selection
			preRunDone := make(chan struct{})

			ext := &extensions.ExtensionMock{
				NameFunc:           func() string { return "my-ext" },
				CurrentVersionFunc: func() string { return "1.0.0" },
				IsPinnedFunc:       func() bool { return false },
			}
			em := &extensions.ExtensionManagerMock{
				ListFunc: func() []extensions.Extension { return nil },
				DispatchFunc: func(args []string, _ io.Reader, _, _ io.Writer) (bool, error) {
					dispatchedArgs = append([]string(nil), args...)
					return true, nil
				},
			}
			f := newTestRootFactory(t, nil)
			f.ExtensionManager = em
			rootCmd, err := NewCmdRoot(f, &telemetry.NoOpService{}, "1.0.0", "")
			require.NoError(t, err)

			extCmd := NewCmdExtension(f.IOStreams, em, ext, func(_ extensions.ExtensionManager, _ extensions.Extension) (*update.ReleaseInfo, error) {
				preRunSelection = f.AccountResolver.Selection()
				close(preRunDone)
				return nil, nil
			})
			rootCmd.AddCommand(extCmd)

			require.NoError(t, executeWithAccountArgs(rootCmd, f, []string{"--account", "bob", "my-ext", "--account", "staging", "--", "--other"}))
			<-preRunDone
			assert.Equal(t, authresolve.Selection{Account: "bob", Source: authresolve.SourceFlag}, preRunSelection)
			assert.Equal(t, []string{"my-ext", "--account", "staging", "--", "--other"}, dispatchedArgs)
		})

		t.Run("gh my-ext --account prod passes --account prod untouched without selecting prod", func(t *testing.T) {
			t.Setenv("GH_ACCOUNT", "")
			var dispatchedArgs []string
			var preRunSelection authresolve.Selection
			preRunDone := make(chan struct{})

			ext := &extensions.ExtensionMock{
				NameFunc:           func() string { return "my-ext" },
				CurrentVersionFunc: func() string { return "1.0.0" },
				IsPinnedFunc:       func() bool { return false },
			}
			em := &extensions.ExtensionManagerMock{
				ListFunc: func() []extensions.Extension { return nil },
				DispatchFunc: func(args []string, _ io.Reader, _, _ io.Writer) (bool, error) {
					dispatchedArgs = append([]string(nil), args...)
					return true, nil
				},
			}
			f := newTestRootFactory(t, nil)
			f.ExtensionManager = em
			rootCmd, err := NewCmdRoot(f, &telemetry.NoOpService{}, "1.0.0", "")
			require.NoError(t, err)

			extCmd := NewCmdExtension(f.IOStreams, em, ext, func(_ extensions.ExtensionManager, _ extensions.Extension) (*update.ReleaseInfo, error) {
				preRunSelection = f.AccountResolver.Selection()
				close(preRunDone)
				return nil, nil
			})
			rootCmd.AddCommand(extCmd)

			require.NoError(t, executeWithAccountArgs(rootCmd, f, []string{"my-ext", "--account", "prod"}))
			<-preRunDone
			assert.Equal(t, authresolve.Selection{}, preRunSelection)
			assert.Equal(t, []string{"my-ext", "--account", "prod"}, dispatchedArgs)
		})

		t.Run("extension exec", func(t *testing.T) {
			var dispatchedArgs []string
			var dispatchSelection authresolve.Selection

			f := newTestRootFactory(t, nil)
			f.ExtensionManager = &extensions.ExtensionManagerMock{
				ListFunc: func() []extensions.Extension { return nil },
				DispatchFunc: func(args []string, _ io.Reader, _, _ io.Writer) (bool, error) {
					dispatchedArgs = append([]string(nil), args...)
					dispatchSelection = f.AccountResolver.Selection()
					return true, nil
				},
			}
			rootCmd, err := NewCmdRoot(f, &telemetry.NoOpService{}, "1.0.0", "")
			require.NoError(t, err)

			require.NoError(t, executeWithAccountArgs(rootCmd, f, []string{"--account", "bob", "extension", "exec", "my-ext", "--account", "staging", "--", "--other"}))
			assert.Equal(t, authresolve.Selection{Account: "bob", Source: authresolve.SourceFlag}, dispatchSelection)
			assert.Equal(t, []string{"my-ext", "--account", "staging", "--", "--other"}, dispatchedArgs)

			// Post-command --account without leading --account is untouched.
			t.Setenv("GH_ACCOUNT", "")
			require.NoError(t, executeWithAccountArgs(rootCmd, f, []string{"extension", "exec", "my-ext", "--account", "prod"}))
			assert.Equal(t, authresolve.Selection{}, dispatchSelection)
			assert.Equal(t, []string{"my-ext", "--account", "prod"}, dispatchedArgs)

			// Missing extension name after stripping leading --account returns an argument error.
			err = executeWithAccountArgs(rootCmd, f, []string{"--account", "bob", "extension", "exec"})
			require.ErrorContains(t, err, "requires at least 1 arg(s)")
		})
	})

	t.Run("copilot strips pre-command --account and preserves post-command args", func(t *testing.T) {
		ios, _, stdout, _ := iostreams.Test()
		mc := config.NewMockConfig()
		mc.Set("github.com", "oauth_token", "gho_TEST")
		cfgFunc := func() (gh.Config, error) { return mc, nil }
		f := &cmdutil.Factory{
			IOStreams:       ios,
			Config:          cfgFunc,
			AccountResolver: authresolve.New(cfgFunc),
			Browser:         &browser.Stub{},
			ExtensionManager: &extensions.ExtensionManagerMock{
				ListFunc: func() []extensions.Extension { return nil },
			},
		}
		rootCmd, err := NewCmdRoot(f, &telemetry.NoOpService{}, "1.0.0", "")
		require.NoError(t, err)

		require.NoError(t, executeWithAccountArgs(rootCmd, f, []string{"--account", "bob", "copilot", "--help"}))
		assert.Equal(t, authresolve.Selection{Account: "bob", Source: authresolve.SourceFlag}, f.AccountResolver.Selection())
		assert.True(t, strings.Contains(stdout.String(), "GitHub Copilot CLI"))
	})

	t.Run("help subcommand hides --account from shell completion", func(t *testing.T) {
		f := newTestRootFactory(t, nil)
		rootCmd, err := NewCmdRoot(f, &telemetry.NoOpService{}, "1.0.0", "")
		require.NoError(t, err)

		var compOut, compErr bytes.Buffer
		rootCmd.SetOut(&compOut)
		rootCmd.SetErr(&compErr)
		require.NoError(t, executeWithAccountArgs(rootCmd, f, []string{cobra.ShellCompRequestCmd, "help", "--"}))
		assert.NotContains(t, compOut.String(), "--account")
	})

	t.Run("root --account does not count toward command flag count in repo create and search repos", func(t *testing.T) {
		f := newTestRootFactory(t, nil)
		rootCmd, err := NewCmdRoot(f, &telemetry.NoOpService{}, "1.0.0", "")
		require.NoError(t, err)
		err = executeWithAccountArgs(rootCmd, f, []string{"--account", "bob", "repo", "create"})
		require.ErrorContains(t, err, "at least one argument required in non-interactive mode")

		f2 := newTestRootFactory(t, nil)
		rootCmd2, err := NewCmdRoot(f2, &telemetry.NoOpService{}, "1.0.0", "")
		require.NoError(t, err)
		err = executeWithAccountArgs(rootCmd2, f2, []string{"--account", "bob", "search", "repos"})
		require.ErrorContains(t, err, "specify search keywords or flags")
	})

	t.Run("auth identity create uses local --account while sibling subcommands reject global --account", func(t *testing.T) {
		t.Run("create shows local --account in help and accepts local flag positions only", func(t *testing.T) {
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

					require.NoError(t, executeWithAccountArgs(rootCmd, f, tc.args))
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
			require.NoError(t, executeWithAccountArgs(compRootCmd, f, []string{cobra.ShellCompRequestCmd, "auth", "identity", "create", "--"}))
			assert.Contains(t, compOut.String(), "--account")
		})

		t.Run("rejects pre-command, intermediate, and alias --account before auth identity create without creating identity", func(t *testing.T) {
			for _, tc := range []struct {
				name  string
				alias bool
				args  []string
			}{
				{
					name: "leading --account space before auth identity create",
					args: []string{"--account", "alice", "auth", "identity", "create", "work"},
				},
				{
					name: "leading --account=val before auth identity create",
					args: []string{"--account=alice", "auth", "identity", "create", "work"},
				},
				{
					name: "leading --account combined with local --account",
					args: []string{"--account", "alice", "auth", "identity", "create", "work", "--account", "bob"},
				},
				{
					name: "intermediate --account on auth before identity create",
					args: []string{"auth", "--account", "alice", "identity", "create", "work"},
				},
				{
					name: "intermediate --account on auth identity before create",
					args: []string{"auth", "identity", "--account", "alice", "create", "work"},
				},
				{
					name: "leading --hostname=val followed by --account=val before auth identity create",
					args: []string{"--hostname=github.com", "--account=alice", "auth", "identity", "create", "work"},
				},
				{
					name: "leading -h val followed by --account before auth identity create",
					args: []string{"-h", "github.com", "--account", "alice", "auth", "identity", "create", "work"},
				},
				{
					name: "intermediate -h val followed by --account on auth before identity create",
					args: []string{"auth", "-h", "github.com", "--account", "alice", "identity", "create", "work"},
				},
				{
					name: "intermediate -h val followed by --account on auth identity before create",
					args: []string{"auth", "identity", "-h", "github.com", "--account", "alice", "create", "work"},
				},
				{
					name: "intermediate --hostname val followed by --account on auth identity before create",
					args: []string{"auth", "identity", "--hostname", "github.com", "--account", "alice", "create", "work"},
				},
				{
					name:  "leading --account before alias to auth identity create",
					alias: true,
					args:  []string{"--account", "alice", "id-create", "work"},
				},
			} {
				t.Run(tc.name, func(t *testing.T) {
					cfg, _ := config.NewIsolatedTestConfig(t, "")
					_, err := cfg.Authentication().Login("github.com", "alice", "gho_ALICE", "https", false)
					require.NoError(t, err)
					_, err = cfg.Authentication().Login("github.com", "bob", "gho_BOB", "https", false)
					require.NoError(t, err)
					if tc.alias {
						cfg.Aliases().Add("id-create", "auth identity create")
					}

					f := newTestRootFactory(t, cfg)
					rootCmd, err := NewCmdRoot(f, &telemetry.NoOpService{}, "1.0.0", "")
					require.NoError(t, err)

					err = executeWithAccountArgs(rootCmd, f, tc.args)
					require.ErrorContains(t, err, "`--account` is not supported for `gh auth identity create`")

					_, statErr := os.Stat(filepath.Join(os.Getenv("GH_CONFIG_DIR"), "identities", "work.gitconfig"))
					require.ErrorIs(t, statErr, os.ErrNotExist)
				})
			}

			t.Run("hostname value looking like --account=foo before create is not rejected as unsupported flag", func(t *testing.T) {
				cfg, _ := config.NewIsolatedTestConfig(t, "")
				_, err := cfg.Authentication().Login("github.com", "bob", "gho_BOB", "https", false)
				require.NoError(t, err)

				f := newTestRootFactory(t, cfg)
				rootCmd, err := NewCmdRoot(f, &telemetry.NoOpService{}, "1.0.0", "")
				require.NoError(t, err)

				err = executeWithAccountArgs(rootCmd, f, []string{"auth", "identity", "--hostname", "--account=foo", "create", "work", "--account", "bob"})
				require.Error(t, err)
				assert.NotContains(t, err.Error(), "`--account` is not supported")
			})

			t.Run("auth --template '--account=demo' status --json hosts succeeds", func(t *testing.T) {
				cfg, _ := config.NewIsolatedTestConfig(t, "")
				ios, _, stdout, _ := iostreams.Test()
				cfgFunc := func() (gh.Config, error) { return cfg, nil }
				f := &cmdutil.Factory{
					IOStreams:       ios,
					Config:          cfgFunc,
					AccountResolver: authresolve.New(cfgFunc),
					Browser:         &browser.Stub{},
					ExtensionManager: &extensions.ExtensionManagerMock{
						ListFunc: func() []extensions.Extension { return nil },
					},
				}
				rootCmd, err := NewCmdRoot(f, &telemetry.NoOpService{}, "1.0.0", "")
				require.NoError(t, err)

				require.NoError(t, executeWithAccountArgs(rootCmd, f, []string{"auth", "--template", "--account=demo", "status", "--json", "hosts"}))
				assert.Equal(t, "--account=demo", stdout.String())
			})
		})

		t.Run("edit, list, view, delete, and reset hide and reject --account", func(t *testing.T) {
			for _, tc := range []struct {
				path    []string
				args    []string
				wantErr string
			}{
				{
					path:    []string{"auth", "identity", "edit"},
					args:    []string{"auth", "identity", "edit", "work", "--account", "bob"},
					wantErr: "`--account` is not supported for `gh auth identity edit`",
				},
				{
					path:    []string{"auth", "identity", "list"},
					args:    []string{"auth", "identity", "list", "--account", "bob"},
					wantErr: "`--account` is not supported for `gh auth identity list`",
				},
				{
					path:    []string{"auth", "identity", "view"},
					args:    []string{"auth", "identity", "view", "work", "--account", "bob"},
					wantErr: "`--account` is not supported for `gh auth identity view`",
				},
				{
					path:    []string{"auth", "identity", "delete"},
					args:    []string{"auth", "identity", "delete", "work", "--account", "bob"},
					wantErr: "`--account` is not supported for `gh auth identity delete`",
				},
				{
					path:    []string{"auth", "identity", "reset"},
					args:    []string{"auth", "identity", "reset", "--account", "bob"},
					wantErr: "`--account` is not supported for `gh auth identity reset`",
				},
				{
					path:    []string{"auth", "use"},
					args:    []string{"auth", "use", "work", "--account", "bob"},
					wantErr: "`--account` is not supported for `gh auth use`",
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
				require.ErrorContains(t, err, tc.wantErr)
			}

			for _, sub := range []string{"edit", "list", "reset"} {
				f := newTestRootFactory(t, nil)
				rootCmd, err := NewCmdRoot(f, &telemetry.NoOpService{}, "1.0.0", "")
				require.NoError(t, err)
				var compOut, compErr bytes.Buffer
				rootCmd.SetOut(&compOut)
				rootCmd.SetErr(&compErr)
				require.NoError(t, executeWithAccountArgs(rootCmd, f, []string{cobra.ShellCompRequestCmd, "auth", "identity", sub, "--"}))
				assert.NotContains(t, compOut.String(), "--account")
			}
		})
	})
}
