package identity

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	idstore "github.com/cli/cli/v2/internal/identity"
	"github.com/cli/cli/v2/internal/prompter"
	"github.com/cli/cli/v2/pkg/cmdutil"
	"github.com/cli/cli/v2/pkg/iostreams"
	"github.com/google/shlex"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNewCmdReset(t *testing.T) {
	tests := []struct {
		name           string
		input          string
		tty            bool
		wantConfirmed  bool
		expectedErrMsg string
	}{
		{
			name:           "positional argument fails",
			input:          "work --yes",
			expectedErrMsg: "unknown command",
		},
		{
			name:           "non-TTY without --yes fails",
			input:          "",
			tty:            false,
			expectedErrMsg: "`--yes` required when not running interactively",
		},
		{
			name:          "non-TTY with --yes succeeds",
			input:         "--yes",
			tty:           false,
			wantConfirmed: true,
		},
		{
			name:          "non-TTY with -y succeeds",
			input:         "-y",
			tty:           false,
			wantConfirmed: true,
		},
		{
			name:          "TTY without --yes succeeds",
			input:         "",
			tty:           true,
			wantConfirmed: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ios, _, _, _ := iostreams.Test()
			ios.SetStdinTTY(tt.tty)
			ios.SetStdoutTTY(tt.tty)

			var gotOpts *ResetOptions
			cmd := NewCmdReset(&cmdutil.Factory{IOStreams: ios}, func(opts *ResetOptions) error {
				gotOpts = opts
				return nil
			})

			argv, err := shlex.Split(tt.input)
			require.NoError(t, err)
			cmd.SetArgs(argv)
			cmd.SetIn(&bytes.Buffer{})
			cmd.SetOut(&bytes.Buffer{})
			cmd.SetErr(&bytes.Buffer{})

			_, err = cmd.ExecuteC()
			if tt.expectedErrMsg != "" {
				require.ErrorContains(t, err, tt.expectedErrMsg)
				return
			}
			require.NoError(t, err)
			require.NotNil(t, gotOpts)
			assert.Equal(t, tt.wantConfirmed, gotOpts.Confirmed)
		})
	}
}

func TestResetRun(t *testing.T) {
	tests := []struct {
		name           string
		opts           ResetOptions
		tty            bool
		setupState     bool
		orphanAttrOnly bool
		corruptFiles   bool
		prompterStubs  func(t *testing.T, pm *prompter.PrompterMock)
		wantErrIs      error
		wantErrMsg     string
		wantCleared    bool
		wantStderr     []string
	}{
		{
			name: "nothing to reset prints friendly message and exits cleanly",
			opts: ResetOptions{Confirmed: true},
			wantStderr: []string{
				"Nothing to reset",
			},
		},
		{
			name:           "orphaned attribution config is detected and removed instead of reporting nothing to reset",
			opts:           ResetOptions{Confirmed: true},
			orphanAttrOnly: true,
			wantStderr: []string{
				"1 attribution config",
				"Reset `gh` multi-account configuration",
				"Removed 1 attribution config",
			},
		},
		{
			name:        "yes flag resets all managed files and global include while preserving hosts.yml",
			opts:        ResetOptions{Confirmed: true},
			setupState:  true,
			wantCleared: true,
			wantStderr: []string{
				"Resetting `gh` multi-account configuration will remove:",
				"All saved identity profiles in identities/",
				"All repository and directory bindings in auth.gitconfig",
				"Managed scoped Git credential helper configs in credentials/",
				"The managed [include] entry in global Git config",
				"Repository files, commits, worktrees, and saved accounts/tokens in hosts.yml will not be modified or deleted.",
				"Reset `gh` multi-account configuration",
				"Removed 1 identity profile: work",
				"Removed auth.gitconfig (1 binding)",
				"Removed 1 credential config",
				"Removed managed [include] entry from global Git config",
			},
		},
		{
			name:         "resets cleanly even when auth.gitconfig and identity config are corrupted",
			opts:         ResetOptions{Confirmed: true},
			setupState:   true,
			corruptFiles: true,
			wantCleared:  true,
			wantStderr: []string{
				"1 malformed",
				"malformed config; will still be removed",
				"Removed auth.gitconfig (malformed config)",
				"Removed managed [include] entry from global Git config",
			},
		},
		{
			name:       "TTY interactive confirm resets after warning",
			opts:       ResetOptions{Confirmed: false},
			tty:        true,
			setupState: true,
			prompterStubs: func(t *testing.T, pm *prompter.PrompterMock) {
				pm.ConfirmFunc = func(prompt string, def bool) (bool, error) {
					assert.Equal(t, "Reset all multi-account identities, bindings, and managed Git config?", prompt)
					assert.False(t, def)
					return true, nil
				}
			},
			wantCleared: true,
			wantStderr: []string{
				"Resetting `gh` multi-account configuration will remove:",
				"Reset `gh` multi-account configuration",
			},
		},
		{
			name:       "TTY interactive decline cancels without changing files",
			opts:       ResetOptions{Confirmed: false},
			tty:        true,
			setupState: true,
			prompterStubs: func(_ *testing.T, pm *prompter.PrompterMock) {
				pm.ConfirmFunc = func(_ string, def bool) (bool, error) {
					assert.False(t, def)
					return false, nil
				}
			},
			wantErrIs:   cmdutil.CancelError,
			wantCleared: false,
			wantStderr: []string{
				"Resetting `gh` multi-account configuration will remove:",
			},
		},
		{
			name:        "direct non-TTY call without --yes fails without changing files",
			opts:        ResetOptions{Confirmed: false},
			tty:         false,
			setupState:  true,
			wantErrMsg:  "`--yes` required when not running interactively",
			wantCleared: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store, globalGitCfg := newTestStore(t)
			cfg := newTestConfigWithAccounts(t, testAccount{host: "github.com", user: "bob", active: true})

			if tt.setupState {
				require.NoError(t, os.WriteFile(globalGitCfg, []byte("[user]\n\tname = Global User\n"), 0o600))
				_, err := store.CreateIdentity(t.Context(), idstore.Identity{
					Name:     "work",
					Host:     "github.com",
					Account:  "bob",
					GitName:  "Bob Work",
					GitEmail: "bob@corp.example",
				})
				require.NoError(t, err)
				workDir := filepath.Join(t.TempDir(), "work")
				require.NoError(t, os.MkdirAll(workDir, 0o755))
				require.NoError(t, store.SetBinding(t.Context(), idstore.Binding{
					Identity: "work",
					Host:     "github.com",
					Kind:     idstore.ScopeDirectory,
					Path:     workDir,
				}))
				if tt.corruptFiles {
					require.NoError(t, os.WriteFile(store.AuthConfigPath(), []byte("[broken\n"), 0o600))
					require.NoError(t, os.WriteFile(store.IdentityPath("work"), []byte("[broken-id\n"), 0o600))
				}
			}

			if tt.orphanAttrOnly {
				attrPath := store.IdentityAttributionPath("orphan")
				require.NoError(t, os.MkdirAll(filepath.Dir(attrPath), 0o700))
				require.NoError(t, os.WriteFile(attrPath, []byte("[user]\n\tname = Orphan\n"), 0o600))
			}

			ios, _, stdout, stderr := iostreams.Test()
			ios.SetStdinTTY(tt.tty)
			ios.SetStdoutTTY(tt.tty)

			pm := &prompter.PrompterMock{}
			if tt.prompterStubs != nil {
				tt.prompterStubs(t, pm)
			}

			opts := tt.opts
			opts.IO = ios
			opts.Store = func() *idstore.Store { return store }
			opts.Prompter = pm
			opts.Context = t.Context()

			err := resetRun(&opts)
			assert.Empty(t, stdout.String())

			if tt.wantErrIs != nil {
				require.ErrorIs(t, err, tt.wantErrIs)
			} else if tt.wantErrMsg != "" {
				require.ErrorContains(t, err, tt.wantErrMsg)
			} else {
				require.NoError(t, err)
			}

			for _, substr := range tt.wantStderr {
				assert.Contains(t, stderr.String(), substr)
			}

			if tt.setupState {
				if tt.wantCleared {
					_, statErr := os.Stat(store.AuthConfigPath())
					require.ErrorIs(t, statErr, os.ErrNotExist)
					_, statErr = os.Stat(store.IdentityPath("work"))
					require.ErrorIs(t, statErr, os.ErrNotExist)
					_, statErr = os.Stat(store.CredentialPath("github.com"))
					require.ErrorIs(t, statErr, os.ErrNotExist)

					globalData, readErr := os.ReadFile(globalGitCfg)
					require.NoError(t, readErr)
					assert.Contains(t, string(globalData), "name = Global User")
					assert.NotContains(t, string(globalData), "auth.gitconfig")
				} else {
					_, statErr := os.Stat(store.AuthConfigPath())
					require.NoError(t, statErr)
					_, statErr = os.Stat(store.IdentityPath("work"))
					require.NoError(t, statErr)
				}
			}

			if tt.orphanAttrOnly {
				_, statErr := os.Stat(store.IdentityAttributionPath("orphan"))
				require.ErrorIs(t, statErr, os.ErrNotExist)
				assert.NotContains(t, stderr.String(), "Nothing to reset")
			}

			// Saved account and credentials must always remain intact.
			assert.Contains(t, cfg.Authentication().UsersForHost("github.com"), "bob")
			cred, tokErr := cfg.Authentication().TokenForUser("github.com", "bob")
			require.NoError(t, tokErr)
			assert.Equal(t, "gho_token_bob", cred.Token)
		})
	}
}
