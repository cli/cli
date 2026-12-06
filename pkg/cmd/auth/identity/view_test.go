package identity

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/cli/cli/v2/internal/gh"
	idstore "github.com/cli/cli/v2/internal/identity"
	"github.com/cli/cli/v2/pkg/cmdutil"
	"github.com/cli/cli/v2/pkg/iostreams"
	"github.com/google/shlex"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNewCmdView(t *testing.T) {
	tests := []struct {
		name           string
		input          string
		wantName       string
		wantFields     []string
		expectedErrMsg string
	}{
		{
			name:           "missing name argument",
			input:          "",
			expectedErrMsg: "cannot view identity: name argument required",
		},
		{
			name:           "too many arguments",
			input:          "work extra",
			expectedErrMsg: "too many arguments",
		},
		{
			name:     "plain view",
			input:    "work",
			wantName: "work",
		},
		{
			name:       "json fields",
			input:      "work --json name,host,account,gitName,gitEmail,sshHost,loggedIn,configPath,bindings",
			wantName:   "work",
			wantFields: []string{"name", "host", "account", "gitName", "gitEmail", "sshHost", "loggedIn", "configPath", "bindings"},
		},
		{
			name:           "jq without json fails",
			input:          "work --jq .name",
			expectedErrMsg: "cannot use `--jq` without specifying `--json`",
		},
		{
			name:           "unknown json field fails",
			input:          "work --json bogus",
			expectedErrMsg: `Unknown JSON field: "bogus"`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ios, _, _, _ := iostreams.Test()
			var gotOpts *ViewOptions
			cmd := NewCmdView(&cmdutil.Factory{IOStreams: ios}, func(opts *ViewOptions) error {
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
			if len(tt.wantFields) > 0 {
				require.NotNil(t, gotOpts.Exporter)
				assert.Equal(t, tt.wantFields, gotOpts.Exporter.Fields())
			} else {
				assert.Nil(t, gotOpts.Exporter)
			}
		})
	}
}

func TestViewRun(t *testing.T) {
	tests := []struct {
		name          string
		cliArgs       string
		accounts      []testAccount
		identities    []idstore.Identity
		bindScopes    bool
		wantErrIs     error
		wantStderr    string
		assertOutcome func(t *testing.T, stdout string, store *idstore.Store, dirPath, repoGitDir string)
	}{
		{
			name:    "human view for logged-in identity with no bindings",
			cliArgs: "work",
			accounts: []testAccount{
				{host: "github.com", user: "bob", active: true},
			},
			identities: []idstore.Identity{
				{Name: "work", Host: "github.com", Account: "bob"},
			},
			assertOutcome: func(t *testing.T, stdout string, store *idstore.Store, _, _ string) {
				want := fmt.Sprintf(
					"Name:     work\nHost:     github.com\nAccount:  bob\nStatus:   logged in\nConfig:   %s\nBindings: none\n",
					store.IdentityPath("work"),
				)
				assert.Equal(t, want, stdout)
			},
		},
		{
			name:    "human view displays SSH host when configured",
			cliArgs: "work",
			accounts: []testAccount{
				{host: "github.com", user: "bob", active: true},
			},
			identities: []idstore.Identity{
				{Name: "work", Host: "github.com", Account: "bob", SSHHost: "github-work"},
			},
			assertOutcome: func(t *testing.T, stdout string, _ *idstore.Store, _, _ string) {
				assert.Contains(t, stdout, "SSH host:  github-work\n")
			},
		},
		{
			name:    "human view lists directory and repository bindings",
			cliArgs: "work",
			accounts: []testAccount{
				{host: "github.com", user: "bob", active: true},
			},
			identities: []idstore.Identity{
				{Name: "work", Host: "github.com", Account: "bob"},
			},
			bindScopes: true,
			assertOutcome: func(t *testing.T, stdout string, store *idstore.Store, dirPath, repoGitDir string) {
				canonDir, err := idstore.CanonicalizeScopePath(dirPath)
				require.NoError(t, err)
				canonRepo, err := idstore.CanonicalizeScopePath(repoGitDir)
				require.NoError(t, err)
				want := fmt.Sprintf(
					"Name:     work\nHost:     github.com\nAccount:  bob\nStatus:   logged in\nConfig:   %s\nBindings:\n  directory   %s\n  repository  %s\n",
					store.IdentityPath("work"), canonDir, canonRepo,
				)
				assert.Equal(t, want, stdout)
			},
		},
		{
			name:    "human view treats mixed-case host keys as logged in",
			cliArgs: "corp",
			accounts: []testAccount{
				{host: "Enterprise.Internal", user: "alice"},
				{host: "enterprise.internal", user: "bob", active: true},
			},
			identities: []idstore.Identity{
				{Name: "corp", Host: "enterprise.internal", Account: "alice"},
			},
			assertOutcome: func(t *testing.T, stdout string, store *idstore.Store, _, _ string) {
				assert.Contains(t, stdout, "Status:   logged in\n")
				assert.Contains(t, stdout, "Config:   "+store.IdentityPath("corp")+"\n")
			},
		},
		{
			name:    "human view shows logged out status and warning hint",
			cliArgs: "work",
			identities: []idstore.Identity{
				{Name: "work", Host: "github.com", Account: "bob"},
			},
			wantStderr: "Account bob is not logged in on github.com; run `gh auth login --hostname github.com` to re-authenticate.",
			assertOutcome: func(t *testing.T, stdout string, store *idstore.Store, _, _ string) {
				assert.Contains(t, stdout, "Status:   logged out\n")
				assert.Contains(t, stdout, "Config:   "+store.IdentityPath("work")+"\n")
			},
		},
		{
			name:    "human view shows Git attribution when configured",
			cliArgs: "work",
			accounts: []testAccount{
				{host: "github.com", user: "bob", active: true},
			},
			identities: []idstore.Identity{
				{Name: "work", Host: "github.com", Account: "bob", GitName: "Ada Lovelace", GitEmail: "ada@corp.example"},
			},
			assertOutcome: func(t *testing.T, stdout string, store *idstore.Store, _, _ string) {
				want := fmt.Sprintf(
					"Name:     work\nHost:     github.com\nAccount:  bob\nStatus:   logged in\nGit name:  Ada Lovelace\nGit email: ada@corp.example\nConfig:   %s\nBindings: none\n",
					store.IdentityPath("work"),
				)
				assert.Equal(t, want, stdout)
			},
		},
		{
			name:    "json output exports full identity object",
			cliArgs: "work --json name,host,account,gitName,gitEmail,loggedIn,configPath,bindings",
			accounts: []testAccount{
				{host: "github.com", user: "bob", active: true},
			},
			identities: []idstore.Identity{
				{Name: "work", Host: "github.com", Account: "bob", GitName: "Ada Lovelace", GitEmail: "ada@corp.example"},
			},
			bindScopes: true,
			assertOutcome: func(t *testing.T, stdout string, store *idstore.Store, dirPath, repoGitDir string) {
				var got identityExport
				require.NoError(t, json.Unmarshal([]byte(stdout), &got))
				assert.Equal(t, "work", got.Name)
				assert.Equal(t, "github.com", got.Host)
				assert.Equal(t, "bob", got.Account)
				assert.Equal(t, "Ada Lovelace", got.GitName)
				assert.Equal(t, "ada@corp.example", got.GitEmail)
				assert.True(t, got.LoggedIn)
				assert.Equal(t, store.IdentityPath("work"), got.ConfigPath)
				require.Len(t, got.Bindings, 2)
				canonDir, err := idstore.CanonicalizeScopePath(dirPath)
				require.NoError(t, err)
				canonRepo, err := idstore.CanonicalizeScopePath(repoGitDir)
				require.NoError(t, err)
				assert.Equal(t, identityBindingExport{Kind: "directory", Path: canonDir}, got.Bindings[0])
				assert.Equal(t, identityBindingExport{Kind: "repository", Path: canonRepo}, got.Bindings[1])
			},
		},
		{
			name:    "jq and template work on view",
			cliArgs: `work --json name,account --jq '.account'`,
			accounts: []testAccount{
				{host: "github.com", user: "bob", active: true},
			},
			identities: []idstore.Identity{
				{Name: "work", Host: "github.com", Account: "bob"},
			},
			assertOutcome: func(t *testing.T, stdout string, _ *idstore.Store, _, _ string) {
				assert.Equal(t, "bob\n", stdout)
			},
		},
		{
			name:    "template formats view json",
			cliArgs: `work --json name,host,account --template '{{.name}}:{{.host}}:{{.account}}'`,
			accounts: []testAccount{
				{host: "github.com", user: "bob", active: true},
			},
			identities: []idstore.Identity{
				{Name: "work", Host: "github.com", Account: "bob"},
			},
			assertOutcome: func(t *testing.T, stdout string, _ *idstore.Store, _, _ string) {
				assert.Equal(t, "work:github.com:bob", stdout)
			},
		},
		{
			name:      "missing identity returns ErrIdentityNotFound",
			cliArgs:   "missing",
			wantErrIs: idstore.ErrIdentityNotFound,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store, _ := newTestStore(t)
			for _, id := range tt.identities {
				_, err := store.CreateIdentity(t.Context(), id)
				require.NoError(t, err)
			}
			var dirPath, repoGitDir string
			if tt.bindScopes {
				base := t.TempDir()
				dirPath = filepath.Join(base, "work-dir")
				repoGitDir = filepath.Join(base, "repo", ".git")
				require.NoError(t, os.MkdirAll(dirPath, 0o755))
				require.NoError(t, os.MkdirAll(repoGitDir, 0o755))
				require.NoError(t, store.SetBinding(t.Context(), idstore.Binding{
					Identity: "work",
					Host:     "github.com",
					Kind:     idstore.ScopeDirectory,
					Path:     dirPath,
				}))
				require.NoError(t, store.SetBinding(t.Context(), idstore.Binding{
					Identity: "work",
					Host:     "github.com",
					Kind:     idstore.ScopeRepository,
					Path:     repoGitDir,
				}))
			}

			cfg := newTestConfigWithAccounts(t, tt.accounts...)
			ios, _, stdout, stderr := iostreams.Test()

			cmd := NewCmdView(&cmdutil.Factory{
				IOStreams: ios,
				Config:    func() (gh.Config, error) { return cfg, nil },
			}, func(opts *ViewOptions) error {
				opts.Store = func() *idstore.Store { return store }
				return viewRun(opts)
			})

			argv, err := shlex.Split(tt.cliArgs)
			require.NoError(t, err)
			cmd.SetArgs(argv)
			cmd.SetIn(&bytes.Buffer{})
			cmd.SetOut(&bytes.Buffer{})
			cmd.SetErr(&bytes.Buffer{})

			_, err = cmd.ExecuteC()
			if tt.wantErrIs != nil {
				require.ErrorIs(t, err, tt.wantErrIs)
				assert.Empty(t, stdout.String())
				return
			}
			require.NoError(t, err)
			if tt.wantStderr != "" {
				assert.Contains(t, stderr.String(), tt.wantStderr)
			} else {
				assert.Empty(t, stderr.String())
			}
			if tt.assertOutcome != nil {
				tt.assertOutcome(t, stdout.String(), store, dirPath, repoGitDir)
			}
		})
	}
}
