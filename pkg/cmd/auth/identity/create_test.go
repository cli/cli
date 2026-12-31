package identity

import (
	"bytes"
	"os"
	"testing"

	"github.com/cli/cli/v2/internal/gh"
	idstore "github.com/cli/cli/v2/internal/identity"
	"github.com/cli/cli/v2/internal/prompter"
	"github.com/cli/cli/v2/pkg/cmdutil"
	"github.com/cli/cli/v2/pkg/iostreams"
	"github.com/google/shlex"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNewCmdCreate(t *testing.T) {
	tests := []struct {
		name           string
		input          string
		tty            bool
		wantName       string
		wantHostname   string
		wantAccount    string
		wantGitName    string
		wantGitEmail   string
		wantSSHHost    string
		expectedErrMsg string
	}{
		{
			name:           "missing name argument",
			input:          "--account bob",
			expectedErrMsg: "cannot create identity: name argument required",
		},
		{
			name:           "too many arguments",
			input:          "work extra --account bob",
			expectedErrMsg: "too many arguments",
		},
		{
			name:           "non-TTY without account fails",
			input:          "work",
			tty:            false,
			expectedErrMsg: "`--account` is required when not running interactively",
		},
		{
			name:           "explicit empty account fails on TTY",
			input:          `work --account ""`,
			tty:            true,
			expectedErrMsg: "`--account` cannot be empty",
		},
		{
			name:           "explicit empty hostname fails",
			input:          `work --account bob --hostname=`,
			tty:            false,
			expectedErrMsg: "`--hostname` cannot be empty",
		},
		{
			name:           "whitespace hostname fails",
			input:          `work --account bob --hostname "   "`,
			tty:            false,
			expectedErrMsg: "`--hostname` cannot be empty",
		},
		{
			name:     "TTY allows omitted account",
			input:    "work",
			tty:      true,
			wantName: "work",
		},
		{
			name:         "non-TTY with account and hostname",
			input:        "corp --hostname enterprise.internal --account octocat",
			tty:          false,
			wantName:     "corp",
			wantHostname: "enterprise.internal",
			wantAccount:  "octocat",
		},
		{
			name:         "short hostname flag",
			input:        "corp -h enterprise.internal --account octocat",
			tty:          false,
			wantName:     "corp",
			wantHostname: "enterprise.internal",
			wantAccount:  "octocat",
		},
		{
			name:         "with optional git-name and git-email",
			input:        `work --account bob --git-name "  Ada Lovelace  " --git-email " ada@corp.example "`,
			tty:          false,
			wantName:     "work",
			wantAccount:  "bob",
			wantGitName:  "Ada Lovelace",
			wantGitEmail: "ada@corp.example",
		},
		{
			name:           "explicit empty git-name fails",
			input:          `work --account bob --git-name=""`,
			tty:            false,
			expectedErrMsg: "`--git-name` cannot be empty",
		},
		{
			name:           "control character in git-email fails",
			input:          "work --account bob --git-email \"ada\t@corp.example\"",
			tty:            false,
			expectedErrMsg: "git email cannot contain control characters",
		},
		{
			name:        "with optional ssh-host",
			input:       `work --account bob --ssh-host github-work`,
			tty:         false,
			wantName:    "work",
			wantAccount: "bob",
			wantSSHHost: "github-work",
		},
		{
			name:           "explicit empty ssh-host fails",
			input:          `work --account bob --ssh-host=""`,
			tty:            false,
			expectedErrMsg: "`--ssh-host` cannot be empty",
		},
		{
			name:           "invalid ssh-host with leading dash fails",
			input:          `work --account bob --ssh-host=-oProxyCommand=evil`,
			tty:            false,
			expectedErrMsg: "must start with an ASCII letter or digit",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ios, _, _, _ := iostreams.Test()
			ios.SetStdinTTY(tt.tty)
			ios.SetStdoutTTY(tt.tty)

			var gotOpts *CreateOptions
			cmd := NewCmdCreate(&cmdutil.Factory{IOStreams: ios}, func(opts *CreateOptions) error {
				gotOpts = opts
				return nil
			})
			// Match production root help behavior so -h binds to --hostname.
			cmd.Flags().BoolP("help", "x", false, "")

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
			assert.Equal(t, tt.wantHostname, gotOpts.Hostname)
			assert.Equal(t, tt.wantAccount, gotOpts.Account)
			assert.Equal(t, tt.wantGitName, gotOpts.GitName)
			assert.Equal(t, tt.wantGitEmail, gotOpts.GitEmail)
			assert.Equal(t, tt.wantSSHHost, gotOpts.SSHHost)
		})
	}
}

func TestCreateRun(t *testing.T) {
	tests := []struct {
		name          string
		opts          CreateOptions
		tty           bool
		accounts      []testAccount
		existing      []idstore.Identity
		prompterStubs func(*prompter.PrompterMock)
		wantIdentity  *idstore.Identity
		wantErrMsg    string
		wantErrIs     error
		wantStderr    []string
	}{
		{
			name: "creates identity on default host and canonicalizes account case",
			opts: CreateOptions{
				Name:    "work",
				Account: "BoB",
			},
			accounts: []testAccount{
				{host: "github.com", user: "alice", active: true},
				{host: "github.com", user: "bob"},
			},
			wantIdentity: &idstore.Identity{
				Name:    "work",
				Host:    "github.com",
				Account: "bob",
			},
			wantStderr: []string{
				"Created identity work for github.com account bob",
				"Config file:",
				"gh auth use work",
			},
		},
		{
			name: "creates identity with optional Git attribution",
			opts: CreateOptions{
				Name:     "work-git",
				Account:  "bob",
				GitName:  "Ada Lovelace",
				GitEmail: "ada@corp.example",
			},
			accounts: []testAccount{
				{host: "github.com", user: "bob", active: true},
			},
			wantIdentity: &idstore.Identity{
				Name:     "work-git",
				Host:     "github.com",
				Account:  "bob",
				GitName:  "Ada Lovelace",
				GitEmail: "ada@corp.example",
			},
			wantStderr: []string{
				"Created identity work-git for github.com account bob",
				"Git name:  Ada Lovelace",
				"Git email: ada@corp.example",
				"Config file:",
				"gh auth use work-git",
			},
		},
		{
			name: "creates identity with ssh-host and prints ssh config reminder and collision warning",
			opts: CreateOptions{
				Name:    "work-ssh",
				Account: "bob",
				SSHHost: "github-work",
			},
			accounts: []testAccount{
				{host: "github.com", user: "alice", active: true},
				{host: "github.com", user: "bob"},
			},
			existing: []idstore.Identity{
				{Name: "other-alice", Host: "github.com", Account: "alice", SSHHost: "github-work"},
			},
			wantIdentity: &idstore.Identity{
				Name:    "work-ssh",
				Host:    "github.com",
				Account: "bob",
				SSHHost: "github-work",
			},
			wantStderr: []string{
				"SSH host:  github-work",
				"~/.ssh/config",
				`already used by identity "other-alice"`,
			},
		},
		{
			name: "accepts expanded identity names and resolves a GitHub hostname alias",
			opts: CreateOptions{
				Name:     "work+ci@corp",
				Hostname: "API.GitHub.Com",
				Account:  "BoB",
			},
			accounts: []testAccount{
				{host: "github.com", user: "bob", active: true},
			},
			wantIdentity: &idstore.Identity{
				Name:    "work+ci@corp",
				Host:    "github.com",
				Account: "bob",
			},
		},
		{
			name: "keeps a separately configured gist account distinct",
			opts: CreateOptions{
				Name:     "snippets",
				Hostname: "Gist.GitHub.Com",
				Account:  "gist-user",
			},
			accounts: []testAccount{
				{host: "github.com", user: "main-user", active: true},
				{host: "gist.github.com", user: "gist-user", active: true},
			},
			wantIdentity: &idstore.Identity{
				Name:    "snippets",
				Host:    "gist.github.com",
				Account: "gist-user",
			},
		},
		{
			name: "creates identity with explicit normalized hostname",
			opts: CreateOptions{
				Name:     "corp",
				Hostname: "Enterprise.Internal",
				Account:  "octocat",
			},
			accounts: []testAccount{
				{host: "enterprise.internal", user: "octocat", active: true},
			},
			wantIdentity: &idstore.Identity{
				Name:    "corp",
				Host:    "enterprise.internal",
				Account: "octocat",
			},
			wantStderr: []string{
				"Created identity corp for enterprise.internal account octocat",
				"Config file:",
				"gh auth use corp",
			},
		},
		{
			name: "merges case-equivalent host keys in hosts.yml",
			opts: CreateOptions{
				Name:     "corp-alice",
				Hostname: "enterprise.internal",
				Account:  "alice",
			},
			accounts: []testAccount{
				{host: "Enterprise.Internal", user: "alice"},
				{host: "enterprise.internal", user: "bob", active: true},
			},
			wantIdentity: &idstore.Identity{
				Name:    "corp-alice",
				Host:    "enterprise.internal",
				Account: "alice",
			},
		},
		{
			name: "defaults hostname to configured enterprise default host",
			opts: CreateOptions{
				Name:    "corp-default",
				Account: "octocat",
			},
			accounts: []testAccount{
				{host: "enterprise.internal", user: "octocat", active: true},
			},
			wantIdentity: &idstore.Identity{
				Name:    "corp-default",
				Host:    "enterprise.internal",
				Account: "octocat",
			},
		},
		{
			name: "prompts interactively for account when omitted on TTY",
			opts: CreateOptions{
				Name: "personal",
			},
			tty: true,
			accounts: []testAccount{
				{host: "github.com", user: "alice", active: true},
				{host: "github.com", user: "bob"},
			},
			prompterStubs: func(pm *prompter.PrompterMock) {
				pm.SelectFunc = func(prompt, def string, opts []string) (int, error) {
					assert.Equal(t, `Which github.com account should identity "personal" use?`, prompt)
					assert.Equal(t, "alice", def)
					assert.Equal(t, []string{"alice", "bob"}, opts)
					return 1, nil
				}
			},
			wantIdentity: &idstore.Identity{
				Name:    "personal",
				Host:    "github.com",
				Account: "bob",
			},
		},
		{
			name: "TTY fails cleanly when not logged in to host",
			opts: CreateOptions{
				Name:     "corp",
				Hostname: "enterprise.internal",
			},
			tty: true,
			accounts: []testAccount{
				{host: "github.com", user: "alice", active: true},
			},
			wantErrMsg: "not logged in to enterprise.internal; run `gh auth login --hostname enterprise.internal` first",
		},
		{
			name: "account not logged in on target host fails",
			opts: CreateOptions{
				Name:    "work",
				Account: "charlie",
			},
			accounts: []testAccount{
				{host: "github.com", user: "alice", active: true},
			},
			wantErrMsg: `account "charlie" is not logged in on github.com; run ` + "`gh auth login --hostname github.com`" + " first",
		},
		{
			name: "duplicate identity case-insensitive fails",
			opts: CreateOptions{
				Name:    "Work",
				Account: "alice",
			},
			accounts: []testAccount{
				{host: "github.com", user: "alice", active: true},
			},
			existing: []idstore.Identity{
				{Name: "work", Host: "github.com", Account: "alice"},
			},
			wantErrIs: idstore.ErrIdentityExists,
		},
		{
			name: "invalid identity name fails",
			opts: CreateOptions{
				Name:    "../evil",
				Account: "alice",
			},
			accounts: []testAccount{
				{host: "github.com", user: "alice", active: true},
			},
			wantErrMsg: "must start with an ASCII letter or digit",
		},
		{
			name: "invalid hostname fails",
			opts: CreateOptions{
				Name:     "work",
				Hostname: "bad/host",
				Account:  "alice",
			},
			accounts: []testAccount{
				{host: "github.com", user: "alice", active: true},
			},
			wantErrMsg: `invalid hostname "bad/host"`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store, globalGitCfg := newTestStore(t)
			for _, id := range tt.existing {
				_, err := store.CreateIdentity(t.Context(), id)
				require.NoError(t, err)
			}

			cfg := newTestConfigWithAccounts(t, tt.accounts...)
			ios, _, stdout, stderr := iostreams.Test()
			ios.SetStdinTTY(tt.tty)
			ios.SetStdoutTTY(tt.tty)

			pm := &prompter.PrompterMock{}
			if tt.prompterStubs != nil {
				tt.prompterStubs(pm)
			}

			opts := tt.opts
			opts.IO = ios
			opts.Config = func() (gh.Config, error) { return cfg, nil }
			opts.Store = store
			opts.Prompter = pm
			opts.Context = t.Context()

			err := createRun(&opts)
			if tt.wantErrIs != nil {
				require.ErrorIs(t, err, tt.wantErrIs)
				assert.Empty(t, stdout.String())
				return
			}
			if tt.wantErrMsg != "" {
				require.ErrorContains(t, err, tt.wantErrMsg)
				assert.Empty(t, stdout.String())
				return
			}
			require.NoError(t, err)
			assert.Empty(t, stdout.String())

			got, err := store.GetIdentity(tt.wantIdentity.Name)
			require.NoError(t, err)
			assert.Equal(t, *tt.wantIdentity, got)

			// Creating an identity must never modify global Git config.
			_, statErr := os.Stat(globalGitCfg)
			require.ErrorIs(t, statErr, os.ErrNotExist)

			for _, substr := range tt.wantStderr {
				assert.Contains(t, stderr.String(), substr)
			}
			if len(tt.wantStderr) > 0 {
				assert.Contains(t, stderr.String(), store.IdentityPath(tt.wantIdentity.Name))
			}
		})
	}
}
