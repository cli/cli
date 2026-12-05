package identity

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/cli/cli/v2/internal/flock"
	idstore "github.com/cli/cli/v2/internal/identity"
	"github.com/cli/cli/v2/internal/prompter"
	"github.com/cli/cli/v2/pkg/cmdutil"
	"github.com/cli/cli/v2/pkg/iostreams"
	"github.com/google/shlex"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNewCmdDelete(t *testing.T) {
	tests := []struct {
		name           string
		input          string
		tty            bool
		wantName       string
		wantConfirmed  bool
		expectedErrMsg string
	}{
		{
			name:           "missing name argument",
			input:          "--yes",
			expectedErrMsg: "cannot delete identity: name argument required",
		},
		{
			name:           "too many arguments",
			input:          "work extra --yes",
			expectedErrMsg: "too many arguments",
		},
		{
			name:           "non-TTY without yes fails",
			input:          "work",
			tty:            false,
			expectedErrMsg: "`--yes` required when not running interactively",
		},
		{
			name:          "non-TTY with --yes succeeds",
			input:         "work --yes",
			tty:           false,
			wantName:      "work",
			wantConfirmed: true,
		},
		{
			name:          "non-TTY with -y succeeds",
			input:         "work -y",
			tty:           false,
			wantName:      "work",
			wantConfirmed: true,
		},
		{
			name:          "TTY without --yes succeeds",
			input:         "work",
			tty:           true,
			wantName:      "work",
			wantConfirmed: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ios, _, _, _ := iostreams.Test()
			ios.SetStdinTTY(tt.tty)
			ios.SetStdoutTTY(tt.tty)

			var gotOpts *DeleteOptions
			cmd := NewCmdDelete(&cmdutil.Factory{IOStreams: ios}, func(opts *DeleteOptions) error {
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
			assert.Equal(t, tt.wantName, gotOpts.Name)
			assert.Equal(t, tt.wantConfirmed, gotOpts.Confirmed)
		})
	}
}

func TestDeleteRun(t *testing.T) {
	tests := []struct {
		name           string
		opts           DeleteOptions
		tty            bool
		createIdentity bool
		bindWorkDir    bool
		prompterStubs  func(t *testing.T, store *idstore.Store, pm *prompter.PrompterMock)
		wantErrIs      error
		wantErrMsg     string
		wantDeleted    bool
		wantAccount    string
		wantStderr     []string
	}{
		{
			name: "deletes unbound identity with --yes and leaves saved account untouched",
			opts: DeleteOptions{
				Name:      "work",
				Confirmed: true,
			},
			createIdentity: true,
			wantDeleted:    true,
			wantStderr: []string{
				"Deleted identity work",
				"Saved account bob on github.com and its credentials were not modified.",
			},
		},
		{
			name: "deletes bound identity with --yes and cleans up bindings and global include",
			opts: DeleteOptions{
				Name:      "work",
				Confirmed: true,
			},
			createIdentity: true,
			bindWorkDir:    true,
			wantDeleted:    true,
			wantStderr: []string{
				"Deleted identity work and removed 1 binding",
				"directory:",
				"Saved account bob on github.com and its credentials were not modified.",
			},
		},
		{
			name: "TTY interactive delete with bindings shows bound scopes before prompting",
			opts: DeleteOptions{
				Name:      "work",
				Confirmed: false,
			},
			tty:            true,
			createIdentity: true,
			bindWorkDir:    true,
			prompterStubs: func(t *testing.T, _ *idstore.Store, pm *prompter.PrompterMock) {
				pm.ConfirmFunc = func(prompt string, def bool) (bool, error) {
					assert.Equal(t, `Delete identity "work" (github.com account bob) and remove 1 binding?`, prompt)
					assert.False(t, def)
					return true, nil
				}
			},
			wantDeleted: true,
			wantStderr: []string{
				"Deleting identity work will also remove 1 binding:",
				"Deleted identity work and removed 1 binding",
				"Saved account bob on github.com and its credentials were not modified.",
			},
		},
		{
			name: "TTY interactive cancel leaves identity and bindings intact",
			opts: DeleteOptions{
				Name:      "work",
				Confirmed: false,
			},
			tty:            true,
			createIdentity: true,
			bindWorkDir:    true,
			prompterStubs: func(_ *testing.T, _ *idstore.Store, pm *prompter.PrompterMock) {
				pm.ConfirmFunc = func(prompt string, def bool) (bool, error) {
					assert.False(t, def)
					return false, nil
				}
			},
			wantErrIs:   cmdutil.CancelError,
			wantDeleted: false,
			wantStderr: []string{
				"Deleting identity work will also remove 1 binding:",
			},
		},
		{
			name: "TTY interactive delete refuses if identity is replaced while prompt is open",
			opts: DeleteOptions{
				Name:      "work",
				Confirmed: false,
			},
			tty:            true,
			createIdentity: true,
			prompterStubs: func(t *testing.T, store *idstore.Store, pm *prompter.PrompterMock) {
				pm.ConfirmFunc = func(_ string, _ bool) (bool, error) {
					_, _, err := store.DeleteIdentity(t.Context(), "work")
					require.NoError(t, err)
					_, err = store.CreateIdentity(t.Context(), idstore.Identity{
						Name:    "work",
						Host:    "github.com",
						Account: "alice",
					})
					require.NoError(t, err)
					return true, nil
				}
			},
			wantErrIs:   idstore.ErrIdentityChanged,
			wantDeleted: false,
			wantAccount: "alice",
		},
		{
			name: "TTY interactive delete refuses if bindings change while prompt is open",
			opts: DeleteOptions{
				Name:      "work",
				Confirmed: false,
			},
			tty:            true,
			createIdentity: true,
			prompterStubs: func(t *testing.T, store *idstore.Store, pm *prompter.PrompterMock) {
				pm.ConfirmFunc = func(_ string, _ bool) (bool, error) {
					extraDir := filepath.Join(t.TempDir(), "added-during-prompt")
					require.NoError(t, os.MkdirAll(extraDir, 0o755))
					require.NoError(t, store.SetBinding(t.Context(), idstore.Binding{
						Identity: "work",
						Host:     "github.com",
						Kind:     idstore.ScopeDirectory,
						Path:     extraDir,
					}))
					return true, nil
				}
			},
			wantErrIs:   idstore.ErrIdentityChanged,
			wantDeleted: false,
			wantAccount: "bob",
		},
		{
			name: "direct non-TTY call without --yes fails without deleting",
			opts: DeleteOptions{
				Name:      "work",
				Confirmed: false,
			},
			tty:            false,
			createIdentity: true,
			wantErrMsg:     "`--yes` required when not running interactively",
			wantDeleted:    false,
		},
		{
			name: "nonexistent identity returns ErrIdentityNotFound without prompting",
			opts: DeleteOptions{
				Name:      "missing",
				Confirmed: false,
			},
			tty:            true,
			createIdentity: false,
			wantErrIs:      idstore.ErrIdentityNotFound,
			wantDeleted:    false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store, globalGitCfg := newTestStore(t)
			cfg := newTestConfigWithAccounts(t, testAccount{host: "github.com", user: "bob", active: true})

			var workDir string
			if tt.createIdentity {
				_, err := store.CreateIdentity(t.Context(), idstore.Identity{
					Name:    "work",
					Host:    "github.com",
					Account: "bob",
				})
				require.NoError(t, err)
			}
			if tt.bindWorkDir {
				workDir = filepath.Join(t.TempDir(), "work")
				require.NoError(t, os.MkdirAll(workDir, 0o755))
				require.NoError(t, store.SetBinding(t.Context(), idstore.Binding{
					Identity: "work",
					Host:     "github.com",
					Kind:     idstore.ScopeDirectory,
					Path:     workDir,
				}))
			}

			ios, _, stdout, stderr := iostreams.Test()
			ios.SetStdinTTY(tt.tty)
			ios.SetStdoutTTY(tt.tty)

			pm := &prompter.PrompterMock{}
			if tt.prompterStubs != nil {
				tt.prompterStubs(t, store, pm)
			}

			opts := tt.opts
			opts.IO = ios
			opts.Store = func() *idstore.Store { return store }
			opts.Prompter = pm
			opts.Context = t.Context()

			err := deleteRun(&opts)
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

			if tt.createIdentity {
				gotID, getErr := store.GetIdentity("work")
				if tt.wantDeleted {
					require.ErrorIs(t, getErr, idstore.ErrIdentityNotFound)
					bindings, listErr := store.ListBindings()
					require.NoError(t, listErr)
					assert.Empty(t, bindings)
					_, credErr := os.Stat(store.CredentialPath("github.com"))
					require.ErrorIs(t, credErr, os.ErrNotExist)
					if tt.bindWorkDir {
						globalData, readErr := os.ReadFile(globalGitCfg)
						require.NoError(t, readErr)
						assert.NotContains(t, string(globalData), "auth.gitconfig")
					}
				} else {
					require.NoError(t, getErr)
					if tt.wantAccount != "" {
						assert.Equal(t, tt.wantAccount, gotID.Account)
					}
					if tt.bindWorkDir {
						bindings, listErr := store.BindingsForIdentity("work")
						require.NoError(t, listErr)
						assert.Len(t, bindings, 1)
					}
				}
			}

			// Saved account and credentials must always remain intact.
			assert.Contains(t, cfg.Authentication().UsersForHost("github.com"), "bob")
			cred, tokErr := cfg.Authentication().TokenForUser("github.com", "bob")
			require.NoError(t, tokErr)
			assert.Equal(t, "gho_token_bob", cred.Token)
		})
	}
}

func TestDeleteRunYesReportsLockedDeletedIdentity(t *testing.T) {
	store, _ := newTestStore(t)
	_, err := store.CreateIdentity(t.Context(), idstore.Identity{
		Name:    "work",
		Host:    "github.com",
		Account: "bob",
	})
	require.NoError(t, err)

	// Hold the store lock before starting delete --yes so any pre-lock read
	// would observe bob, while the locked delete observes the replacement alice.
	_, unlock, err := flock.Lock(t.Context(), filepath.Join(store.ConfigDir(), "identities.lock"))
	require.NoError(t, err)
	unlocked := false
	defer func() {
		if !unlocked {
			unlock()
		}
	}()

	ios, _, stdout, stderr := iostreams.Test()
	errCh := make(chan error, 1)
	go func() {
		errCh <- deleteRun(&DeleteOptions{
			IO:        ios,
			Store:     func() *idstore.Store { return store },
			Context:   t.Context(),
			Name:      "work",
			Confirmed: true,
		})
	}()

	// Give a hypothetical pre-lock read time to run while the lock is held.
	time.Sleep(25 * time.Millisecond)

	replacementCfg := "[gh-identity \"enterprise.internal\"]\n\tname = \"work\"\n\taccount = \"alice\"\n"
	require.NoError(t, os.WriteFile(store.IdentityPath("work"), []byte(replacementCfg), 0o600))

	unlock()
	unlocked = true

	require.NoError(t, <-errCh)
	assert.Empty(t, stdout.String())
	assert.Contains(t, stderr.String(), "Deleted identity work")
	assert.Contains(t, stderr.String(), "Saved account alice on enterprise.internal and its credentials were not modified.")
	assert.NotContains(t, stderr.String(), "bob")
}
