package identity

import (
	"bytes"
	"encoding/json"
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

func TestNewCmdList(t *testing.T) {
	tests := []struct {
		name           string
		input          string
		wantHostname   string
		wantFields     []string
		expectedErrMsg string
	}{
		{
			name:  "no flags",
			input: "",
		},
		{
			name:         "hostname flag",
			input:        "--hostname enterprise.internal",
			wantHostname: "enterprise.internal",
		},
		{
			name:         "short hostname flag",
			input:        "-h enterprise.internal",
			wantHostname: "enterprise.internal",
		},
		{
			name:           "explicit empty hostname fails",
			input:          "--hostname=",
			expectedErrMsg: "`--hostname` cannot be empty",
		},
		{
			name:           "whitespace hostname fails",
			input:          `--hostname "   "`,
			expectedErrMsg: "`--hostname` cannot be empty",
		},
		{
			name:       "json fields",
			input:      "--json name,host,account,gitName,gitEmail,loggedIn,configPath,bindings",
			wantFields: []string{"name", "host", "account", "gitName", "gitEmail", "loggedIn", "configPath", "bindings"},
		},
		{
			name:           "jq without json fails",
			input:          "--jq '.[].name'",
			expectedErrMsg: "cannot use `--jq` without specifying `--json`",
		},
		{
			name:           "template without json fails",
			input:          "--template '{{range .}}{{.name}}{{end}}'",
			expectedErrMsg: "cannot use `--template` without specifying `--json`",
		},
		{
			name:           "unknown json field fails",
			input:          "--json bogus",
			expectedErrMsg: `Unknown JSON field: "bogus"`,
		},
		{
			name:           "positional argument fails",
			input:          "extra",
			expectedErrMsg: "unknown command",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ios, _, _, _ := iostreams.Test()
			var gotOpts *ListOptions
			cmd := NewCmdList(&cmdutil.Factory{IOStreams: ios}, func(opts *ListOptions) error {
				gotOpts = opts
				return nil
			})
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
			assert.Equal(t, tt.wantHostname, gotOpts.Hostname)
			if len(tt.wantFields) > 0 {
				require.NotNil(t, gotOpts.Exporter)
				assert.Equal(t, tt.wantFields, gotOpts.Exporter.Fields())
			} else {
				assert.Nil(t, gotOpts.Exporter)
			}
		})
	}
}

func TestListRun(t *testing.T) {
	tests := []struct {
		name           string
		tty            bool
		cliArgs        string
		accounts       []testAccount
		identities     []idstore.Identity
		bindWorkDir    bool
		wantErrIs      error
		wantErrMsg     string
		wantStdout     string
		wantJSONAssert func(t *testing.T, raw string, store *idstore.Store, workDir string)
	}{
		{
			name:      "empty store returns friendly no results error",
			tty:       true,
			wantErrIs: cmdutil.NewNoResultsError("no identities configured; run `gh auth identity create <name>` to create one"),
		},
		{
			name:    "empty host filter returns host-specific no results error",
			tty:     true,
			cliArgs: "--hostname enterprise.internal",
			identities: []idstore.Identity{
				{Name: "work", Host: "github.com", Account: "alice"},
			},
			wantErrIs: cmdutil.NewNoResultsError("no identities found for enterprise.internal"),
		},
		{
			name:       "empty store with json outputs empty array",
			cliArgs:    "--json name,host,account",
			wantStdout: "[]\n",
		},
		{
			name: "TTY table renders headers, bindings count, and logged in/out status",
			tty:  true,
			accounts: []testAccount{
				{host: "github.com", user: "alice", active: true},
			},
			identities: []idstore.Identity{
				{Name: "corp", Host: "enterprise.internal", Account: "octocat"},
				{Name: "work", Host: "github.com", Account: "alice"},
			},
			bindWorkDir: true,
			wantStdout: "NAME  HOST                 ACCOUNT  BINDINGS  STATUS\n" +
				"corp  enterprise.internal  octocat  0         logged out\n" +
				"work  github.com           alice    1         logged in\n",
		},
		{
			name: "non-TTY table omits headers and uses tab separation",
			tty:  false,
			accounts: []testAccount{
				{host: "github.com", user: "alice", active: true},
			},
			identities: []idstore.Identity{
				{Name: "corp", Host: "enterprise.internal", Account: "octocat"},
				{Name: "work", Host: "github.com", Account: "alice"},
			},
			bindWorkDir: true,
			wantStdout: "corp\tenterprise.internal\toctocat\t0\tlogged out\n" +
				"work\tgithub.com\talice\t1\tlogged in\n",
		},
		{
			name: "merges case-equivalent host keys when computing logged-in status",
			tty:  false,
			accounts: []testAccount{
				{host: "Enterprise.Internal", user: "alice"},
				{host: "enterprise.internal", user: "bob", active: true},
			},
			identities: []idstore.Identity{
				{Name: "corp-a", Host: "enterprise.internal", Account: "alice"},
				{Name: "corp-b", Host: "enterprise.internal", Account: "bob"},
			},
			wantStdout: "corp-a\tenterprise.internal\talice\t0\tlogged in\n" +
				"corp-b\tenterprise.internal\tbob\t0\tlogged in\n",
		},
		{
			name:    "hostname filter narrows results case-insensitively",
			tty:     false,
			cliArgs: "--hostname Enterprise.Internal",
			accounts: []testAccount{
				{host: "enterprise.internal", user: "octocat", active: true},
			},
			identities: []idstore.Identity{
				{Name: "corp", Host: "enterprise.internal", Account: "octocat"},
				{Name: "work", Host: "github.com", Account: "alice"},
			},
			wantStdout: "corp\tenterprise.internal\toctocat\t0\tlogged in\n",
		},
		{
			name:    "GitHub alias filter selects the canonical host without conflating gist",
			cliArgs: "--hostname API.GitHub.Com",
			accounts: []testAccount{
				{host: "github.com", user: "alice", active: true},
				{host: "gist.github.com", user: "gist-user", active: true},
			},
			identities: []idstore.Identity{
				{Name: "snippets", Host: "gist.github.com", Account: "gist-user"},
				{Name: "work", Host: "github.com", Account: "alice"},
			},
			wantStdout: "work\tgithub.com\talice\t0\tlogged in\n",
		},
		{
			name:    "explicit gist filter uses its separately configured account",
			cliArgs: "--hostname Gist.GitHub.Com",
			accounts: []testAccount{
				{host: "github.com", user: "alice", active: true},
				{host: "gist.github.com", user: "gist-user", active: true},
			},
			identities: []idstore.Identity{
				{Name: "snippets", Host: "gist.github.com", Account: "gist-user"},
				{Name: "work", Host: "github.com", Account: "alice"},
			},
			wantStdout: "snippets\tgist.github.com\tgist-user\t0\tlogged in\n",
		},
		{
			name:    "json output includes all selected fields and bindings",
			cliArgs: "--json name,host,account,gitName,gitEmail,loggedIn,configPath,bindings",
			accounts: []testAccount{
				{host: "github.com", user: "alice", active: true},
			},
			identities: []idstore.Identity{
				{Name: "corp", Host: "enterprise.internal", Account: "octocat"},
				{Name: "work", Host: "github.com", Account: "alice", GitName: "Alice Work", GitEmail: "alice@corp.example"},
			},
			bindWorkDir: true,
			wantJSONAssert: func(t *testing.T, raw string, store *idstore.Store, workDir string) {
				var got []identityExport
				require.NoError(t, json.Unmarshal([]byte(raw), &got))
				require.Len(t, got, 2)

				assert.Equal(t, "corp", got[0].Name)
				assert.Equal(t, "enterprise.internal", got[0].Host)
				assert.Equal(t, "octocat", got[0].Account)
				assert.Empty(t, got[0].GitName)
				assert.Empty(t, got[0].GitEmail)
				assert.False(t, got[0].LoggedIn)
				assert.Equal(t, store.IdentityPath("corp"), got[0].ConfigPath)
				assert.Empty(t, got[0].Bindings)
				assert.NotNil(t, got[0].Bindings)

				assert.Equal(t, "work", got[1].Name)
				assert.Equal(t, "github.com", got[1].Host)
				assert.Equal(t, "alice", got[1].Account)
				assert.Equal(t, "Alice Work", got[1].GitName)
				assert.Equal(t, "alice@corp.example", got[1].GitEmail)
				assert.True(t, got[1].LoggedIn)
				assert.Equal(t, store.IdentityPath("work"), got[1].ConfigPath)
				require.Len(t, got[1].Bindings, 1)
				assert.Equal(t, "directory", got[1].Bindings[0].Kind)
				canonDir, err := idstore.CanonicalizeScopePath(workDir)
				require.NoError(t, err)
				assert.Equal(t, canonDir, got[1].Bindings[0].Path)
			},
		},
		{
			name:    "jq filters json output",
			cliArgs: `--json name,loggedIn --jq '.[] | select(.loggedIn) | .name'`,
			accounts: []testAccount{
				{host: "github.com", user: "alice", active: true},
			},
			identities: []idstore.Identity{
				{Name: "corp", Host: "enterprise.internal", Account: "octocat"},
				{Name: "work", Host: "github.com", Account: "alice"},
			},
			wantStdout: "work\n",
		},
		{
			name:    "template formats json output",
			cliArgs: `--json name,account --template '{{range .}}{{.name}}={{.account}}{{"\n"}}{{end}}'`,
			accounts: []testAccount{
				{host: "github.com", user: "alice", active: true},
			},
			identities: []idstore.Identity{
				{Name: "work", Host: "github.com", Account: "alice"},
			},
			wantStdout: "work=alice\n",
		},
		{
			name:       "invalid hostname returns flag error",
			cliArgs:    "--hostname bad/host",
			wantErrMsg: `invalid hostname "bad/host"`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store, _ := newTestStore(t)
			for _, id := range tt.identities {
				_, err := store.CreateIdentity(t.Context(), id)
				require.NoError(t, err)
			}
			var workDir string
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

			cfg := newTestConfigWithAccounts(t, tt.accounts...)
			ios, _, stdout, stderr := iostreams.Test()
			ios.SetStdoutTTY(tt.tty)

			var parsed *ListOptions
			cmd := NewCmdList(&cmdutil.Factory{
				IOStreams: ios,
				Config:    func() (gh.Config, error) { return cfg, nil },
			}, func(opts *ListOptions) error {
				parsed = opts
				parsed.Store = store
				return listRun(parsed)
			})
			cmd.Flags().BoolP("help", "x", false, "")

			argv, err := shlex.Split(tt.cliArgs)
			require.NoError(t, err)
			cmd.SetArgs(argv)
			cmd.SetIn(&bytes.Buffer{})
			cmd.SetOut(&bytes.Buffer{})
			cmd.SetErr(&bytes.Buffer{})

			_, err = cmd.ExecuteC()
			if tt.wantErrIs != nil {
				require.ErrorIs(t, err, tt.wantErrIs)
				return
			}
			if tt.wantErrMsg != "" {
				require.ErrorContains(t, err, tt.wantErrMsg)
				assert.Empty(t, stdout.String())
				return
			}
			require.NoError(t, err)
			assert.Empty(t, stderr.String())

			if tt.wantJSONAssert != nil {
				tt.wantJSONAssert(t, stdout.String(), store, workDir)
			} else {
				assert.Equal(t, tt.wantStdout, stdout.String())
			}
		})
	}
}
