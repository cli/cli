package identity

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/cli/cli/v2/git"
	idstore "github.com/cli/cli/v2/internal/identity"
	"github.com/cli/cli/v2/pkg/cmdutil"
	"github.com/cli/cli/v2/pkg/iostreams"
	ghssh "github.com/cli/go-gh/v2/pkg/ssh"
	"github.com/google/shlex"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNewCmdEdit(t *testing.T) {
	tests := []struct {
		name                string
		input               string
		wantName            string
		wantGitName         string
		wantGitNameChanged  bool
		wantGitEmail        string
		wantGitEmailChanged bool
		wantClearGit        bool
		wantSSHHost         string
		wantSSHHostChanged  bool
		wantClearSSH        bool
		expectedErrMsg      string
	}{
		{
			name:           "missing name argument",
			input:          `--git-name "Ada Lovelace"`,
			expectedErrMsg: "cannot edit identity: name argument required",
		},
		{
			name:           "too many arguments",
			input:          `work extra --git-name "Ada"`,
			expectedErrMsg: "too many arguments",
		},
		{
			name:           "requires at least one edit flag",
			input:          "work",
			expectedErrMsg: "specify at least one of `--git-name`, `--git-email`, `--clear-git`, `--ssh-host`, or `--clear-ssh`",
		},
		{
			name:           "clear-git mutually exclusive with git-name",
			input:          `work --clear-git --git-name "Ada"`,
			expectedErrMsg: "cannot use `--clear-git` with `--git-name` or `--git-email`",
		},
		{
			name:           "clear-git mutually exclusive with git-email",
			input:          `work --clear-git --git-email ada@corp.example`,
			expectedErrMsg: "cannot use `--clear-git` with `--git-name` or `--git-email`",
		},
		{
			name:           "clear-ssh mutually exclusive with ssh-host",
			input:          `work --clear-ssh --ssh-host github-work`,
			expectedErrMsg: "cannot use `--clear-ssh` with `--ssh-host`",
		},
		{
			name:           "empty ssh-host directs to clear-ssh",
			input:          `work --ssh-host=""`,
			expectedErrMsg: "`--ssh-host` cannot be empty; use `--clear-ssh` to remove the SSH host alias",
		},
		{
			name:           "invalid ssh-host rejected",
			input:          `work --ssh-host "bad host"`,
			expectedErrMsg: "may contain only ASCII letters",
		},
		{
			name:           "empty git-name directs to clear-git",
			input:          `work --git-name=""`,
			expectedErrMsg: "`--git-name` cannot be empty; use `--clear-git` to remove Git attribution",
		},
		{
			name:           "whitespace git-name directs to clear-git",
			input:          `work --git-name "   "`,
			expectedErrMsg: "`--git-name` cannot be empty; use `--clear-git` to remove Git attribution",
		},
		{
			name:           "empty git-email directs to clear-git",
			input:          `work --git-email=""`,
			expectedErrMsg: "`--git-email` cannot be empty; use `--clear-git` to remove Git attribution",
		},
		{
			name:           "control characters in git-name rejected",
			input:          "work --git-name \"Ada\tLovelace\"",
			expectedErrMsg: "git name cannot contain control characters",
		},
		{
			name:           "immutable hostname flag does not exist on edit",
			input:          `work --hostname enterprise.internal --clear-git`,
			expectedErrMsg: "unknown flag: --hostname",
		},
		{
			name:           "immutable account flag does not exist on edit",
			input:          `work --account bob --clear-git`,
			expectedErrMsg: "unknown flag: --account",
		},
		{
			name:                "sets git-name and git-email",
			input:               `work --git-name "  Ada Lovelace  " --git-email " ada@corp.example "`,
			wantName:            "work",
			wantGitName:         "Ada Lovelace",
			wantGitNameChanged:  true,
			wantGitEmail:        "ada@corp.example",
			wantGitEmailChanged: true,
		},
		{
			name:               "sets only git-name",
			input:              `work --git-name "Ada Lovelace"`,
			wantName:           "work",
			wantGitName:        "Ada Lovelace",
			wantGitNameChanged: true,
		},
		{
			name:                "sets only git-email",
			input:               `work --git-email ada@corp.example`,
			wantName:            "work",
			wantGitEmail:        "ada@corp.example",
			wantGitEmailChanged: true,
		},
		{
			name:         "clears git attribution",
			input:        `work --clear-git`,
			wantName:     "work",
			wantClearGit: true,
		},
		{
			name:               "sets ssh-host",
			input:              `work --ssh-host github-work`,
			wantName:           "work",
			wantSSHHost:        "github-work",
			wantSSHHostChanged: true,
		},
		{
			name:         "clears ssh-host",
			input:        `work --clear-ssh`,
			wantName:     "work",
			wantClearSSH: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ios, _, _, _ := iostreams.Test()
			var gotOpts *EditOptions
			cmd := NewCmdEdit(&cmdutil.Factory{IOStreams: ios}, func(opts *EditOptions) error {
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
			assert.Equal(t, tt.wantGitName, gotOpts.GitName)
			assert.Equal(t, tt.wantGitNameChanged, gotOpts.GitNameChanged)
			assert.Equal(t, tt.wantGitEmail, gotOpts.GitEmail)
			assert.Equal(t, tt.wantGitEmailChanged, gotOpts.GitEmailChanged)
			assert.Equal(t, tt.wantClearGit, gotOpts.ClearGit)
			assert.Equal(t, tt.wantSSHHost, gotOpts.SSHHost)
			assert.Equal(t, tt.wantSSHHostChanged, gotOpts.SSHHostChanged)
			assert.Equal(t, tt.wantClearSSH, gotOpts.ClearSSH)
		})
	}
}

func TestEditRun(t *testing.T) {
	tests := []struct {
		name         string
		existing     *idstore.Identity
		bindWorkDir  bool
		extraSetup   func(t *testing.T, store *idstore.Store, workDir string)
		opts         EditOptions
		wantIdentity *idstore.Identity
		wantErrIs    error
		wantErrMsg   string
		wantStderr   []string
		wantUserSec  bool
	}{
		{
			name: "sets git name and email on unbound identity",
			existing: &idstore.Identity{
				Name:    "work",
				Host:    "github.com",
				Account: "bob",
			},
			opts: EditOptions{
				Name:            "work",
				GitName:         "Ada Lovelace",
				GitNameChanged:  true,
				GitEmail:        "ada@corp.example",
				GitEmailChanged: true,
			},
			wantIdentity: &idstore.Identity{
				Name:     "work",
				Host:     "github.com",
				Account:  "bob",
				GitName:  "Ada Lovelace",
				GitEmail: "ada@corp.example",
			},
			wantUserSec: true,
			wantStderr: []string{
				"Updated identity work",
				"Git name:  Ada Lovelace",
				"Git email: ada@corp.example",
				"No active bindings yet. Run gh auth use work to bind a repository or directory.",
			},
		},
		{
			name: "round trips quoted Git attribution through the managed config codec",
			existing: &idstore.Identity{
				Name:    "work",
				Host:    "github.com",
				Account: "bob",
			},
			bindWorkDir: true,
			opts: EditOptions{
				Name:            "work",
				GitName:         `Ada "Countess" \ Lovelace #1 ; team`,
				GitNameChanged:  true,
				GitEmail:        `"ada\ci"@corp.example`,
				GitEmailChanged: true,
			},
			wantIdentity: &idstore.Identity{
				Name:     "work",
				Host:     "github.com",
				Account:  "bob",
				GitName:  `Ada "Countess" \ Lovelace #1 ; team`,
				GitEmail: `"ada\ci"@corp.example`,
			},
			wantUserSec: true,
		},
		{
			name: "updates only git email while preserving existing git name and reports bound scope count",
			existing: &idstore.Identity{
				Name:     "work",
				Host:     "github.com",
				Account:  "bob",
				GitName:  "Ada Lovelace",
				GitEmail: "old@corp.example",
			},
			bindWorkDir: true,
			opts: EditOptions{
				Name:            "work",
				GitEmail:        "new@corp.example",
				GitEmailChanged: true,
			},
			wantIdentity: &idstore.Identity{
				Name:     "work",
				Host:     "github.com",
				Account:  "bob",
				GitName:  "Ada Lovelace",
				GitEmail: "new@corp.example",
			},
			wantUserSec: true,
			wantStderr: []string{
				"Updated identity work",
				"Git name:  Ada Lovelace",
				"Git email: new@corp.example",
				"Applies to 1 bound scope.",
			},
		},
		{
			name: "clear-git removes user section completely without touching host or account",
			existing: &idstore.Identity{
				Name:     "work",
				Host:     "github.com",
				Account:  "bob",
				GitName:  "Ada Lovelace",
				GitEmail: "ada@corp.example",
			},
			bindWorkDir: true,
			opts: EditOptions{
				Name:     "work",
				ClearGit: true,
			},
			wantIdentity: &idstore.Identity{
				Name:    "work",
				Host:    "github.com",
				Account: "bob",
			},
			wantUserSec: false,
			wantStderr: []string{
				"Cleared Git attribution on identity work",
				"Applies to 1 bound scope.",
			},
		},
		{
			name: "sets and clears ssh-host on bound identity updating credentials/ssh/config.gitconfig",
			existing: &idstore.Identity{
				Name:    "work",
				Host:    "github.com",
				Account: "bob",
			},
			bindWorkDir: true,
			opts: EditOptions{
				Name:           "work",
				SSHHost:        "github-work",
				SSHHostChanged: true,
			},
			wantIdentity: &idstore.Identity{
				Name:    "work",
				Host:    "github.com",
				Account: "bob",
				SSHHost: "github-work",
			},
			wantStderr: []string{
				"Updated identity work",
				"SSH host:  github-work",
				"~/.ssh/config",
				"Applies to 1 bound scope.",
			},
		},
		{
			name: "edit --ssh-host refuses when bound scope has blocking SSH config override",
			existing: &idstore.Identity{
				Name:    "work",
				Host:    "github.com",
				Account: "bob",
			},
			bindWorkDir: true,
			opts: EditOptions{
				Name:           "work",
				SSHHost:        "github-work",
				SSHHostChanged: true,
				EnvLookup: func(k string) (string, bool) {
					if k == "GIT_SSH_COMMAND" {
						return "ssh -i /secret/env-key", true
					}
					return "", false
				},
			},
			wantErrIs: cmdutil.SilentError,
			wantIdentity: &idstore.Identity{
				Name:    "work",
				Host:    "github.com",
				Account: "bob",
			},
			wantStderr: []string{
				"conflicting Git SSH settings take precedence in bound scopes",
				"GIT_SSH_COMMAND",
				"No configuration was modified.",
			},
		},
		{
			name: "clear-ssh removes sshHost and prunes credentials/ssh/config.gitconfig",
			existing: &idstore.Identity{
				Name:    "work",
				Host:    "github.com",
				Account: "bob",
				SSHHost: "github-work",
			},
			bindWorkDir: true,
			opts: EditOptions{
				Name:     "work",
				ClearSSH: true,
			},
			wantIdentity: &idstore.Identity{
				Name:    "work",
				Host:    "github.com",
				Account: "bob",
			},
			wantStderr: []string{
				"Cleared SSH host alias on identity work",
				"Applies to 1 bound scope.",
			},
		},
		{
			name: "missing identity returns ErrIdentityNotFound",
			opts: EditOptions{
				Name:     "missing",
				ClearGit: true,
			},
			wantErrIs: idstore.ErrIdentityNotFound,
		},
		{
			name: "invalid identity name returns flag error",
			opts: EditOptions{
				Name:     "../bad",
				ClearGit: true,
			},
			wantErrMsg: "must start with an ASCII letter or digit",
		},
		{
			name: "direct editRun call with control characters fails",
			existing: &idstore.Identity{
				Name:    "work",
				Host:    "github.com",
				Account: "bob",
			},
			opts: EditOptions{
				Name:           "work",
				GitName:        "Bad\nName",
				GitNameChanged: true,
			},
			wantErrMsg: "git name cannot contain control characters",
		},
		{
			name: "warns when adding attribution to directory binding with unattributed nested repo",
			existing: &idstore.Identity{
				Name:    "work",
				Host:    "github.com",
				Account: "bob",
			},
			bindWorkDir: true,
			extraSetup: func(t *testing.T, store *idstore.Store, workDir string) {
				childGit := filepath.Join(workDir, "child-repo", ".git")
				require.NoError(t, os.MkdirAll(childGit, 0o755))
				_, err := store.CreateIdentity(t.Context(), idstore.Identity{
					Name:    "child",
					Host:    "github.com",
					Account: "alice",
				})
				require.NoError(t, err)
				require.NoError(t, store.SetBinding(t.Context(), idstore.Binding{
					Identity: "child",
					Host:     "github.com",
					Kind:     idstore.ScopeRepository,
					Path:     childGit,
				}))
			},
			opts: EditOptions{
				Name:           "work",
				GitName:        "Corp Author",
				GitNameChanged: true,
			},
			wantIdentity: &idstore.Identity{
				Name:    "work",
				Host:    "github.com",
				Account: "bob",
				GitName: "Corp Author",
			},
			wantUserSec: true,
			wantStderr: []string{
				"Updated identity work",
				`Nested Git attribution: descendant repository`,
				`will inherit "Corp Author" from "work"`,
			},
		},
		{
			name: "rejects cross-host attribution conflict on same scope without writing disk",
			existing: &idstore.Identity{
				Name:    "work",
				Host:    "github.com",
				Account: "bob",
			},
			bindWorkDir: true,
			extraSetup: func(t *testing.T, store *idstore.Store, workDir string) {
				_, err := store.CreateIdentity(t.Context(), idstore.Identity{
					Name:     "corp",
					Host:     "enterprise.internal",
					Account:  "bob-corp",
					GitEmail: "bob@corp.example",
				})
				require.NoError(t, err)
				require.NoError(t, store.SetBinding(t.Context(), idstore.Binding{
					Identity: "corp",
					Host:     "enterprise.internal",
					Kind:     idstore.ScopeDirectory,
					Path:     workDir,
				}))
			},
			opts: EditOptions{
				Name:            "work",
				GitEmail:        "bob@personal.example",
				GitEmailChanged: true,
			},
			wantErrMsg: "conflicting Git user.email",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store, globalGitCfg := newTestStore(t)
			if tt.existing != nil {
				_, err := store.CreateIdentity(t.Context(), *tt.existing)
				require.NoError(t, err)
			}
			var workDir string
			if tt.bindWorkDir {
				workDir = filepath.Join(t.TempDir(), "work")
				require.NoError(t, os.MkdirAll(workDir, 0o755))
				require.NoError(t, store.SetBinding(t.Context(), idstore.Binding{
					Identity: tt.existing.Name,
					Host:     tt.existing.Host,
					Kind:     idstore.ScopeDirectory,
					Path:     workDir,
				}))
			}
			if tt.extraSetup != nil {
				tt.extraSetup(t, store, workDir)
			}

			var globalBefore []byte
			if tt.bindWorkDir {
				var err error
				globalBefore, err = os.ReadFile(globalGitCfg)
				require.NoError(t, err)
			}

			ios, _, stdout, stderr := iostreams.Test()
			opts := tt.opts
			opts.IO = ios
			opts.Store = store
			if opts.GitClient == nil {
				opts.GitClient = &git.Client{}
			}
			if opts.DetectSSHRemotes == nil {
				opts.DetectSSHRemotes = func(ctx context.Context, gc *git.Client, dir, host string) ([]idstore.SSHRemote, error) {
					return idstore.DetectSSHRemotes(ctx, gc, dir, host, ghssh.NewTranslator())
				}
			}
			if opts.InspectSSH == nil {
				opts.InspectSSH = idstore.InspectSSHConfig
			}
			if opts.EnvLookup == nil {
				opts.EnvLookup = os.LookupEnv
			}
			opts.Context = t.Context()

			err := editRun(&opts)
			assert.Empty(t, stdout.String())

			if tt.wantErrIs != nil {
				require.ErrorIs(t, err, tt.wantErrIs)
				return
			}
			if tt.wantErrMsg != "" {
				require.ErrorContains(t, err, tt.wantErrMsg)
				return
			}
			require.NoError(t, err)

			for _, substr := range tt.wantStderr {
				assert.Contains(t, stderr.String(), substr)
			}

			got, err := store.GetIdentity(tt.wantIdentity.Name)
			require.NoError(t, err)
			assert.Equal(t, *tt.wantIdentity, got)

			raw, err := os.ReadFile(store.IdentityPath(tt.wantIdentity.Name))
			require.NoError(t, err)
			if tt.wantUserSec {
				assert.Contains(t, string(raw), "[user]\n")
			} else {
				assert.NotContains(t, string(raw), "[user]")
			}

			if tt.bindWorkDir {
				globalAfter, err := os.ReadFile(globalGitCfg)
				require.NoError(t, err)
				assert.Equal(t, globalBefore, globalAfter)
			} else {
				_, statErr := os.Stat(globalGitCfg)
				require.ErrorIs(t, statErr, os.ErrNotExist)
			}
		})
	}
}
