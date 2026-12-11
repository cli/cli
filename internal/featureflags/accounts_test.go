package featureflags_test

import (
	"errors"
	"testing"

	"github.com/cli/cli/v2/internal/config"
	"github.com/cli/cli/v2/internal/featureflags"
	"github.com/cli/cli/v2/internal/keyring"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestIsSupportedHost(t *testing.T) {
	tests := []struct {
		host string
		want bool
	}{
		{host: "github.com", want: true},
		{host: "GITHUB.COM", want: true},
		{host: "tenant.ghe.com", want: true},
		{host: "api.tenant.ghe.com", want: true},
		{host: "ghe.com", want: false},
		{host: "enterprise.example.com", want: false},
		{host: "github.localhost", want: false},
		{host: "sub.github.com", want: false},
		{host: "https://evil.com/x.acme.ghe.com", want: false},
		{host: "tenant .ghe.com", want: false},
		{host: "-acme.ghe.com", want: false},
		{host: "acme-.ghe.com", want: false},
		{host: ".acme.ghe.com", want: false},
		{host: "acme..ghe.com", want: false},
		{host: "acme\n.ghe.com", want: false},
		{host: "", want: false},
	}

	for _, tt := range tests {
		t.Run(tt.host, func(t *testing.T) {
			assert.Equal(t, tt.want, featureflags.IsSupportedHost(tt.host))
		})
	}
}

func TestEndpointURL(t *testing.T) {
	tests := []struct {
		name     string
		host     string
		override string
		want     string
		wantErr  string
	}{
		{
			name: "github.com routes to cafe.github.com",
			host: "github.com",
			want: "https://cafe.github.com/twirp/clientappsfe.identity.v1.ViewerAPI/GetFeatureFlags",
		},
		{
			name: "tenancy host routes to cafe.<tenant>.ghe.com",
			host: "acme.ghe.com",
			want: "https://cafe.acme.ghe.com/twirp/clientappsfe.identity.v1.ViewerAPI/GetFeatureFlags",
		},
		{
			name:     "server URL override allows http on 127.0.0.1 loopback",
			host:     "github.com",
			override: "http://127.0.0.1:8080/",
			want:     "http://127.0.0.1:8080/twirp/clientappsfe.identity.v1.ViewerAPI/GetFeatureFlags",
		},
		{
			name:     "server URL override allows http on localhost loopback",
			host:     "github.com",
			override: "http://localhost:8080",
			want:     "http://localhost:8080/twirp/clientappsfe.identity.v1.ViewerAPI/GetFeatureFlags",
		},
		{
			name:     "server URL override allows http on IPv6 loopback",
			host:     "github.com",
			override: "http://[::1]:8080",
			want:     "http://[::1]:8080/twirp/clientappsfe.identity.v1.ViewerAPI/GetFeatureFlags",
		},
		{
			name:     "server URL override rejects plaintext http for non-loopback host",
			host:     "github.com",
			override: "http://example.com",
			wantErr:  "must use https for non-loopback hosts",
		},
		{
			name:     "server URL override rejects plaintext http for non-loopback IP",
			host:     "github.com",
			override: "http://192.168.1.10:8080",
			wantErr:  "must use https for non-loopback hosts",
		},
		{
			name:     "server URL override preserves path prefix",
			host:     "acme.ghe.com",
			override: "https://flags.example.test/prefix/",
			want:     "https://flags.example.test/prefix/twirp/clientappsfe.identity.v1.ViewerAPI/GetFeatureFlags",
		},
		{
			name:     "override rejects embedded credentials",
			host:     "github.com",
			override: "https://user:pass@flags.example.test",
			wantErr:  "without credentials, query, or fragment",
		},
		{
			name:     "override rejects query string",
			host:     "github.com",
			override: "https://flags.example.test?debug=1",
			wantErr:  "without credentials, query, or fragment",
		},
		{
			name:     "override rejects fragment",
			host:     "github.com",
			override: "https://flags.example.test#frag",
			wantErr:  "without credentials, query, or fragment",
		},
		{
			name:     "override rejects non-http scheme",
			host:     "github.com",
			override: "file:///tmp/flags",
			wantErr:  "absolute HTTP(S) URL",
		},
		{
			name:    "GHES host returns unsupported error",
			host:    "enterprise.example.com",
			wantErr: "does not support remote feature flags",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := featureflags.EndpointURL(tt.host, tt.override)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestIsCI(t *testing.T) {
	tests := []struct {
		name string
		env  map[string]string
		want bool
	}{
		{name: "empty env", env: map[string]string{}, want: false},
		{name: "CI set", env: map[string]string{"CI": "true"}, want: true},
		{name: "GITHUB_ACTIONS true", env: map[string]string{"GITHUB_ACTIONS": "true"}, want: true},
		{name: "GITHUB_ACTIONS false", env: map[string]string{"GITHUB_ACTIONS": "false"}, want: false},
		{name: "BUILD_NUMBER set", env: map[string]string{"BUILD_NUMBER": "42"}, want: true},
		{name: "RUN_ID set", env: map[string]string{"RUN_ID": "abc"}, want: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			lookup := func(k string) (string, bool) {
				v, ok := tt.env[k]
				return v, ok
			}
			assert.Equal(t, tt.want, featureflags.IsCI(lookup))
		})
	}
}

func TestResolveAccounts(t *testing.T) {
	t.Run("discovers active and multi-account entries without accessing keyring", func(t *testing.T) {
		cfg, _ := config.NewIsolatedTestConfig(t, `hosts:
  github.com:
    user: alice
    users:
      alice: {}
      charlie: {}
  acme.ghe.com:
    user: bob
    users:
      bob: {}
  enterprise.example.com:
    user: ghes-user
    users:
      ghes-user: {}
`)
		// Fail if any code path touches the OS keyring during foreground discovery.
		keyring.MockInitWithError(errors.New("keyring must not be accessed"))

		resolved := featureflags.ResolveAccounts(cfg, func(string) (string, bool) { return "", false })
		assert.Equal(t, "github.com", resolved.ActiveHost)
		require.NotNil(t, resolved.ActiveAccount)
		assert.Equal(t, featureflags.AccountKey{Host: "github.com", User: "alice"}, *resolved.ActiveAccount)
		assert.Equal(t, []featureflags.AccountKey{
			{Host: "acme.ghe.com", User: "bob"},
			{Host: "github.com", User: "alice"},
			{Host: "github.com", User: "charlie"},
		}, resolved.AnyAccounts)
	})

	t.Run("GH_TOKEN disables active account but keeps configured AnyAccounts", func(t *testing.T) {
		cfg, _ := config.NewIsolatedTestConfig(t, `hosts:
  github.com:
    user: alice
    users:
      alice: {}
`)
		lookup := func(k string) (string, bool) {
			if k == "GH_TOKEN" {
				return "ghp_env_token", true
			}
			return "", false
		}

		resolved := featureflags.ResolveAccounts(cfg, lookup)
		assert.Equal(t, "github.com", resolved.ActiveHost)
		assert.Nil(t, resolved.ActiveAccount)
		assert.Equal(t, []featureflags.AccountKey{
			{Host: "github.com", User: "alice"},
		}, resolved.AnyAccounts)
	})

	t.Run("GH_HOST targeting GHES disables active account while preserving tenancy AnyAccounts", func(t *testing.T) {
		cfg, _ := config.NewIsolatedTestConfig(t, `hosts:
  acme.ghe.com:
    user: bob
    users:
      bob: {}
  enterprise.example.com:
    user: ghes-user
`)
		t.Setenv("GH_HOST", "enterprise.example.com")

		resolved := featureflags.ResolveAccounts(cfg, func(string) (string, bool) { return "", false })
		assert.Equal(t, "enterprise.example.com", resolved.ActiveHost)
		assert.Nil(t, resolved.ActiveAccount)
		assert.Equal(t, []featureflags.AccountKey{
			{Host: "acme.ghe.com", User: "bob"},
		}, resolved.AnyAccounts)
	})

	t.Run("falls back to host-level user when users map is absent", func(t *testing.T) {
		cfg, _ := config.NewIsolatedTestConfig(t, `hosts:
  github.com:
    user: legacy-user
`)

		resolved := featureflags.ResolveAccounts(cfg, func(string) (string, bool) { return "", false })
		require.NotNil(t, resolved.ActiveAccount)
		assert.Equal(t, featureflags.AccountKey{Host: "github.com", User: "legacy-user"}, *resolved.ActiveAccount)
		assert.Equal(t, []featureflags.AccountKey{
			{Host: "github.com", User: "legacy-user"},
		}, resolved.AnyAccounts)
	})

	t.Run("preserves exact ActiveConfigHost when active user lives under canonical host", func(t *testing.T) {
		cfg, _ := config.NewIsolatedTestConfig(t, `hosts:
  acme.ghe.com:
    user: bob
    users:
      bob: {}
  api.acme.ghe.com:
    feature_x: disabled
`)
		t.Setenv("GH_HOST", "api.acme.ghe.com")

		resolved := featureflags.ResolveAccounts(cfg, func(string) (string, bool) { return "", false })
		assert.Equal(t, "api.acme.ghe.com", resolved.ActiveConfigHost)
		assert.Equal(t, "acme.ghe.com", resolved.ActiveHost)
		require.NotNil(t, resolved.ActiveAccount)
		assert.Equal(t, featureflags.AccountKey{Host: "acme.ghe.com", User: "bob"}, *resolved.ActiveAccount)
		assert.Equal(t, "acme.ghe.com", resolved.RawHostFor(*resolved.ActiveAccount))
	})
}
