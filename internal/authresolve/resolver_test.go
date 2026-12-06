package authresolve

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/cli/cli/v2/internal/config"
	"github.com/cli/cli/v2/internal/gh"
	ghmock "github.com/cli/cli/v2/internal/gh/mock"
	"github.com/cli/cli/v2/internal/keyring"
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

func (f *fakeAuthProvider) TokenFromKeyring(_ string) (string, error) {
	return "", keyring.ErrNotFound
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

func TestResolverPrecedence(t *testing.T) {
	tests := []struct {
		name         string
		auth         *fakeAuthProvider
		selection    Selection
		scope        *stubScopeProvider
		host         string
		readOnly     bool
		wantHost     string
		wantAccount  string
		wantSource   Source
		wantIdentity string
		wantToken    string
		wantWarnings []string
		wantErrAs    any
		wantErrSub   string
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
					"github.com": {Identity: "personal", Host: "github.com", Account: "alice", Source: SourceRepository},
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
			selection: Selection{Account: "ghost", Source: SourceFlag},
			host:      "github.com",
			wantErrAs: new(*AccountNotFoundError),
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
					"github.com": {Identity: "work", Host: "github.com", Account: "bob", Source: SourceDirectory, ScopePath: "/work"},
				},
			},
			host:         "github.com",
			wantHost:     "github.com",
			wantAccount:  "bob",
			wantSource:   SourceDirectory,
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
					"github.com": {Identity: "work", Host: "github.com", Account: "bob", Source: SourceRepository, ScopePath: "/work/repo/.git"},
				},
			},
			host:      "github.com",
			wantErrAs: new(*BoundAccountMissingError),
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
					"ghe.internal": {Identity: "work", Host: "github.com", Account: "bob", Source: SourceRepository},
				},
			},
			host:        "ghe.internal",
			wantHost:    "ghe.internal",
			wantAccount: "alice-ghe",
			wantSource:  SourceActive,
			wantToken:   "tok-ghe",
		},
		{
			name: "transient refresh error retains usable token for bound account",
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
					"github.com": {Identity: "work", Host: "github.com", Account: "bob", Source: SourceRepository},
				},
			},
			host:         "github.com",
			wantHost:     "github.com",
			wantAccount:  "bob",
			wantSource:   SourceRepository,
			wantIdentity: "work",
			wantToken:    "tok-bob-stale",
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
			selection: Selection{Account: "bob", Source: SourceFlag},
			host:      "github.com",
			wantErrAs: new(*ExpiredTokenError),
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
			name: "api_host preserves exact storage key without re-normalizing subdomain",
			auth: &fakeAuthProvider{
				activeUsers:   map[string]string{"garage.github.com": "alice"},
				users:         map[string][]string{"garage.github.com": {"alice", "bob"}},
				apiHostToHost: map[string]string{"gateway.internal": "garage.github.com"},
				userTokens: map[string]map[string]gh.Credential{
					"garage.github.com": {
						"alice": {Token: "tok-garage-alice", Source: gh.TokenSourceKeyring},
						"bob":   {Token: "tok-garage-bob", Source: gh.TokenSourceKeyring},
					},
				},
			},
			selection:   Selection{Account: "bob", Source: SourceFlag},
			host:        "gateway.internal",
			wantHost:    "garage.github.com",
			wantAccount: "bob",
			wantSource:  SourceFlag,
			wantToken:   "tok-garage-bob",
		},
		{
			name: "gateway with missing active keyring token falls back to api_host on active path",
			auth: &fakeAuthProvider{
				activeUsers:   map[string]string{"gateway.internal": "broken", "github.com": "alice"},
				users:         map[string][]string{"gateway.internal": {"broken"}, "github.com": {"alice"}},
				apiHostToHost: map[string]string{"gateway.internal": "github.com"},
				userTokens: map[string]map[string]gh.Credential{
					"github.com": {"alice": {Token: "tok-alice", Source: gh.TokenSourceKeyring}},
				},
			},
			host:        "gateway.internal",
			wantHost:    "github.com",
			wantAccount: "alice",
			wantSource:  SourceActive,
			wantToken:   "tok-alice",
		},
		{
			name: "blank stored token for selected account fails closed",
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
			selection:  Selection{Account: "bob", Source: SourceFlag},
			host:       "github.com",
			wantErrSub: "no usable token found",
		},
		{
			name: "deleted credential on refresh reread fails closed rather than reusing stale token",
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
					"github.com": {"bob": keyring.ErrNotFound},
				},
			},
			selection:  Selection{Account: "bob", Source: SourceFlag},
			host:       "github.com",
			wantErrSub: keyring.ErrNotFound.Error(),
		},
		{
			name: "no-match scope provider keeps active-path fallback to api_host",
			auth: &fakeAuthProvider{
				activeUsers:   map[string]string{"gateway.internal": "broken", "github.com": "alice"},
				users:         map[string][]string{"gateway.internal": {"broken", "bob"}, "github.com": {"alice"}},
				apiHostToHost: map[string]string{"gateway.internal": "github.com"},
				userTokens: map[string]map[string]gh.Credential{
					"gateway.internal": {"bob": {Token: "tok-gw-bob", Source: gh.TokenSourceKeyring}},
					"github.com":       {"alice": {Token: "tok-alice", Source: gh.TokenSourceKeyring}},
				},
			},
			scope:       &stubScopeProvider{matches: map[string]ScopeMatch{}},
			host:        "gateway.internal",
			wantHost:    "github.com",
			wantAccount: "alice",
			wantSource:  SourceActive,
			wantToken:   "tok-alice",
		},
		{
			name: "emptied access token on refresh reread fails closed",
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
					"github.com": {"bob": errors.New("invalid refreshable credential: access token is empty")},
				},
			},
			selection:  Selection{Account: "bob", Source: SourceFlag},
			host:       "github.com",
			wantErrSub: "access token is empty",
		},
		{
			name: "config reload failure during refresh fails closed instead of sending cached token",
			auth: &fakeAuthProvider{
				activeUsers: map[string]string{"github.com": "alice"},
				users:       map[string][]string{"github.com": {"alice", "bob"}},
				userTokens: map[string]map[string]gh.Credential{
					"github.com": {
						"alice": {Token: "tok-alice", Source: gh.TokenSourceKeyring},
						"bob":   {Token: "tok-bob-cached", Source: gh.TokenSourceKeyring, RefreshToken: "rtok"},
					},
				},
				userStatus: map[string]map[string]gh.RefreshStatus{
					"github.com": {"bob": gh.RefreshStatusFailed},
				},
				userErr: map[string]map[string]error{
					"github.com": {"bob": fmt.Errorf("could not reload configuration: %w", fs.ErrPermission)},
				},
			},
			selection:  Selection{Account: "bob", Source: SourceFlag},
			host:       "github.com",
			wantErrSub: "could not reload configuration",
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
						Source:    SourceRepository,
						ScopePath: "/work/repo/.git",
					},
				},
			},
			host:      "github.com",
			wantErrAs: new(*BoundAccountMissingError),
		},
		{
			name:      "zero saved hosts rejects selected account on built-in github.com",
			auth:      &fakeAuthProvider{},
			selection: Selection{Account: "alice", Source: SourceFlag},
			host:      "github.com",
			wantErrAs: new(*AccountNotFoundError),
		},
		{
			name:      "zero saved hosts rejects selected account on tenancy ghe.com host",
			auth:      &fakeAuthProvider{},
			selection: Selection{Account: "alice", Source: SourceFlag},
			host:      "acme.ghe.com",
			wantErrAs: new(*AccountNotFoundError),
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
			name: "malformed refresh response from server still verifies and reuses stored token",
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
			selection:   Selection{Account: "bob", Source: SourceFlag},
			host:        "github.com",
			wantHost:    "github.com",
			wantAccount: "bob",
			wantSource:  SourceFlag,
			wantToken:   "tok-bob-usable",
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
						Source:    SourceDirectory,
						ScopePath: "/work",
					},
				},
			},
			host:         "enterprise.internal",
			wantHost:     "enterprise.internal",
			wantAccount:  "alice",
			wantSource:   SourceDirectory,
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
				res, err = r.ResolveReadOnly(context.Background(), Target{Host: tt.host})
			} else {
				res, err = r.Resolve(context.Background(), Target{Host: tt.host})
			}

			if tt.wantErrAs != nil {
				require.Error(t, err)
				require.ErrorAs(t, err, tt.wantErrAs)
				return
			}
			if tt.wantErrSub != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErrSub)
				return
			}

			require.NoError(t, err)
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

func TestResolverNilSafety(t *testing.T) {
	var nilResolver *Resolver
	assert.Nil(t, nilResolver.Warnings())
	assert.Equal(t, Selection{}, nilResolver.Selection())
	assert.Nil(t, nilResolver.ScopeProvider())
	nilResolver.SetSelection(Selection{Account: "bob"})
	nilResolver.SetScopeProvider(nil)
	_, err := nilResolver.Resolve(context.Background(), Target{Host: "github.com"})
	require.ErrorContains(t, err, "account resolver is not configured")

	emptyResolver := NewWithAuth(nil)
	_, err = emptyResolver.Resolve(context.Background(), Target{Host: "github.com"})
	require.ErrorContains(t, err, "account resolver is not configured")

	nilAuthResolver := NewWithAuth(func() (AuthProvider, error) { return nil, nil })
	_, err = nilAuthResolver.Resolve(context.Background(), Target{Host: "github.com"})
	require.ErrorContains(t, err, "authentication provider is nil")
}

func TestResolverAPIHostNotHijackedByEnterpriseEnvToken(t *testing.T) {
	cfg, _ := config.NewIsolatedTestConfig(t, "")
	_, err := cfg.Authentication().Login("github.com", "alice", "TOK_ALICE", "", false)
	require.NoError(t, err)
	_, err = cfg.Authentication().Login("github.com", "bob", "TOK_BOB", "", false)
	require.NoError(t, err)
	require.NoError(t, cfg.Authentication().SwitchUser("github.com", "alice"))
	cfg.Set("github.com", "api_host", "gateway.internal")

	// Exporting GH_ENTERPRISE_TOKEN must not hijack github.com's api_host gateway.
	t.Setenv("GH_ENTERPRISE_TOKEN", "TOK_GHE_ENV")

	r := New(func() (gh.Config, error) { return cfg, nil })
	r.SetSelection(Selection{Account: "bob", Source: SourceFlag})

	res, err := r.Resolve(context.Background(), Target{Host: "gateway.internal"})
	require.NoError(t, err)
	assert.Equal(t, "github.com", res.Host)
	assert.Equal(t, "bob", res.Account)
	assert.Equal(t, SourceFlag, res.Source)
	assert.Equal(t, "TOK_BOB", res.Credential.Token)

	// When GH_TOKEN is also set, it applies cleanly to github.com through the gateway.
	t.Setenv("GH_TOKEN", "TOK_GH_ENV")
	res, err = r.Resolve(context.Background(), Target{Host: "gateway.internal"})
	require.NoError(t, err)
	assert.Equal(t, "github.com", res.Host)
	assert.Equal(t, SourceEnvToken, res.Source)
	assert.Equal(t, "TOK_GH_ENV", res.Credential.Token)
	assert.Equal(t, "GH_TOKEN", res.Credential.Source)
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
		res, err := r.Resolve(context.Background(), Target{Host: "github.com"})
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
		res, err := r.Resolve(context.Background(), Target{Host: "github.com"})
		require.NoError(t, err)
		assert.Equal(t, "tok-env", res.Credential.Token)
		assert.Equal(t, 0, auth.tokenReadCalls)
	})
}

func TestResolverAPIHostPreservesSubdomainStorageKeyOnActivePath(t *testing.T) {
	t.Run("uses subdomain active user token instead of github.com token", func(t *testing.T) {
		cfg, _ := config.NewIsolatedTestConfig(t, "")
		_, err := cfg.Authentication().Login("github.com", "gh-user", "TOK_GITHUB", "", false)
		require.NoError(t, err)
		_, err = cfg.Authentication().Login("garage.github.com", "garage-user", "TOK_GARAGE", "", false)
		require.NoError(t, err)
		cfg.Set("garage.github.com", "api_host", "gateway.internal")

		r := New(func() (gh.Config, error) { return cfg, nil })
		res, err := r.Resolve(context.Background(), Target{Host: "gateway.internal"})
		require.NoError(t, err)
		assert.Equal(t, "garage.github.com", res.Host)
		assert.Equal(t, "garage-user", res.Account)
		assert.Equal(t, SourceActive, res.Source)
		assert.Equal(t, "TOK_GARAGE", res.Credential.Token)
	})

	t.Run("missing subdomain credential never falls back to github.com plaintext token", func(t *testing.T) {
		cfg, _ := config.NewIsolatedTestConfig(t, "")
		_, err := cfg.Authentication().Login("github.com", "gh-user", "TOK_GITHUB", "", false)
		require.NoError(t, err)
		cfg.Set("garage.github.com", "api_host", "gateway.internal")

		r := New(func() (gh.Config, error) { return cfg, nil })
		res, err := r.Resolve(context.Background(), Target{Host: "gateway.internal"})
		require.NoError(t, err)
		assert.Equal(t, "garage.github.com", res.Host)
		assert.Empty(t, res.Credential.Token)
	})

	t.Run("legacy host-level subdomain oauth_token resolves by exact key", func(t *testing.T) {
		cfg, _ := config.NewIsolatedTestConfig(t, "")
		_, err := cfg.Authentication().Login("github.com", "gh-user", "TOK_GITHUB", "", false)
		require.NoError(t, err)
		cfg.Set("garage.github.com", "api_host", "gateway.internal")
		cfg.Set("garage.github.com", "oauth_token", "TOK_GARAGE_LEGACY")

		r := New(func() (gh.Config, error) { return cfg, nil })
		res, err := r.Resolve(context.Background(), Target{Host: "gateway.internal"})
		require.NoError(t, err)
		assert.Equal(t, "garage.github.com", res.Host)
		assert.Equal(t, "TOK_GARAGE_LEGACY", res.Credential.Token)
	})

	t.Run("DisableAPIHost skips api_host reverse mapping and honors GH_ENTERPRISE_TOKEN directly", func(t *testing.T) {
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
		res, err := r.Resolve(context.Background(), Target{Host: "gateway.internal", DisableAPIHost: true})
		require.NoError(t, err)
		assert.Equal(t, "gateway.internal", res.Host)
		assert.Empty(t, res.Credential.Token)
		assert.Equal(t, 0, refreshCalls)
		assert.Empty(t, r.Warnings())

		// With GH_ENTERPRISE_TOKEN set, gateway.internal receives it directly.
		t.Setenv("GH_ENTERPRISE_TOKEN", "GHE_ENV_TOK")
		res, err = r.Resolve(context.Background(), Target{Host: "gateway.internal", DisableAPIHost: true})
		require.NoError(t, err)
		assert.Equal(t, "gateway.internal", res.Host)
		assert.Equal(t, SourceEnvToken, res.Source)
		assert.Equal(t, "GHE_ENV_TOK", res.Credential.Token)
		assert.Equal(t, 0, refreshCalls)
	})

	t.Run("DisableAPIHost preserves exact subdomain host credentials instead of collapsing to github.com", func(t *testing.T) {
		cfg, _ := config.NewIsolatedTestConfig(t, "")
		_, err := cfg.Authentication().Login("github.com", "gh-user", "TOK_GITHUB", "", false)
		require.NoError(t, err)
		_, err = cfg.Authentication().Login("garage.github.com", "garage-alice", "TOK_GARAGE_ALICE", "", false)
		require.NoError(t, err)
		_, err = cfg.Authentication().Login("garage.github.com", "garage-bob", "TOK_GARAGE_BOB", "", false)
		require.NoError(t, err)
		require.NoError(t, cfg.Authentication().SwitchUser("garage.github.com", "garage-alice"))

		r := New(func() (gh.Config, error) { return cfg, nil })

		// Active account lookup on garage.github.com resolves garage-alice, not gh-user.
		res, err := r.Resolve(context.Background(), Target{Host: "garage.github.com", DisableAPIHost: true})
		require.NoError(t, err)
		assert.Equal(t, "garage.github.com", res.Host)
		assert.Equal(t, "garage-alice", res.Account)
		assert.Equal(t, "TOK_GARAGE_ALICE", res.Credential.Token)

		// Explicit selection on garage.github.com resolves garage-bob under garage.github.com.
		r.SetSelection(Selection{Account: "garage-bob", Source: SourceEnvAccount})
		res, err = r.Resolve(context.Background(), Target{Host: "garage.github.com", DisableAPIHost: true})
		require.NoError(t, err)
		assert.Equal(t, "garage.github.com", res.Host)
		assert.Equal(t, "garage-bob", res.Account)
		assert.Equal(t, "TOK_GARAGE_BOB", res.Credential.Token)
	})

	t.Run("DisableAPIHost ignores ambient GH_HOST when checking stored subdomain config", func(t *testing.T) {
		cfg, _ := config.NewIsolatedTestConfig(t, "")
		_, err := cfg.Authentication().Login("github.com", "alice", "TOK_GITHUB", "", false)
		require.NoError(t, err)
		t.Setenv("GH_HOST", "gist.github.com")

		r := New(func() (gh.Config, error) { return cfg, nil })
		res, err := r.Resolve(context.Background(), Target{Host: "gist.github.com", DisableAPIHost: true})
		require.NoError(t, err)
		assert.Equal(t, "github.com", res.Host)
		assert.Equal(t, "alice", res.Account)
		assert.Equal(t, "TOK_GITHUB", res.Credential.Token)
	})

	t.Run("DisableAPIHost fails closed on logged-out subdomain binding without leaking github.com token", func(t *testing.T) {
		for _, subHost := range []string{"garage.github.com", "gist.github.com"} {
			t.Run(subHost, func(t *testing.T) {
				cfg, _ := config.NewIsolatedTestConfig(t, "")
				_, err := cfg.Authentication().Login("github.com", "bob", "TOK_GITHUB_BOB", "", false)
				require.NoError(t, err)

				r := New(func() (gh.Config, error) { return cfg, nil })
				r.SetScopeProvider(&stubScopeProvider{
					matches: map[string]ScopeMatch{
						subHost: {
							Identity:  "sub-bob",
							Host:      subHost,
							Account:   "bob",
							Source:    SourceRepository,
							ScopePath: "/sub/repo/.git",
						},
					},
				})

				_, err = r.Resolve(context.Background(), Target{Host: subHost, DisableAPIHost: true})
				var missingErr *BoundAccountMissingError
				require.ErrorAs(t, err, &missingErr)
				assert.Equal(t, subHost, missingErr.Host)
				assert.Equal(t, "bob", missingErr.Account)
			})
		}
	})
}

func TestFormatUnsetCommandForOS(t *testing.T) {
	assert.Equal(t, "gh auth use --unset --hostname github.com",
		formatUnsetCommandForOS(false, SourceRepository, "/repo/.git", "github.com"))
	assert.Equal(t, "gh auth use --unset --directory '/tmp/my work' --hostname github.com",
		formatUnsetCommandForOS(false, SourceDirectory, "/tmp/my work", "github.com"))
	assert.Equal(t, `gh auth use --unset --directory "C:\My Work" --hostname github.com`,
		formatUnsetCommandForOS(true, SourceDirectory, `C:\My Work`, "github.com"))
	assert.Equal(t, `gh auth use --unset --directory C:\work --hostname github.com`,
		formatUnsetCommandForOS(true, SourceDirectory, `C:\work`, "github.com"))
	assert.Equal(t, "gh auth use --unset --owner acme --hostname github.com",
		formatUnsetCommandForOS(false, SourceOwner, "acme", "github.com"))
	assert.Equal(t, "gh auth use --unset --owner acme --hostname github.com",
		formatUnsetCommandForOS(true, SourceOwner, "acme", "github.com"))

	missingErr := &BoundAccountMissingError{
		Host:      "github.com",
		Account:   "bob",
		Identity:  "acme-bob",
		Source:    SourceOwner,
		ScopePath: "acme",
	}
	assert.Contains(t, missingErr.Error(), "gh auth use --unset --owner acme --hostname github.com")

	ambigErr := &AmbiguousOwnerBindingError{
		Host:       "github.com",
		Owners:     []string{"acme", "beta"},
		Identities: []string{"acme-id", "beta-id"},
	}
	assert.Contains(t, ambigErr.Error(), "gh auth use <identity>")
}

type stubOwnerScopeProvider struct {
	hasOwners     map[string]bool
	scopeByKey    map[string]ScopeMatch // "host" or "host:owner"
	extractFn     func(*http.Request) ([]string, error)
	extractCalled int
}

func (s *stubOwnerScopeProvider) HasOwnerBindings(host string) bool {
	return s.hasOwners[host]
}

func (s *stubOwnerScopeProvider) ResolveScope(_ context.Context, host string) (ScopeMatch, bool, error) {
	m, ok := s.scopeByKey[host]
	return m, ok, nil
}

func (s *stubOwnerScopeProvider) ResolveScopeForOwner(_ context.Context, host, owner string) (ScopeMatch, bool, error) {
	if m, ok := s.scopeByKey[host]; ok && (m.Source == SourceRepository || m.Source == SourceDirectory) {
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

func (s *stubOwnerScopeProvider) ExtractRequestOwners(req *http.Request) ([]string, error) {
	s.extractCalled++
	if s.extractFn != nil {
		return s.extractFn(req)
	}
	return nil, nil
}

func TestResolveRequestTokenZeroBlastRadiusAndMultiOwner(t *testing.T) {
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

		cred, err := r.ResolveRequestToken(context.Background(), "github.com", req)
		require.NoError(t, err)
		assert.Equal(t, "TOK_ALICE", cred.Token)
		assert.Equal(t, 0, sp.extractCalled)
		assert.False(t, getBodyCalled)
	})

	t.Run("fast path skips request inspection when GH_TOKEN or --account is set", func(t *testing.T) {
		cfg := makeCfg(t)
		sp := &stubOwnerScopeProvider{
			hasOwners: map[string]bool{"github.com": true},
			scopeByKey: map[string]ScopeMatch{
				"github.com:acme": {Identity: "acme", Host: "github.com", Account: "bob", Source: SourceOwner, ScopePath: "acme"},
			},
			extractFn: func(*http.Request) ([]string, error) { return []string{"acme"}, nil },
		}

		req, err := http.NewRequest(http.MethodGet, "https://api.github.com/repos/acme/app", nil)
		require.NoError(t, err)

		rFlag := New(func() (gh.Config, error) { return cfg, nil })
		rFlag.SetScopeProvider(sp)
		rFlag.SetSelection(Selection{Account: "carol", Source: SourceFlag})
		cred, err := rFlag.ResolveRequestToken(context.Background(), "github.com", req)
		require.NoError(t, err)
		assert.Equal(t, "TOK_CAROL", cred.Token)
		assert.Equal(t, 0, sp.extractCalled)

		t.Setenv("GH_TOKEN", "ENV_TOK")
		rEnv := New(func() (gh.Config, error) { return cfg, nil })
		rEnv.SetScopeProvider(sp)
		cred, err = rEnv.ResolveRequestToken(context.Background(), "github.com", req)
		require.NoError(t, err)
		assert.Equal(t, "ENV_TOK", cred.Token)
		assert.Equal(t, 0, sp.extractCalled)
	})

	t.Run("resolves single bound owner and fails closed on conflicting multi-owner GraphQL requests", func(t *testing.T) {
		cfg := makeCfg(t)
		sp := &stubOwnerScopeProvider{
			hasOwners: map[string]bool{"github.com": true},
			scopeByKey: map[string]ScopeMatch{
				"github.com:acme": {Identity: "acme-id", Host: "github.com", Account: "bob", Source: SourceOwner, ScopePath: "acme"},
				"github.com:beta": {Identity: "beta-id", Host: "github.com", Account: "carol", Source: SourceOwner, ScopePath: "beta"},
			},
		}
		r := New(func() (gh.Config, error) { return cfg, nil })
		r.SetScopeProvider(sp)

		req, err := http.NewRequest(http.MethodGet, "https://api.github.com/repos/acme/app", nil)
		require.NoError(t, err)

		sp.extractFn = func(*http.Request) ([]string, error) { return []string{"acme"}, nil }
		cred, err := r.ResolveRequestToken(context.Background(), "github.com", req)
		require.NoError(t, err)
		assert.Equal(t, "TOK_BOB", cred.Token)

		// Request body read errors propagate instead of falling back to active account.
		readErr := errors.New("body read failed")
		sp.extractFn = func(*http.Request) ([]string, error) { return nil, readErr }
		_, err = r.ResolveRequestToken(context.Background(), "github.com", req)
		require.ErrorIs(t, err, readErr)

		// Conflicting bound accounts fail closed with AmbiguousOwnerBindingError.
		sp.extractFn = func(*http.Request) ([]string, error) { return []string{"acme", "beta"}, nil }
		_, err = r.ResolveRequestToken(context.Background(), "github.com", req)
		var ambigErr *AmbiguousOwnerBindingError
		require.ErrorAs(t, err, &ambigErr)
		assert.Equal(t, []string{"acme", "beta"}, ambigErr.Owners)

		// Fork checkout: one bound owner alongside an unbound fork owner uses the single bound account.
		sp.extractFn = func(*http.Request) ([]string, error) { return []string{"acme", "bob-fork"}, nil }
		cred, err = r.ResolveRequestToken(context.Background(), "github.com", req)
		require.NoError(t, err)
		assert.Equal(t, "TOK_BOB", cred.Token)

		// All-unbound multi-owner request does NOT fall back to cwd's owner binding (stays on active alice).
		sp.scopeByKey["github.com"] = ScopeMatch{Identity: "cwd-acme", Host: "github.com", Account: "bob", Source: SourceOwner, ScopePath: "acme"}
		sp.extractFn = func(*http.Request) ([]string, error) { return []string{"unbound-one", "unbound-two"}, nil }
		cred, err = r.ResolveRequestToken(context.Background(), "github.com", req)
		require.NoError(t, err)
		assert.Equal(t, "TOK_ALICE", cred.Token)
		delete(sp.scopeByKey, "github.com")

		// Default owner from -R / GH_REPO governs ownerless ID-only GraphQL mutations.
		r.SetDefaultOwner("github.com", "acme")
		sp.extractFn = func(*http.Request) ([]string, error) { return nil, nil }
		cred, err = r.ResolveRequestToken(context.Background(), "github.com", req)
		require.NoError(t, err)
		assert.Equal(t, "TOK_BOB", cred.Token)
		r.SetDefaultOwner("", "")

		// Repository binding overrides multi-owner GraphQL requests cleanly.
		sp.scopeByKey["github.com"] = ScopeMatch{Identity: "repo-id", Host: "github.com", Account: "carol", Source: SourceRepository, ScopePath: "/repo/.git"}
		sp.extractFn = func(*http.Request) ([]string, error) { return []string{"acme", "beta"}, nil }
		cred, err = r.ResolveRequestToken(context.Background(), "github.com", req)
		require.NoError(t, err)
		assert.Equal(t, "TOK_CAROL", cred.Token)
	})
}
