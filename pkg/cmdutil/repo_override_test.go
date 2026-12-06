package cmdutil

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/cli/cli/v2/internal/authresolve"
	"github.com/cli/cli/v2/internal/config"
	"github.com/cli/cli/v2/internal/gh"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Test_EnableRepoOverride_authCheckIntegration is an integration test for the
// coupling between repo override and the root auth gate, wired through cobra's
// persistent pre-run hooks. EnableRepoOverride replaces a command's
// PersistentPreRunE, so cobra no longer reaches the root auth gate on its own;
// the override hook re-runs the ancestor hooks itself. That re-run must evaluate
// the command the user actually invoked, the same way cobra hands the target
// command to parent hooks:
// https://github.com/spf13/cobra/blob/v1.10.2/command.go#L984-L986
// This pins that a leaf's DisableAuthCheck is honored under a repo-override
// parent.
func Test_EnableRepoOverride_authCheckIntegration(t *testing.T) {
	tests := []struct {
		name            string
		disableAuthLeaf bool
		wantAuthChecked bool
	}{
		{
			name:            "leaf opts out, honored under repo-override parent",
			disableAuthLeaf: true,
			wantAuthChecked: false,
		},
		{
			name:            "leaf does not opt out, auth still checked",
			disableAuthLeaf: false,
			wantAuthChecked: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var gotAuthChecked, ranLeaf bool

			// Stand in for the real root auth gate: it judges whatever command
			// it is handed, so it must receive the invoked leaf command.
			root := &cobra.Command{Use: "root"}
			root.PersistentPreRunE = func(cmd *cobra.Command, args []string) error {
				gotAuthChecked = IsAuthCheckEnabled(cmd)
				return nil
			}

			parent := &cobra.Command{Use: "parent"}
			EnableRepoOverride(parent, &Factory{})
			root.AddCommand(parent)

			leaf := &cobra.Command{
				Use:  "leaf",
				RunE: func(cmd *cobra.Command, args []string) error { ranLeaf = true; return nil },
			}
			if tt.disableAuthLeaf {
				DisableAuthCheck(leaf)
			}
			parent.AddCommand(leaf)

			root.SetArgs([]string{"parent", "leaf"})
			require.NoError(t, root.Execute())

			require.True(t, ranLeaf, "leaf command should have executed")
			require.Equal(t, tt.wantAuthChecked, gotAuthChecked)
		})
	}
}

type stubDefaultOwnerScopeProvider struct {
	ownerMatches map[string]authresolve.ScopeMatch
}

func (s *stubDefaultOwnerScopeProvider) HasOwnerBindings(host string) bool {
	for k := range s.ownerMatches {
		if strings.HasPrefix(k, strings.ToLower(host)+":") {
			return true
		}
	}
	return false
}

func (s *stubDefaultOwnerScopeProvider) ResolveScope(_ context.Context, _ string) (authresolve.ScopeMatch, bool, error) {
	return authresolve.ScopeMatch{}, false, nil
}

func (s *stubDefaultOwnerScopeProvider) ResolveScopeForOwner(_ context.Context, host, owner string) (authresolve.ScopeMatch, bool, error) {
	m, ok := s.ownerMatches[strings.ToLower(host)+":"+strings.ToLower(owner)]
	return m, ok, nil
}

func (s *stubDefaultOwnerScopeProvider) ExtractRequestOwners(_ *http.Request) ([]string, error) {
	// Simulates an ID-only GraphQL mutation with no owner in the request body.
	return nil, nil
}

func Test_EnableRepoOverride_setsDefaultOwnerForIDOnlyMutation(t *testing.T) {
	for _, tc := range []struct {
		name   string
		envVal string
		args   []string
	}{
		{name: "via -R flag", args: []string{"issue", "create", "-R", "acme/app"}},
		{name: "via GH_REPO env", envVal: "acme/app", args: []string{"issue", "create"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("GH_REPO", tc.envVal)
			cfg, _ := config.NewIsolatedTestConfig(t, "")
			_, err := cfg.Authentication().Login("github.com", "alice", "ALICE_TOK", "https", false)
			require.NoError(t, err)
			_, err = cfg.Authentication().Login("github.com", "bob", "BOB_TOK", "https", false)
			require.NoError(t, err)
			require.NoError(t, cfg.Authentication().SwitchUser("github.com", "alice"))

			resolver := authresolve.New(func() (gh.Config, error) { return cfg, nil })
			resolver.SetScopeProvider(&stubDefaultOwnerScopeProvider{
				ownerMatches: map[string]authresolve.ScopeMatch{
					"github.com:acme": {
						Identity:  "acme-bob",
						Host:      "github.com",
						Account:   "bob",
						Source:    authresolve.SourceOwner,
						ScopePath: "acme",
					},
				},
			})

			root := &cobra.Command{Use: "gh"}
			parent := &cobra.Command{Use: "issue"}
			f := &Factory{AccountResolver: resolver}
			EnableRepoOverride(parent, f)
			root.AddCommand(parent)

			var gotToken string
			leaf := &cobra.Command{
				Use: "create",
				RunE: func(cmd *cobra.Command, args []string) error {
					req, reqErr := http.NewRequest(http.MethodPost, "https://api.github.com/graphql", strings.NewReader(`{"query":"mutation { createIssue(input:{repositoryId:\"R_1\"}) { issue { id } } }"}`))
					if reqErr != nil {
						return reqErr
					}
					cred, resErr := resolver.ResolveRequestToken(cmd.Context(), "github.com", req)
					if resErr != nil {
						return resErr
					}
					gotToken = cred.Token
					return nil
				},
			}
			parent.AddCommand(leaf)

			root.SetArgs(tc.args)
			require.NoError(t, root.Execute())
			assert.Equal(t, "BOB_TOK", gotToken)
		})
	}
}
