package authresolve

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/cli/cli/v2/api"
	"github.com/cli/cli/v2/internal/config"
	"github.com/cli/cli/v2/internal/gh"
	ghmock "github.com/cli/cli/v2/internal/gh/mock"
	pkgauth "github.com/cli/cli/v2/pkg/auth"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeAuthProvider struct {
	envTokens      map[string]gh.Credential
	activeUsers    map[string]string
	activeTokens   map[string]gh.Credential
	users          map[string][]string
	userTokens     map[string]map[string]gh.Credential
	userStatus     map[string]map[string]gh.RefreshStatus
	userErr        map[string]map[string]error
	activeStatus   map[string]gh.RefreshStatus
	apiHostToHost  map[string]string
	refreshCalls   int
	tokenReadCalls int
}

func (f *fakeAuthProvider) EnvToken(hostname string) (gh.Credential, bool) {
	c, ok := f.envTokens[hostname]
	return c, ok
}

func (f *fakeAuthProvider) ActiveToken(hostname string) gh.Credential {
	f.tokenReadCalls++
	if c, ok := f.activeTokens[hostname]; ok {
		return c
	}
	if u := f.activeUsers[hostname]; u != "" {
		if c, ok := f.userTokens[hostname][u]; ok {
			return c
		}
	}
	return gh.Credential{Source: gh.TokenSourceDefault}
}

func (f *fakeAuthProvider) ActiveTokenWithRefresh(hostname string) (gh.Credential, gh.RefreshStatus, error) {
	f.refreshCalls++
	status := gh.RefreshStatusInapplicable
	if s, ok := f.activeStatus[hostname]; ok {
		status = s
	}
	return f.ActiveToken(hostname), status, nil
}

func (f *fakeAuthProvider) ActiveUser(hostname string) (string, error) {
	if u, ok := f.activeUsers[hostname]; ok {
		return u, nil
	}
	return "", errors.New("no active user")
}

func (f *fakeAuthProvider) UsersForHost(hostname string) []string {
	return f.users[hostname]
}

func (f *fakeAuthProvider) TokenForUser(hostname, username string) (gh.Credential, error) {
	f.tokenReadCalls++
	if m, ok := f.userTokens[hostname]; ok {
		if c, ok := m[username]; ok {
			return c, nil
		}
	}
	return gh.Credential{Source: gh.TokenSourceDefault}, errors.New("no token found")
}

func (f *fakeAuthProvider) TokenForUserWithRefresh(hostname, username string) (gh.Credential, gh.RefreshStatus, error) {
	f.refreshCalls++
	cred, err := f.TokenForUser(hostname, username)
	status := gh.RefreshStatusInapplicable
	if m, ok := f.userStatus[hostname]; ok {
		if s, ok := m[username]; ok {
			status = s
		}
	}
	if m, ok := f.userErr[hostname]; ok {
		if e, ok := m[username]; ok {
			err = e
		}
	}
	return cred, status, err
}

func (f *fakeAuthProvider) HostForAPIHost(apiHost string) (string, bool) {
	h, ok := f.apiHostToHost[apiHost]
	return h, ok
}

func (f *fakeAuthProvider) Hosts() []string {
	hosts := make([]string, 0, len(f.users))
	for h := range f.users {
		hosts = append(hosts, h)
	}
	return hosts
}

type stubScopeProvider struct {
	matches map[string]ScopeMatch
	err     error
}

func (s *stubScopeProvider) ResolveScope(_ context.Context, host string) (ScopeMatch, bool, error) {
	if s.err != nil {
		return ScopeMatch{}, false, s.err
	}
	m, ok := s.matches[host]
	return m, ok, nil
}

func (s *stubScopeProvider) ResolvePathScope(ctx context.Context, host string) (ScopeMatch, bool, error) {
	return s.ResolveScope(ctx, host)
}

func (s *stubScopeProvider) HasOwnerBindings(string) bool { return false }

func (s *stubScopeProvider) ResolveScopeForOwner(ctx context.Context, host, _ string) (ScopeMatch, bool, error) {
	return s.ResolveScope(ctx, host)
}

func TestResolverPrecedence(t *testing.T) {
	tests := []struct {
		name            string
		auth            *fakeAuthProvider
		selection       Selection
		scope           *stubScopeProvider
		host            string
		readOnly        bool
		wantHost        string
		wantAccount     string
		wantSource      Source
		wantIdentity    string
		wantToken       string
		wantWarnings    []string
		wantErrAs       any
		wantErrSub      string
		wantMustAbort   bool
		wantNonFatalErr string
	}{
		{
			name: "falls back to saved active account",
			auth: &fakeAuthProvider{
				activeUsers: map[string]string{"github.com": "alice"},
				users:       map[string][]string{"github.com": {"alice", "bob"}},
				userTokens: map[string]map[string]gh.Credential{
					"github.com": {
						"alice": {Token: "tok-alice", Source: gh.TokenSourceKeyring},
						"bob":   {Token: "tok-bob", Source: gh.TokenSourceKeyring},
					},
				},
			},
			host:        "github.com",
			wantHost:    "github.com",
			wantAccount: "alice",
			wantSource:  SourceActive,
			wantToken:   "tok-alice",
		},
		{
			name: "flag selection overrides saved active account and scope binding case-insensitively",
			auth: &fakeAuthProvider{
				activeUsers: map[string]string{"github.com": "alice"},
				users:       map[string][]string{"github.com": {"alice", "BobWork"}},
				userTokens: map[string]map[string]gh.Credential{
					"github.com": {
						"alice":   {Token: "tok-alice", Source: gh.TokenSourceKeyring},
						"BobWork": {Token: "tok-bob", Source: gh.TokenSourceKeyring},
					},
				},
			},
			selection: Selection{Account: "bobwork", Source: SourceFlag},
			scope: &stubScopeProvider{
				matches: map[string]ScopeMatch{
					"github.com": {Identity: "personal", Host: "github.com", Account: "alice", Source: SourceBindingRepository},
				},
			},
			host:        "github.com",
			wantHost:    "github.com",
			wantAccount: "BobWork",
			wantSource:  SourceFlag,
			wantToken:   "tok-bob",
		},
		{
			name: "env token beats flag selection and records warning",
			auth: &fakeAuthProvider{
				envTokens:   map[string]gh.Credential{"github.com": {Token: "tok-env", Source: "GH_TOKEN"}},
				activeUsers: map[string]string{"github.com": "alice"},
				users:       map[string][]string{"github.com": {"alice", "bob"}},
				userTokens: map[string]map[string]gh.Credential{
					"github.com": {
						"alice": {Token: "tok-alice", Source: gh.TokenSourceKeyring},
						"bob":   {Token: "tok-bob", Source: gh.TokenSourceKeyring},
					},
				},
			},
			selection:    Selection{Account: "bob", Source: SourceFlag},
			host:         "github.com",
			wantHost:     "github.com",
			wantAccount:  "",
			wantSource:   SourceEnvToken,
			wantToken:    "tok-env",
			wantWarnings: []string{`ignoring --account "bob" for github.com because GH_TOKEN is set`},
		},
		{
			name: "env token for github.com does not block GHES account override",
			auth: &fakeAuthProvider{
				envTokens:   map[string]gh.Credential{"github.com": {Token: "tok-env", Source: "GH_TOKEN"}},
				activeUsers: map[string]string{"ghe.internal": "alice-ghe"},
				users:       map[string][]string{"ghe.internal": {"alice-ghe", "bob-ghe"}},
				userTokens: map[string]map[string]gh.Credential{
					"ghe.internal": {
						"alice-ghe": {Token: "tok-alice-ghe", Source: gh.TokenSourceKeyring},
						"bob-ghe":   {Token: "tok-bob-ghe", Source: gh.TokenSourceKeyring},
					},
				},
			},
			selection:   Selection{Account: "bob-ghe", Source: SourceEnvAccount},
			host:        "ghe.internal",
			wantHost:    "ghe.internal",
			wantAccount: "bob-ghe",
			wantSource:  SourceEnvAccount,
			wantToken:   "tok-bob-ghe",
		},
		{
			name: "unknown selected account fails closed with AccountNotFoundError",
			auth: &fakeAuthProvider{
				activeUsers: map[string]string{"github.com": "alice"},
				users:       map[string][]string{"github.com": {"alice"}},
				userTokens: map[string]map[string]gh.Credential{
					"github.com": {"alice": {Token: "tok-alice", Source: gh.TokenSourceKeyring}},
				},
			},
			selection:     Selection{Account: "ghost", Source: SourceFlag},
			host:          "github.com",
			wantErrAs:     new(*AccountNotFoundError),
			wantMustAbort: true,
		},
		{
			name: "persistent scope binding overrides saved active account",
			auth: &fakeAuthProvider{
				activeUsers: map[string]string{"github.com": "alice"},
				users:       map[string][]string{"github.com": {"alice", "bob"}},
				userTokens: map[string]map[string]gh.Credential{
					"github.com": {
						"alice": {Token: "tok-alice", Source: gh.TokenSourceKeyring},
						"bob":   {Token: "tok-bob", Source: gh.TokenSourceKeyring},
					},
				},
			},
			scope: &stubScopeProvider{
				matches: map[string]ScopeMatch{
					"github.com": {Identity: "work", Host: "github.com", Account: "bob", Source: SourceBindingDirectory, ScopePath: "/work"},
				},
			},
			host:         "github.com",
			wantHost:     "github.com",
			wantAccount:  "bob",
			wantSource:   SourceBindingDirectory,
			wantIdentity: "work",
			wantToken:    "tok-bob",
		},
		{
			name: "persistent scope binding referencing logged-out account fails closed",
			auth: &fakeAuthProvider{
				activeUsers: map[string]string{"github.com": "alice"},
				users:       map[string][]string{"github.com": {"alice"}},
				userTokens: map[string]map[string]gh.Credential{
					"github.com": {"alice": {Token: "tok-alice", Source: gh.TokenSourceKeyring}},
				},
			},
			scope: &stubScopeProvider{
				matches: map[string]ScopeMatch{
					"github.com": {Identity: "work", Host: "github.com", Account: "bob", Source: SourceBindingRepository, ScopePath: "/work/repo/.git"},
				},
			},
			host:          "github.com",
			wantErrAs:     new(*BoundAccountMissingError),
			wantMustAbort: true,
		},
		{
			name: "api_host resolves through canonical host when api_host has no direct config",
			auth: &fakeAuthProvider{
				activeUsers:   map[string]string{"github.com": "alice"},
				users:         map[string][]string{"github.com": {"alice", "bob"}},
				apiHostToHost: map[string]string{"gateway.internal": "github.com"},
				userTokens: map[string]map[string]gh.Credential{
					"github.com": {
						"alice": {Token: "tok-alice", Source: gh.TokenSourceKeyring},
						"bob":   {Token: "tok-bob", Source: gh.TokenSourceKeyring},
					},
				},
			},
			selection:   Selection{Account: "bob", Source: SourceFlag},
			host:        "gateway.internal",
			wantHost:    "github.com",
			wantAccount: "bob",
			wantSource:  SourceFlag,
			wantToken:   "tok-bob",
		},
		{
			name: "exact host credentials are preserved over api_host mapping",
			auth: &fakeAuthProvider{
				activeUsers:   map[string]string{"github.com": "alice"},
				activeTokens:  map[string]gh.Credential{"gateway.internal": {Token: "own-tok", Source: gh.TokenSourceOAuthToken}},
				users:         map[string][]string{"github.com": {"alice"}},
				apiHostToHost: map[string]string{"gateway.internal": "github.com"},
				userTokens: map[string]map[string]gh.Credential{
					"github.com": {"alice": {Token: "tok-alice", Source: gh.TokenSourceKeyring}},
				},
			},
			host:       "gateway.internal",
			wantHost:   "gateway.internal",
			wantSource: SourceActive,
			wantToken:  "own-tok",
		},
		{
			name: "scope match for another host is ignored",
			auth: &fakeAuthProvider{
				activeUsers: map[string]string{"ghe.internal": "alice-ghe"},
				users:       map[string][]string{"ghe.internal": {"alice-ghe"}},
				userTokens: map[string]map[string]gh.Credential{
					"ghe.internal": {"alice-ghe": {Token: "tok-ghe", Source: gh.TokenSourceKeyring}},
				},
			},
			scope: &stubScopeProvider{
				matches: map[string]ScopeMatch{
					"ghe.internal": {Identity: "work", Host: "github.com", Account: "bob", Source: SourceBindingRepository},
				},
			},
			host:        "ghe.internal",
			wantHost:    "ghe.internal",
			wantAccount: "alice-ghe",
			wantSource:  SourceActive,
			wantToken:   "tok-ghe",
		},
		{
			name: "transient refresh error retains usable token alongside non-fatal error for bound account",
			auth: &fakeAuthProvider{
				activeUsers: map[string]string{"github.com": "alice"},
				users:       map[string][]string{"github.com": {"alice", "bob"}},
				userTokens: map[string]map[string]gh.Credential{
					"github.com": {
						"alice": {Token: "tok-alice", Source: gh.TokenSourceKeyring},
						"bob":   {Token: "tok-bob-stale", Source: gh.TokenSourceKeyring, RefreshToken: "rtok"},
					},
				},
				userStatus: map[string]map[string]gh.RefreshStatus{
					"github.com": {"bob": gh.RefreshStatusFailed},
				},
				userErr: map[string]map[string]error{
					"github.com": {"bob": errors.New("temporary network error")},
				},
			},
			scope: &stubScopeProvider{
				matches: map[string]ScopeMatch{
					"github.com": {Identity: "work", Host: "github.com", Account: "bob", Source: SourceBindingRepository},
				},
			},
			host:            "github.com",
			wantHost:        "github.com",
			wantAccount:     "bob",
			wantSource:      SourceBindingRepository,
			wantIdentity:    "work",
			wantToken:       "tok-bob-stale",
			wantNonFatalErr: "temporary network error",
		},
		{
			name: "expired refresh token fails closed for selected account",
			auth: &fakeAuthProvider{
				activeUsers: map[string]string{"github.com": "alice"},
				users:       map[string][]string{"github.com": {"alice", "bob"}},
				userTokens: map[string]map[string]gh.Credential{
					"github.com": {
						"alice": {Token: "tok-alice", Source: gh.TokenSourceKeyring},
						"bob":   {Token: "", Source: gh.TokenSourceKeyring},
					},
				},
				userStatus: map[string]map[string]gh.RefreshStatus{
					"github.com": {"bob": gh.RefreshStatusExpired},
				},
				userErr: map[string]map[string]error{
					"github.com": {"bob": gh.ErrRefreshTokenInvalid},
				},
			},
			selection:     Selection{Account: "bob", Source: SourceFlag},
			host:          "github.com",
			wantErrAs:     new(*ExpiredTokenError),
			wantMustAbort: true,
		},
		{
			name: "read-only resolution never calls refresh",
			auth: &fakeAuthProvider{
				activeUsers: map[string]string{"github.com": "alice"},
				users:       map[string][]string{"github.com": {"alice", "bob"}},
				userTokens: map[string]map[string]gh.Credential{
					"github.com": {
						"alice": {Token: "tok-alice", Source: gh.TokenSourceKeyring},
						"bob":   {Token: "tok-bob", Source: gh.TokenSourceKeyring},
					},
				},
			},
			selection:   Selection{Account: "bob", Source: SourceFlag},
			host:        "github.com",
			readOnly:    true,
			wantHost:    "github.com",
			wantAccount: "bob",
			wantSource:  SourceFlag,
			wantToken:   "tok-bob",
		},
		{
			name: "unknown external host returns empty active credential instead of failing when override is set",
			auth: &fakeAuthProvider{
				activeUsers: map[string]string{"github.com": "alice"},
				users:       map[string][]string{"github.com": {"alice", "bob"}},
				userTokens: map[string]map[string]gh.Credential{
					"github.com": {
						"alice": {Token: "tok-alice", Source: gh.TokenSourceKeyring},
						"bob":   {Token: "tok-bob", Source: gh.TokenSourceKeyring},
					},
				},
			},
			selection:  Selection{Account: "bob", Source: SourceFlag},
			host:       "gist.githubusercontent.com",
			wantHost:   "gist.githubusercontent.com",
			wantSource: SourceActive,
			wantToken:  "",
		},
		{
			name: "gateway with no active token maps to owning host instead of gateway account",
			auth: &fakeAuthProvider{
				activeUsers:   map[string]string{"gateway.internal": "broken", "github.com": "alice"},
				users:         map[string][]string{"gateway.internal": {"broken", "bob"}, "github.com": {"alice", "bob"}},
				apiHostToHost: map[string]string{"gateway.internal": "github.com"},
				userTokens: map[string]map[string]gh.Credential{
					"gateway.internal": {"bob": {Token: "tok-gw-bob", Source: gh.TokenSourceKeyring}},
					"github.com": {
						"alice": {Token: "tok-alice", Source: gh.TokenSourceKeyring},
						"bob":   {Token: "tok-gh-bob", Source: gh.TokenSourceKeyring},
					},
				},
			},
			selection:   Selection{Account: "bob", Source: SourceFlag},
			host:        "gateway.internal",
			wantHost:    "github.com",
			wantAccount: "bob",
			wantSource:  SourceFlag,
			wantToken:   "tok-gh-bob",
		},
		{
			name: "blank stored token for selected account fails closed with ErrMustAbort",
			auth: &fakeAuthProvider{
				activeUsers: map[string]string{"github.com": "alice"},
				users:       map[string][]string{"github.com": {"alice", "bob"}},
				userTokens: map[string]map[string]gh.Credential{
					"github.com": {
						"alice": {Token: "tok-alice", Source: gh.TokenSourceKeyring},
						"bob":   {Token: "", Source: gh.TokenSourceOAuthToken},
					},
				},
			},
			selection:     Selection{Account: "bob", Source: SourceFlag},
			host:          "github.com",
			wantErrSub:    "no usable token found",
			wantMustAbort: true,
		},
		{
			name: "scope provider error fails closed with ErrMustAbort",
			auth: &fakeAuthProvider{
				activeUsers: map[string]string{"github.com": "alice"},
				users:       map[string][]string{"github.com": {"alice"}},
				userTokens: map[string]map[string]gh.Credential{
					"github.com": {"alice": {Token: "tok-alice", Source: gh.TokenSourceKeyring}},
				},
			},
			scope:         &stubScopeProvider{err: errors.New("scope store unavailable")},
			host:          "github.com",
			wantErrSub:    "scope store unavailable",
			wantMustAbort: true,
		},
		{
			name: "host-qualified scope binding fails closed when sole host account is logged out",
			auth: &fakeAuthProvider{},
			scope: &stubScopeProvider{
				matches: map[string]ScopeMatch{
					"github.com": {
						Identity:  "work",
						Host:      "github.com",
						Account:   "bob",
						Source:    SourceBindingRepository,
						ScopePath: "/work/repo/.git",
					},
				},
			},
			host:          "github.com",
			wantErrAs:     new(*BoundAccountMissingError),
			wantMustAbort: true,
		},
		{
			name:          "zero saved hosts rejects selected account on built-in github.com",
			auth:          &fakeAuthProvider{},
			selection:     Selection{Account: "alice", Source: SourceFlag},
			host:          "github.com",
			wantErrAs:     new(*AccountNotFoundError),
			wantMustAbort: true,
		},
		{
			name:          "zero saved hosts rejects selected account on tenancy ghe.com host",
			auth:          &fakeAuthProvider{},
			selection:     Selection{Account: "alice", Source: SourceFlag},
			host:          "acme.ghe.com",
			wantErrAs:     new(*AccountNotFoundError),
			wantMustAbort: true,
		},
		{
			name:       "zero saved hosts keeps external gist.githubusercontent.com anonymous when override is set",
			auth:       &fakeAuthProvider{},
			selection:  Selection{Account: "alice", Source: SourceFlag},
			host:       "gist.githubusercontent.com",
			wantHost:   "gist.githubusercontent.com",
			wantSource: SourceActive,
			wantToken:  "",
		},
		{
			name: "GH_TOKEN through api_host gateway takes precedence over scope-provider error",
			auth: &fakeAuthProvider{
				envTokens:     map[string]gh.Credential{"github.com": {Token: "tok-env", Source: "GH_TOKEN"}},
				apiHostToHost: map[string]string{"gateway.internal": "github.com"},
			},
			scope:      &stubScopeProvider{err: errors.New("scope store unavailable")},
			host:       "gateway.internal",
			wantHost:   "github.com",
			wantSource: SourceEnvToken,
			wantToken:  "tok-env",
		},
		{
			name: "malformed refresh response from server preserves usable stored token with non-fatal error",
			auth: &fakeAuthProvider{
				activeUsers: map[string]string{"github.com": "alice"},
				users:       map[string][]string{"github.com": {"alice", "bob"}},
				userTokens: map[string]map[string]gh.Credential{
					"github.com": {
						"alice": {Token: "tok-alice", Source: gh.TokenSourceKeyring},
						"bob":   {Token: "tok-bob-usable", Source: gh.TokenSourceKeyring, RefreshToken: "rtok"},
					},
				},
				userStatus: map[string]map[string]gh.RefreshStatus{
					"github.com": {"bob": gh.RefreshStatusFailed},
				},
				userErr: map[string]map[string]error{
					"github.com": {"bob": errors.New("the server returned an invalid credential: access token is empty")},
				},
			},
			selection:       Selection{Account: "bob", Source: SourceFlag},
			host:            "github.com",
			wantHost:        "github.com",
			wantAccount:     "bob",
			wantSource:      SourceFlag,
			wantToken:       "tok-bob-usable",
			wantNonFatalErr: "the server returned an invalid credential",
		},
		{
			name: "account override resolves user stored under case-equivalent host key",
			auth: &fakeAuthProvider{
				activeUsers: map[string]string{"enterprise.internal": "bob"},
				users: map[string][]string{
					"Enterprise.Internal": {"alice"},
					"enterprise.internal": {"bob"},
				},
				userTokens: map[string]map[string]gh.Credential{
					"Enterprise.Internal": {"alice": {Token: "tok-alice", Source: gh.TokenSourceOAuthToken}},
					"enterprise.internal": {"bob": {Token: "tok-bob", Source: gh.TokenSourceOAuthToken}},
				},
			},
			selection:   Selection{Account: "alice", Source: SourceFlag},
			host:        "enterprise.internal",
			wantHost:    "enterprise.internal",
			wantAccount: "alice",
			wantSource:  SourceFlag,
			wantToken:   "tok-alice",
		},
		{
			name: "persistent scope binding resolves user stored under case-equivalent host key",
			auth: &fakeAuthProvider{
				activeUsers: map[string]string{"enterprise.internal": "bob"},
				users: map[string][]string{
					"Enterprise.Internal": {"alice"},
					"enterprise.internal": {"bob"},
				},
				userTokens: map[string]map[string]gh.Credential{
					"Enterprise.Internal": {"alice": {Token: "tok-alice", Source: gh.TokenSourceOAuthToken}},
					"enterprise.internal": {"bob": {Token: "tok-bob", Source: gh.TokenSourceOAuthToken}},
				},
			},
			scope: &stubScopeProvider{
				matches: map[string]ScopeMatch{
					"enterprise.internal": {
						Identity:  "corp-alice",
						Host:      "enterprise.internal",
						Account:   "alice",
						Source:    SourceBindingDirectory,
						ScopePath: "/work",
					},
				},
			},
			host:         "enterprise.internal",
			wantHost:     "enterprise.internal",
			wantAccount:  "alice",
			wantSource:   SourceBindingDirectory,
			wantIdentity: "corp-alice",
			wantToken:    "tok-alice",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := NewWithAuth(func() (AuthProvider, error) {
				return tt.auth, nil
			})
			r.SetSelection(tt.selection)
			if tt.scope != nil {
				r.SetScopeProvider(tt.scope)
			}

			var (
				res Resolution
				err error
			)
			if tt.readOnly {
				res, err = r.Resolve(context.Background(), Target{Host: tt.host})
			} else {
				res, err = r.ResolveWithRefresh(context.Background(), Target{Host: tt.host})
			}

			if tt.wantErrAs != nil {
				require.Error(t, err)
				require.ErrorAs(t, err, tt.wantErrAs)
				if tt.wantMustAbort {
					assert.ErrorIs(t, err, pkgauth.ErrMustAbort)
				}
				return
			}
			if tt.wantErrSub != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErrSub)
				if tt.wantMustAbort {
					assert.ErrorIs(t, err, pkgauth.ErrMustAbort)
				}
				return
			}

			if tt.wantNonFatalErr != "" {
				require.ErrorContains(t, err, tt.wantNonFatalErr)
				assert.NotErrorIs(t, err, pkgauth.ErrMustAbort)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, tt.wantHost, res.Host)
			assert.Equal(t, tt.wantAccount, res.Account)
			assert.Equal(t, tt.wantSource, res.Source)
			assert.Equal(t, tt.wantIdentity, res.Identity)
			assert.Equal(t, tt.wantToken, res.Credential.Token)
			if tt.wantWarnings != nil {
				assert.Equal(t, tt.wantWarnings, r.Warnings())
			} else {
				assert.Empty(t, r.Warnings())
			}
			if tt.readOnly {
				assert.Equal(t, 0, tt.auth.refreshCalls)
			}
		})
	}
}

func TestResolverAPIHostMatchesTrunkBehavior(t *testing.T) {
	t.Run("GH_ENTERPRISE_TOKEN wins on gateway host matching trunk", func(t *testing.T) {
		cfg, _ := config.NewIsolatedTestConfig(t, "")
		_, err := cfg.Authentication().Login("github.com", "alice", "TOK_ALICE", "", false)
		require.NoError(t, err)
		_, err = cfg.Authentication().Login("github.com", "bob", "TOK_BOB", "", false)
		require.NoError(t, err)
		require.NoError(t, cfg.Authentication().SwitchUser("github.com", "alice"))
		cfg.Set("github.com", "api_host", "gateway.internal")

		t.Setenv("GH_ENTERPRISE_TOKEN", "TOK_GHE_ENV")

		r := New(func() (gh.Config, error) { return cfg, nil })
		r.SetSelection(Selection{Account: "bob", Source: SourceFlag})

		res, err := r.ResolveWithRefresh(context.Background(), Target{Host: "gateway.internal"})
		require.NoError(t, err)
		assert.Equal(t, "gateway.internal", res.Host)
		assert.Equal(t, SourceEnvToken, res.Source)
		assert.Equal(t, "TOK_GHE_ENV", res.Credential.Token)
		assert.Equal(t, "GH_ENTERPRISE_TOKEN", res.Credential.Source)
	})

	t.Run("maps gateway to owning host for account selection and GH_TOKEN when gateway has no token", func(t *testing.T) {
		cfg, _ := config.NewIsolatedTestConfig(t, "")
		_, err := cfg.Authentication().Login("github.com", "alice", "TOK_ALICE", "", false)
		require.NoError(t, err)
		_, err = cfg.Authentication().Login("github.com", "bob", "TOK_BOB", "", false)
		require.NoError(t, err)
		require.NoError(t, cfg.Authentication().SwitchUser("github.com", "alice"))
		cfg.Set("github.com", "api_host", "gateway.internal")

		r := New(func() (gh.Config, error) { return cfg, nil })
		r.SetSelection(Selection{Account: "bob", Source: SourceFlag})

		res, err := r.ResolveWithRefresh(context.Background(), Target{Host: "gateway.internal"})
		require.NoError(t, err)
		assert.Equal(t, "github.com", res.Host)
		assert.Equal(t, "bob", res.Account)
		assert.Equal(t, SourceFlag, res.Source)
		assert.Equal(t, "TOK_BOB", res.Credential.Token)

		t.Setenv("GH_TOKEN", "TOK_GH_ENV")
		res, err = r.ResolveWithRefresh(context.Background(), Target{Host: "gateway.internal"})
		require.NoError(t, err)
		assert.Equal(t, "github.com", res.Host)
		assert.Equal(t, SourceEnvToken, res.Source)
		assert.Equal(t, "TOK_GH_ENV", res.Credential.Token)
		assert.Equal(t, "GH_TOKEN", res.Credential.Source)
	})
}

func TestResolverActivePathKeyringReadCount(t *testing.T) {
	t.Run("ordinary github.com active lookup performs a single credential read", func(t *testing.T) {
		auth := &fakeAuthProvider{
			activeUsers: map[string]string{"github.com": "alice"},
			users:       map[string][]string{"github.com": {"alice"}},
			userTokens: map[string]map[string]gh.Credential{
				"github.com": {"alice": {Token: "tok-alice", Source: gh.TokenSourceKeyring}},
			},
		}
		r := NewWithAuth(func() (AuthProvider, error) { return auth, nil })
		res, err := r.ResolveWithRefresh(context.Background(), Target{Host: "github.com"})
		require.NoError(t, err)
		assert.Equal(t, "tok-alice", res.Credential.Token)
		assert.Equal(t, 1, auth.tokenReadCalls)
	})

	t.Run("GH_TOKEN lookup performs zero stored credential reads", func(t *testing.T) {
		auth := &fakeAuthProvider{
			envTokens:   map[string]gh.Credential{"github.com": {Token: "tok-env", Source: "GH_TOKEN"}},
			activeUsers: map[string]string{"github.com": "alice"},
			users:       map[string][]string{"github.com": {"alice"}},
			userTokens: map[string]map[string]gh.Credential{
				"github.com": {"alice": {Token: "tok-alice", Source: gh.TokenSourceKeyring}},
			},
		}
		r := NewWithAuth(func() (AuthProvider, error) { return auth, nil })
		res, err := r.ResolveWithRefresh(context.Background(), Target{Host: "github.com"})
		require.NoError(t, err)
		assert.Equal(t, "tok-env", res.Credential.Token)
		assert.Equal(t, 0, auth.tokenReadCalls)
	})
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestResolverActiveTokenWithRefreshNoDoubleAPIHostHop(t *testing.T) {
	cfg, _ := config.NewIsolatedTestConfig(t, "")
	_, err := cfg.Authentication().Login("a.example", "alice", "TOK_A_ALICE", "", false)
	require.NoError(t, err)
	_, err = cfg.Authentication().Login("a.example", "bob", "TOK_A_BOB", "", false)
	require.NoError(t, err)
	require.NoError(t, cfg.Authentication().SwitchUser("a.example", "alice"))
	cfg.Set("a.example", "api_host", "b.example")
	cfg.Set("b.example", "api_host", "c.example")

	r := New(func() (gh.Config, error) { return cfg, nil })
	r.SetSelection(Selection{Account: "bob", Source: SourceFlag})

	var gotAuth string
	base := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		gotAuth = req.Header.Get("Authorization")
		return &http.Response{StatusCode: http.StatusNoContent, Body: io.NopCloser(strings.NewReader(""))}, nil
	})
	client := &http.Client{Transport: api.AddAuthTokenHeaderWithRefresh(base, r)}

	// Chained api_host c.example -> b.example -> a.example must NOT hop twice
	// (matching trunk's single api_host hop).
	reqC, err := http.NewRequest(http.MethodGet, "https://c.example/user", nil)
	require.NoError(t, err)
	_, err = client.Do(reqC)
	require.NoError(t, err)
	assert.Empty(t, gotAuth, "chained api_host must not hop twice to a.example")

	// Direct single hop b.example -> a.example resolves selected account bob cleanly.
	reqB, err := http.NewRequest(http.MethodGet, "https://b.example/user", nil)
	require.NoError(t, err)
	_, err = client.Do(reqB)
	require.NoError(t, err)
	assert.Equal(t, "token TOK_A_BOB", gotAuth)
}

func TestSelectionFromEnv(t *testing.T) {
	t.Setenv(AccountEnvVar, "")
	assert.Equal(t, Selection{}, SelectionFromEnv())

	t.Setenv(AccountEnvVar, "   ")
	assert.Equal(t, Selection{}, SelectionFromEnv())

	t.Setenv(AccountEnvVar, " bob ")
	assert.Equal(t, Selection{Account: "bob", Source: SourceEnvAccount}, SelectionFromEnv())
}

func TestResolverDisableAPIHost(t *testing.T) {
	t.Run("skips api_host reverse mapping and honors GH_ENTERPRISE_TOKEN directly", func(t *testing.T) {
		cfg, _ := config.NewIsolatedTestConfig(t, "")
		refreshCalls := 0
		cfg.Authentication().(*config.AuthConfig).SetTokenRefresher(&ghmock.TokenRefresherMock{
			RefreshFunc: func(_, _ string) (gh.RefreshableCredential, error) {
				refreshCalls++
				return gh.RefreshableCredential{}, gh.ErrRefreshTokenInvalid
			},
		})
		tokenExp := time.Now().Add(-time.Hour)
		refreshExp := time.Now().Add(time.Hour)
		_, err := cfg.Authentication().LoginRefreshable("github.com", "alice", gh.Credential{
			Token:                 "ALICE_OLD",
			ExpiresAt:             &tokenExp,
			RefreshToken:          "ALICE_RT",
			RefreshTokenExpiresAt: &refreshExp,
		}, "", false)
		require.NoError(t, err)
		cfg.Set("github.com", "api_host", "gateway.internal")

		r := New(func() (gh.Config, error) { return cfg, nil })
		r.SetSelection(Selection{Account: "ghost", Source: SourceEnvAccount})

		// Without GH_ENTERPRISE_TOKEN, gateway.internal stays unknown and never
		// touches github.com's token or triggers refresh/warnings.
		res, err := r.ResolveWithRefresh(context.Background(), Target{Host: "gateway.internal", DisableAPIHost: true})
		require.NoError(t, err)
		assert.Equal(t, "gateway.internal", res.Host)
		assert.Empty(t, res.Credential.Token)
		assert.Equal(t, 0, refreshCalls)
		assert.Empty(t, r.Warnings())

		// With GH_ENTERPRISE_TOKEN set, gateway.internal receives it directly.
		t.Setenv("GH_ENTERPRISE_TOKEN", "GHE_ENV_TOK")
		res, err = r.ResolveWithRefresh(context.Background(), Target{Host: "gateway.internal", DisableAPIHost: true})
		require.NoError(t, err)
		assert.Equal(t, "gateway.internal", res.Host)
		assert.Equal(t, SourceEnvToken, res.Source)
		assert.Equal(t, "GHE_ENV_TOK", res.Credential.Token)
		assert.Equal(t, 0, refreshCalls)
	})

	t.Run("normalizes gist.github.com to github.com even when GH_HOST is set", func(t *testing.T) {
		cfg, _ := config.NewIsolatedTestConfig(t, "")
		_, err := cfg.Authentication().Login("github.com", "alice", "TOK_GITHUB", "", false)
		require.NoError(t, err)
		t.Setenv("GH_HOST", "gist.github.com")

		r := New(func() (gh.Config, error) { return cfg, nil })
		res, err := r.ResolveWithRefresh(context.Background(), Target{Host: "gist.github.com", DisableAPIHost: true})
		require.NoError(t, err)
		assert.Equal(t, "github.com", res.Host)
		assert.Equal(t, "alice", res.Account)
		assert.Equal(t, "TOK_GITHUB", res.Credential.Token)
	})
}

func TestHostUserLookupHelpers(t *testing.T) {
	cfg, _ := config.NewIsolatedTestConfig(t, "")
	_, err := cfg.Authentication().Login("enterprise.internal", "alice", "TOK_A", "", false)
	require.NoError(t, err)
	_, err = cfg.Authentication().Login("Enterprise.Internal", "Bob", "TOK_B", "", false)
	require.NoError(t, err)
	_, err = cfg.Authentication().Login("Enterprise.Internal", "ALICE", "TOK_A2", "", false)
	require.NoError(t, err)

	auth := cfg.Authentication()
	assert.Equal(t, []string{"enterprise.internal", "Enterprise.Internal"}, MatchingHostKeys(auth, "enterprise.internal"))
	assert.Equal(t, []string{"Bob", "alice"}, LoggedInUsersForHost(auth, "enterprise.internal"))
	assert.Equal(t, "alice", ActiveUserForHost(auth, "enterprise.internal"))

	matched, ok := MatchLoggedInUser(LoggedInUsersForHost(auth, "enterprise.internal"), "bob")
	require.True(t, ok)
	assert.Equal(t, "Bob", matched)

	assert.True(t, IsAccountLoggedIn(auth, "enterprise.internal", "BOB"))
	assert.False(t, IsAccountLoggedIn(auth, "enterprise.internal", "ghost"))
}

func TestFormatUnsetCommandAndHelpers(t *testing.T) {
	assert.Equal(t, "gh auth use --unset --hostname github.com",
		formatUnsetCommandForOS(false, SourceBindingRepository, "/repo/.git", "github.com"))
	assert.Equal(t, "gh auth use --unset --directory '/tmp/my work' --hostname github.com",
		formatUnsetCommandForOS(false, SourceBindingDirectory, "/tmp/my work", "github.com"))
	assert.Equal(t, `gh auth use --unset --directory "C:\My Work" --hostname github.com`,
		formatUnsetCommandForOS(true, SourceBindingDirectory, `C:\My Work`, "github.com"))
	assert.Equal(t, `gh auth use --unset --directory C:\work --hostname github.com`,
		formatUnsetCommandForOS(true, SourceBindingDirectory, `C:\work`, "github.com"))
	assert.Equal(t, `gh auth use --unset --directory "C:\R&D" --hostname github.com`,
		formatUnsetCommandForOS(true, SourceBindingDirectory, `C:\R&D`, "github.com"))
	assert.Equal(t, "gh auth use --unset --owner acme --hostname github.com",
		formatUnsetCommandForOS(false, SourceBindingOwner, "acme", "github.com"))
	assert.Equal(t, "gh auth use --unset --owner acme --hostname github.com",
		formatUnsetCommandForOS(true, SourceBindingOwner, "acme", "github.com"))

	assert.True(t, SourceBindingRepository.IsBinding())
	assert.True(t, SourceBindingDirectory.IsBinding())
	assert.True(t, SourceBindingOwner.IsBinding())
	assert.False(t, SourceActive.IsBinding())
	assert.Equal(t, "repository", SourceBindingRepository.ScopeLabel())
	assert.Equal(t, "directory", SourceBindingDirectory.ScopeLabel())
	assert.Equal(t, "owner", SourceBindingOwner.ScopeLabel())
	assert.Equal(t, "scope", SourceActive.ScopeLabel())

	parent, ok := GistParentHost("gist.github.com")
	assert.True(t, ok)
	assert.Equal(t, "github.com", parent)

	parent, ok = GistParentHost("GIST.acme.ghe.com")
	assert.True(t, ok)
	assert.Equal(t, "acme.ghe.com", parent)

	parent, ok = GistParentHost("gist.corp.example")
	assert.True(t, ok)
	assert.Equal(t, "corp.example", parent)

	_, ok = GistParentHost("gist.")
	assert.False(t, ok)
	_, ok = GistParentHost("github.com")
	assert.False(t, ok)

	missingErr := &BoundAccountMissingError{
		Host:      "github.com",
		Account:   "bob",
		Identity:  "acme-bob",
		Source:    SourceBindingOwner,
		ScopePath: "acme",
	}
	assert.Contains(t, missingErr.Error(), "binds this owner to github.com")
	assert.Contains(t, missingErr.Error(), "gh auth use --unset --owner acme --hostname github.com")
	assert.ErrorIs(t, missingErr, pkgauth.ErrMustAbort)

	ambigErr := &AmbiguousOwnerBindingError{
		Host:       "github.com",
		Owners:     []string{"acme", "beta"},
		Identities: []string{"acme-id", "beta-id"},
	}
	assert.Contains(t, ambigErr.Error(), "gh auth use <identity>")
	assert.ErrorIs(t, ambigErr, pkgauth.ErrMustAbort)
}

type stubOwnerScopeProvider struct {
	hasOwners  map[string]bool
	scopeByKey map[string]ScopeMatch // "host" or "host:owner"
}

func (s *stubOwnerScopeProvider) HasOwnerBindings(host string) bool {
	return s.hasOwners[host]
}

func (s *stubOwnerScopeProvider) ResolveScope(_ context.Context, host string) (ScopeMatch, bool, error) {
	m, ok := s.scopeByKey[host]
	return m, ok, nil
}

func (s *stubOwnerScopeProvider) ResolvePathScope(_ context.Context, host string) (ScopeMatch, bool, error) {
	if m, ok := s.scopeByKey[host]; ok && (m.Source == SourceBindingRepository || m.Source == SourceBindingDirectory) {
		return m, true, nil
	}
	return ScopeMatch{}, false, nil
}

func (s *stubOwnerScopeProvider) ResolveScopeForOwner(_ context.Context, host, owner string) (ScopeMatch, bool, error) {
	if m, ok := s.scopeByKey[host]; ok && (m.Source == SourceBindingRepository || m.Source == SourceBindingDirectory) {
		return m, true, nil
	}
	if owner != "" {
		if m, ok := s.scopeByKey[host+":"+strings.ToLower(owner)]; ok {
			return m, true, nil
		}
		return ScopeMatch{}, false, nil
	}
	m, ok := s.scopeByKey[host]
	return m, ok, nil
}

func TestActiveTokenWithRefreshForRequestZeroBlastRadiusAndMultiOwner(t *testing.T) {
	makeCfg := func(t *testing.T) gh.Config {
		t.Helper()
		cfg, _ := config.NewIsolatedTestConfig(t, "")
		_, err := cfg.Authentication().Login("github.com", "alice", "TOK_ALICE", "https", false)
		require.NoError(t, err)
		_, err = cfg.Authentication().Login("github.com", "bob", "TOK_BOB", "https", false)
		require.NoError(t, err)
		_, err = cfg.Authentication().Login("github.com", "carol", "TOK_CAROL", "https", false)
		require.NoError(t, err)
		require.NoError(t, cfg.Authentication().SwitchUser("github.com", "alice"))
		return cfg
	}

	makeGraphQLReq := func(t *testing.T, query string) *http.Request {
		t.Helper()
		body := fmt.Sprintf(`{"query":%q}`, query)
		req, err := http.NewRequest(http.MethodPost, "https://api.github.com/graphql", strings.NewReader(body))
		require.NoError(t, err)
		return req
	}

	t.Run("zero-blast-radius fast path never inspects request or GetBody when no owner bindings exist", func(t *testing.T) {
		cfg := makeCfg(t)
		r := New(func() (gh.Config, error) { return cfg, nil })
		sp := &stubOwnerScopeProvider{
			hasOwners:  map[string]bool{},
			scopeByKey: map[string]ScopeMatch{},
		}
		r.SetScopeProvider(sp)

		getBodyCalled := false
		req, err := http.NewRequest(http.MethodPost, "https://api.github.com/graphql", strings.NewReader("{}"))
		require.NoError(t, err)
		req.GetBody = func() (io.ReadCloser, error) {
			getBodyCalled = true
			return io.NopCloser(strings.NewReader("{}")), nil
		}

		cred, _, err := r.ActiveTokenWithRefreshForRequest(context.Background(), "github.com", req)
		require.NoError(t, err)
		assert.Equal(t, "TOK_ALICE", cred.Token)
		assert.False(t, getBodyCalled)
	})

	t.Run("fast path skips request inspection when GH_TOKEN or --account is set", func(t *testing.T) {
		cfg := makeCfg(t)
		sp := &stubOwnerScopeProvider{
			hasOwners: map[string]bool{"github.com": true},
			scopeByKey: map[string]ScopeMatch{
				"github.com:acme": {Identity: "acme", Host: "github.com", Account: "bob", Source: SourceBindingOwner, ScopePath: "acme"},
			},
		}

		getBodyCalled := false
		req, err := http.NewRequest(http.MethodPost, "https://api.github.com/graphql", strings.NewReader(`{"query":"{ repository(owner:\"acme\",name:\"app\"){id} }"}`))
		require.NoError(t, err)
		req.GetBody = func() (io.ReadCloser, error) {
			getBodyCalled = true
			return io.NopCloser(strings.NewReader("{}")), nil
		}

		rFlag := New(func() (gh.Config, error) { return cfg, nil })
		rFlag.SetScopeProvider(sp)
		rFlag.SetSelection(Selection{Account: "carol", Source: SourceFlag})
		cred, _, err := rFlag.ActiveTokenWithRefreshForRequest(context.Background(), "github.com", req)
		require.NoError(t, err)
		assert.Equal(t, "TOK_CAROL", cred.Token)
		assert.False(t, getBodyCalled)

		t.Setenv("GH_TOKEN", "ENV_TOK")
		rEnv := New(func() (gh.Config, error) { return cfg, nil })
		rEnv.SetScopeProvider(sp)
		cred, _, err = rEnv.ActiveTokenWithRefreshForRequest(context.Background(), "github.com", req)
		require.NoError(t, err)
		assert.Equal(t, "ENV_TOK", cred.Token)
		assert.False(t, getBodyCalled)
	})

	t.Run("resolves single bound owner and fails closed on conflicting multi-owner GraphQL requests", func(t *testing.T) {
		cfg := makeCfg(t)
		sp := &stubOwnerScopeProvider{
			hasOwners: map[string]bool{"github.com": true},
			scopeByKey: map[string]ScopeMatch{
				"github.com:acme": {Identity: "acme-id", Host: "github.com", Account: "bob", Source: SourceBindingOwner, ScopePath: "acme"},
				"github.com:beta": {Identity: "beta-id", Host: "github.com", Account: "carol", Source: SourceBindingOwner, ScopePath: "beta"},
			},
		}
		r := New(func() (gh.Config, error) { return cfg, nil })
		r.SetScopeProvider(sp)

		restAcme, err := http.NewRequest(http.MethodGet, "https://api.github.com/repos/acme/app", nil)
		require.NoError(t, err)
		cred, _, err := r.ActiveTokenWithRefreshForRequest(context.Background(), "github.com", restAcme)
		require.NoError(t, err)
		assert.Equal(t, "TOK_BOB", cred.Token)

		// Request body read errors propagate with ErrMustAbort.
		readErr := errors.New("body read failed")
		badBodyReq, err := http.NewRequest(http.MethodPost, "https://api.github.com/graphql", strings.NewReader("{}"))
		require.NoError(t, err)
		badBodyReq.GetBody = func() (io.ReadCloser, error) { return nil, readErr }
		_, _, err = r.ActiveTokenWithRefreshForRequest(context.Background(), "github.com", badBodyReq)
		require.ErrorIs(t, err, readErr)
		assert.ErrorIs(t, err, pkgauth.ErrMustAbort)

		// Conflicting bound accounts fail closed with AmbiguousOwnerBindingError (matching ErrMustAbort).
		conflictReq := makeGraphQLReq(t, `{ r1: repository(owner: "acme", name: "a") { id } r2: repository(owner: "beta", name: "b") { id } }`)
		_, _, err = r.ActiveTokenWithRefreshForRequest(context.Background(), "github.com", conflictReq)
		var ambigErr *AmbiguousOwnerBindingError
		require.ErrorAs(t, err, &ambigErr)
		assert.ErrorIs(t, err, pkgauth.ErrMustAbort)
		assert.Equal(t, []string{"acme", "beta"}, ambigErr.Owners)

		// Fork checkout: one bound owner alongside an unbound fork owner uses the single bound account.
		forkReq := makeGraphQLReq(t, `{ r1: repository(owner: "acme", name: "a") { id } r2: repository(owner: "bob-fork", name: "a") { id } }`)
		cred, _, err = r.ActiveTokenWithRefreshForRequest(context.Background(), "github.com", forkReq)
		require.NoError(t, err)
		assert.Equal(t, "TOK_BOB", cred.Token)

		// All-unbound multi-owner request does NOT fall back to cwd's owner binding (stays on active alice).
		sp.scopeByKey["github.com"] = ScopeMatch{Identity: "cwd-acme", Host: "github.com", Account: "bob", Source: SourceBindingOwner, ScopePath: "acme"}
		unboundReq := makeGraphQLReq(t, `{ r1: repository(owner: "unbound-one", name: "a") { id } r2: repository(owner: "unbound-two", name: "b") { id } }`)
		cred, _, err = r.ActiveTokenWithRefreshForRequest(context.Background(), "github.com", unboundReq)
		require.NoError(t, err)
		assert.Equal(t, "TOK_ALICE", cred.Token)
		delete(sp.scopeByKey, "github.com")

		// Default owner from -R / GH_REPO governs ownerless ID-only GraphQL mutations.
		r.SetDefaultOwner("github.com", "acme")
		ownerlessReq := makeGraphQLReq(t, `mutation { createIssue(input: { repositoryId: "R_1" }) { issue { id } } }`)
		cred, _, err = r.ActiveTokenWithRefreshForRequest(context.Background(), "github.com", ownerlessReq)
		require.NoError(t, err)
		assert.Equal(t, "TOK_BOB", cred.Token)
		r.SetDefaultOwner("", "")

		// Repository binding overrides multi-owner GraphQL requests cleanly.
		sp.scopeByKey["github.com"] = ScopeMatch{Identity: "repo-id", Host: "github.com", Account: "carol", Source: SourceBindingRepository, ScopePath: "/repo/.git"}
		cred, _, err = r.ActiveTokenWithRefreshForRequest(context.Background(), "github.com", conflictReq)
		require.NoError(t, err)
		assert.Equal(t, "TOK_CAROL", cred.Token)
	})

	t.Run("chained api_host does not hop twice or inspect request on intermediate gateway", func(t *testing.T) {
		cfg, _ := config.NewIsolatedTestConfig(t, "")
		_, err := cfg.Authentication().Login("a.example", "alice", "TOK_A_ALICE", "https", false)
		require.NoError(t, err)
		_, err = cfg.Authentication().Login("a.example", "bob", "TOK_A_BOB", "https", false)
		require.NoError(t, err)
		require.NoError(t, cfg.Authentication().SwitchUser("a.example", "alice"))
		cfg.Set("a.example", "api_host", "b.example")
		cfg.Set("b.example", "api_host", "c.example")

		sp := &stubOwnerScopeProvider{
			hasOwners: map[string]bool{"a.example": true},
			scopeByKey: map[string]ScopeMatch{
				"a.example:acme": {Identity: "acme-id", Host: "a.example", Account: "bob", Source: SourceBindingOwner, ScopePath: "acme"},
			},
		}
		r := New(func() (gh.Config, error) { return cfg, nil })
		r.SetScopeProvider(sp)

		var gotAuth string
		base := roundTripFunc(func(req *http.Request) (*http.Response, error) {
			gotAuth = req.Header.Get("Authorization")
			return &http.Response{StatusCode: http.StatusNoContent, Body: io.NopCloser(strings.NewReader(""))}, nil
		})
		client := &http.Client{Transport: api.AddAuthTokenHeaderWithRefresh(base, r)}

		getBodyCalled := false
		reqC, err := http.NewRequest(http.MethodPost, "https://c.example/graphql", strings.NewReader(`{"query":"{ repository(owner:\"acme\",name:\"app\"){id} }"}`))
		require.NoError(t, err)
		reqC.GetBody = func() (io.ReadCloser, error) {
			getBodyCalled = true
			return io.NopCloser(strings.NewReader("{}")), nil
		}
		_, err = client.Do(reqC)
		require.NoError(t, err)
		assert.Empty(t, gotAuth, "chained api_host c -> b -> a must not hop twice")
		assert.False(t, getBodyCalled)

		reqB, err := http.NewRequest(http.MethodGet, "https://b.example/repos/acme/app", nil)
		require.NoError(t, err)
		_, err = client.Do(reqB)
		require.NoError(t, err)
		assert.Equal(t, "token TOK_A_BOB", gotAuth)
	})
}
